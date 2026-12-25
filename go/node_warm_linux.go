//go:build linux

package main

import (
	"bufio"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

//go:embed warm_lean.lean
var warmLeanSource []byte

type warmLeanRequest struct {
	ID     string `json:"id"`
	Text   string `json:"text"`
	Axioms bool   `json:"axioms"`
}

type jailedLeanWorker struct {
	cmd     *exec.Cmd
	stdin   *os.File
	stdout  *os.File
	reply   *bufio.Scanner
	done    chan struct{}
	work    string
	timeout time.Duration
}

func makeWarmLeanSlots(base, env, work string, slots int, maxRSSKiB int64) ([]warmLeanSlot, error) {
	cfg, err := leanJailFromEnv(base, env)
	if err != nil {
		return nil, err
	}
	result := make([]warmLeanSlot, slots)
	for i := range result {
		result[i] = warmLeanSlot{maxRSSKiB: maxRSSKiB, start: func() (warmLeanProcess, error) {
			return startJailedLeanWorker(cfg, work)
		}}
	}
	return result, nil
}

func startJailedLeanWorker(cfg leanJailConfig, work string) (_ *jailedLeanWorker, err error) {
	work, err = os.MkdirTemp(work, "warm-")
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			os.RemoveAll(work)
		}
	}()
	file := filepath.Join(work, "Warm.lean")
	if err = os.WriteFile(file, warmLeanSource, 0600); err != nil {
		return nil, err
	}
	args, err := cfg.commandArgs(work, file, true)
	if err != nil {
		return nil, err
	}
	stdin, send, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer stdin.Close()
	receive, stdout, err := os.Pipe()
	if err != nil {
		send.Close()
		return nil, err
	}
	defer stdout.Close()
	cmd := exec.Command("bwrap", args...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LANG=C.UTF-8"}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stdout
	if err = cmd.Start(); err != nil {
		send.Close()
		receive.Close()
		return nil, err
	}
	reply := bufio.NewScanner(receive)
	// Encoding control bytes as JSON can take up to six bytes per byte.
	reply.Buffer(make([]byte, 4096), 6*leanOutputLimit+4096)
	worker := &jailedLeanWorker{
		cmd: cmd, stdin: send, stdout: receive, reply: reply,
		done: make(chan struct{}), work: work, timeout: cfg.timeout,
	}
	go func() {
		_ = cmd.Wait()
		close(worker.done)
	}()
	return worker, nil
}

func (w *jailedLeanWorker) stop() {
	// bwrap's die-with-parent setting also kills descendants in its PID namespace.
	_ = w.cmd.Process.Kill()
	_ = w.stdin.Close()
	_ = w.stdout.Close()
	<-w.done
	_ = os.RemoveAll(w.work)
}

func (w *jailedLeanWorker) check(parent context.Context, text string, axioms bool) (warmLeanReply, error) {
	ctx, cancel := context.WithTimeout(parent, w.timeout)
	defer cancel()
	req := warmLeanRequest{rand.Text(), text, axioms}
	type response struct {
		reply warmLeanReply
		err   error
	}
	resp := make(chan response, 1)
	go func() {
		reply, err := w.exchange(req)
		resp <- response{reply, err}
	}()
	select {
	case r := <-resp:
		return r.reply, r.err
	case <-ctx.Done():
		return warmLeanReply{}, ctx.Err()
	}
}

func (w *jailedLeanWorker) exchange(req warmLeanRequest) (warmLeanReply, error) {
	if err := json.NewEncoder(w.stdin).Encode(req); err != nil {
		return warmLeanReply{}, err
	}
	if !w.reply.Scan() {
		return warmLeanReply{}, fmt.Errorf("Lean worker stopped before replying: %v", w.reply.Err())
	}
	var reply warmLeanReply
	if err := json.Unmarshal(w.reply.Bytes(), &reply); err != nil ||
		reply.ID != req.ID || reply.RSSKiB <= 0 ||
		reply.Code < 0 || reply.Code > 1 || len(reply.Output) > leanOutputLimit {
		return warmLeanReply{}, fmt.Errorf("invalid Lean worker reply")
	}
	return reply, nil
}
