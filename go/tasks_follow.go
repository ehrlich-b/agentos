package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync/atomic"
	"time"
)

const tasksFollowInterval = 5 * time.Second

type taskFileFollower struct {
	name   string
	offset int64
	ids    map[string]bool
}

func newTaskFileFollower(name string) *taskFileFollower {
	return &taskFileFollower{name: name, ids: map[string]bool{}}
}

func (f *taskFileFollower) read() ([]task, error) {
	file, err := os.Open(f.name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if _, err := file.Seek(f.offset, io.SeekStart); err != nil {
		return nil, err
	}
	scan := bufio.NewScanner(file)
	scan.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			f.offset += int64(i + 1)
			return i + 1, data[:i], nil
		}
		if atEOF {
			// Leave any partial line at the current offset for the next poll.
			return 0, nil, bufio.ErrFinalToken
		}
		return 0, nil, nil
	})
	return scanTasks(scan, "", f.ids, true, false)
}

type runWork struct {
	job
	ctx context.Context
}

// Hold r.mu so closing intake is ordered with attempt_start and settlement.
func (r *runState) checkFollowBudgetLocked(estimate float64) {
	o := r.opts
	if !o.tasksFollow || o.budgetDrainGrace > 0 || o.budget <= 0 || r.isDrained() {
		return
	}
	spent := r.spent
	if o.boxRate > 0 && o.provider != "openai-plan" {
		spent = time.Since(r.started).Seconds() * o.boxRate / 3600
		estimate = 0
	}
	// Reservations may still settle below their estimates. Only settled spend
	// can close intake, including when it blocks an otherwise affordable call.
	if spent >= o.budget || estimate <= o.budget && spent+estimate > o.budget {
		r.drainOnce.Do(func() {
			r.followBudgetHit = true
			close(r.drained)
		})
	}
}

func (r *runState) followTaskFile(ctx context.Context, f *taskFileFollower, take func([]task) error) error {
	ticker := time.NewTicker(tasksFollowInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-r.drained:
			return nil
		case <-ticker.C:
		}
		if r.opts.boxRate > 0 {
			r.mu.Lock()
			r.checkFollowBudgetLocked(0)
			r.mu.Unlock()
		}
		if r.isDrained() || ctx.Err() != nil {
			return nil
		}
		// Check the marker before reading. Seeing it means the driver's final
		// append already happened, so this read includes the last complete row.
		_, markerErr := os.Stat(f.name + ".done")
		if markerErr != nil && !errors.Is(markerErr, os.ErrNotExist) {
			return markerErr
		}
		rows, err := f.read()
		if err != nil {
			return fmt.Errorf("read appended tasks: %w", err)
		}
		if r.isDrained() || ctx.Err() != nil {
			return nil
		}
		if len(rows) > 0 {
			if err := take(rows); err != nil {
				return fmt.Errorf("take appended tasks: %w", err)
			}
		}
		if markerErr == nil {
			return nil
		}
	}
}

func (r *runState) jobsForTasks(tasks []task, previous *resumeState) []job {
	var jobs []job
	rounds := r.opts.attempts
	if r.followModelRetries != nil {
		// Keep only one job per row until its outcome is known.
		rounds = 1
	}
	for n := 1; n <= rounds; n++ {
		for _, t := range tasks {
			if r.followModelRetries[t.ID] {
				continue
			}
			if previous != nil && previous.packetRetry[t.ID] {
				if n == 1 && !r.accepted[t.ID] && !previous.packetRetryFinished[t.ID] {
					attempt := r.opts.attempts + 1
					for key := range previous.finished {
						if key.task == t.ID && key.attempt >= attempt {
							attempt = key.attempt + 1
						}
					}
					jobs = append(jobs, job{t, attempt})
				}
				continue
			}
			if t.isRead() || len(r.backends) > 0 {
				if n == 1 && !r.accepted[t.ID] {
					jobs = append(jobs, job{t, n})
				}
				continue
			}
			if previous != nil && previous.accepted[t.ID] {
				continue
			}
			attempt := n
			if r.followModelRetries != nil {
				attempt = r.nextUnfinishedAttempt(t.ID, attempt, previous)
			} else if previous != nil && previous.finished[resumeKey{t.ID, attempt}] {
				continue
			}
			if attempt <= r.opts.attempts {
				jobs = append(jobs, job{t, attempt})
			}
		}
	}
	if previous != nil && r.followModelRetries != nil {
		attempt := r.opts.attempts + 1
		for _, t := range tasks {
			if r.followModelRetries[t.ID] && !r.accepted[t.ID] && !previous.finished[resumeKey{t.ID, attempt}] {
				jobs = append(jobs, job{t, attempt})
			}
		}
	}
	return jobs
}

func (r *runState) nextUnfinishedAttempt(taskID string, attempt int, previous *resumeState) int {
	for previous != nil && attempt <= r.opts.attempts && previous.finished[resumeKey{taskID, attempt}] {
		attempt++
	}
	return attempt
}

func (r *runState) nextFollowAttempt(ctx context.Context, t task, stats attemptStats, previous *resumeState) int {
	if stats.ID == 0 || stats.ID > r.opts.attempts || r.isDrained() || ctx.Err() != nil {
		return 0
	}
	switch stats.Outcome {
	case "model_unavailable":
		if r.requeueFollowModelOutage(ctx, t.ID, stats) {
			// Reserve a separate attempt ID so resume can identify the requeue.
			return r.opts.attempts + 1
		}
		return 0
	case "accepted":
		return 0
	case "stuck_rejection", "budget":
		if t.isRead() {
			return 0
		}
	}
	if attempt := r.nextUnfinishedAttempt(t.ID, stats.ID+1, previous); attempt <= r.opts.attempts {
		return attempt
	}
	return 0
}

func (r *runState) requeueFollowModelOutage(ctx context.Context, taskID string, stats attemptStats) bool {
	if r.followModelRetries == nil || stats.Outcome != "model_unavailable" || stats.ID > r.opts.attempts {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.followModelRetries[taskID] || r.accepted[taskID] || ctx.Err() != nil || r.isDrained() ||
		r.plainBudget != nil && r.plainBudget.intake.Err() != nil {
		return false
	}
	if err := r.logLocked(map[string]any{
		"event": "task_requeued", "task": taskID, "attempt": stats.ID, "reason": stats.Outcome,
	}); err != nil {
		return false
	}
	r.followModelRetries[taskID] = true
	return true
}

func (r *runState) startRunStatus(ctx context.Context, total *atomic.Int64, changed <-chan struct{}) func() {
	done, exited := make(chan struct{}), make(chan struct{})
	r.status(int(total.Load()), false)
	go func() {
		defer close(exited)
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		ticks := 0
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-changed:
				r.status(int(total.Load()), false)
			case <-ticker.C:
				ticks++
				r.status(int(total.Load()), r.opts.dynpack.enabled || ticks%2 == 0)
			}
		}
	}()
	return func() { close(done); <-exited }
}
