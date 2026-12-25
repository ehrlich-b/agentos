package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

func generateItemComplete(outcome string) bool {
	switch outcome {
	case "", "canceled", "model_unavailable", "budget", "peak_gate", "error", "plan_limit":
		return false
	}
	return true
}

func generateSignature(o runOptions) (string, error) {
	items, err := fileHash(o.tasks)
	if err != nil {
		return "", err
	}
	image, err := fileHash(o.image)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal([]any{items, image, o.baseURL, o.leanURL, o.provider, o.model, o.effort, o.maxTurns, o.maxTokens})
	if err != nil {
		return "", err
	}
	return digest(string(data)), nil
}

func generateFlags(o runOptions) map[string]any {
	return map[string]any{
		"items": o.tasks, "image": o.image, "dedupe-file": o.dedupeFile,
		"lanes": o.lanes, "max-inflight": o.maxInflight, "budget-usd": o.budget,
		"model": o.model, "provider": o.provider, "effort": o.effort, "max-turns": o.maxTurns, "max-tokens": o.maxTokens,
		"model-retry-max": o.modelRetryMax.String(), "lean-timeout": o.leanTimeout.String(),
		"stall-timeout": o.stallTimeout.String(), "attempt-timeout": o.attemptTimeout.String(),
		"drain-file": o.drainFile, "lean-url": o.leanURL, "lean-ssh": o.ssh, "node-secret-file": o.nodeSecretFile,
		"allow-peak": o.allowPeak, "key-file": o.keyFile, "base-url": o.baseURL,
		"plan-transport": o.planTransport, "sail-tier": o.sailTier, "price": o.price, "long-start": o.longStart,
		"first-token-timeout": o.firstTokenTimeout.String(), "first-token-timeout-followup": o.followupTokenTimeout.String(),
		"stream-idle-timeout": o.streamIdleTimeout.String(), "canary": o.canary,
		"rejection-warn": o.rejectionWarn, "rejection-stop": o.rejectionStop, "yield-guard": o.yieldGuard,
		"yield-warmup-submits": o.yieldWarmupSubmits, "yield-warmup-usd": o.yieldWarmupUSD, "yield-window": o.yieldWindow,
		"max-usd-per-problem": o.maxUSDPerProblem, "min-accept-rate": o.minAcceptRate,
		"admit-pulse": o.admitPulse.String(), "admit-pulse-tokens": o.admitPulseTokens,
		"admit-target": o.admitTarget, "admit-low": o.admitLow, "priority-lanes": o.priorityLanes,
		"priority-tok-s": o.priorityTokS, "engine-priority": o.enginePriority, "metrics-addr": o.metricsAddr,
	}
}

// Read only complete records. The output lock protects repairs on resume;
// reports can run without the lock and ignore an append still in progress.
func visitGeneratedJSONL(f *os.File, repair bool, visit func([]byte) error) error {
	reader := bufio.NewReader(f)
	var offset int64
	for {
		line, err := reader.ReadBytes('\n')
		if err == io.EOF {
			if repair && len(line) != 0 {
				if err := f.Truncate(offset); err != nil {
					return err
				}
				return f.Sync()
			}
			return nil
		}
		if err != nil {
			return err
		}
		if len(bytes.TrimSpace(line)) != 0 {
			if err := visit(line); err != nil {
				return fmt.Errorf("byte %d: %w", offset, err)
			}
		}
		offset += int64(len(line))
	}
}

func generateResumeFlags(dir string) (map[string]any, error) {
	f, err := os.Open(filepath.Join(dir, "journal.jsonl"))
	if os.IsNotExist(err) {
		// The process may have died before opening the journal.
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var flags map[string]any
	found := errors.New("found generate flags")
	err = visitGeneratedJSONL(f, false, func(line []byte) error {
		var entry struct {
			Event, Mode string
			Flags       map[string]any
		}
		if err := json.Unmarshal(line, &entry); err != nil {
			return err
		}
		if entry.Event == "run_start" && entry.Mode != "generate" {
			return fmt.Errorf("resume directory is not a generate run")
		}
		if flags == nil && (entry.Event == "run_start" || entry.Event == "run_resume") {
			flags = entry.Flags
			if flags != nil {
				return found
			}
		}
		return nil
	})
	if errors.Is(err, found) {
		err = nil
	}
	return flags, err
}

type generatedProblem struct {
	ID            string
	ItemID        string          `json:"item_id"`
	NodeID        string          `json:"node_id"`
	SketchIndex   *int            `json:"sketch_index"`
	StatementHash string          `json:"statement_hash"`
	RoadmapRef    json.RawMessage `json:"roadmap_ref"`
	Path          string
	File          string
	Decl          string
}

func (g *generator) restoreProblems(items []roadmapItem) error {
	byID := make(map[string]roadmapItem, len(items))
	for _, item := range items {
		byID[item.ID] = item
	}
	return visitGeneratedJSONL(g.tasks, true, func(line []byte) error {
		var row generatedProblem
		if err := json.Unmarshal(line, &row); err != nil {
			return err
		}
		id := row.ItemID
		if id == "" {
			id = row.NodeID
		}
		if id == "" {
			var ref struct{ ID string }
			if err := json.Unmarshal(row.RoadmapRef, &ref); err != nil {
				return fmt.Errorf("generated problem %q: invalid roadmap reference: %w", row.ID, err)
			}
			id = ref.ID
		}
		item, ok := byID[id]
		name := row.Decl + ".lean"
		home := g.run.opts.project.allowedHome(item)
		validPath := row.Path == path.Join(home, name)
		validPath = validPath || g.run.opts.project.validArea(item.forgeHome) && row.Path == path.Join(item.forgeHome, name)
		if file := expectedAreaFile(item); file != "" {
			// The older layout treated target_module as a directory.
			moduleDir := strings.TrimSuffix(file, ".lean")
			validPath = validPath || g.run.opts.project.validArea(moduleDir) && row.Path == path.Join(moduleDir, name)
		}
		if !ok || !validDecl.MatchString(row.Decl) || row.StatementHash == "" || !validPath {
			return fmt.Errorf("invalid generated problem %q for item %q", row.ID, id)
		}
		code, _ := maskLean(row.File)
		a, b, err := proofRegion(code, row.Decl)
		if err != nil {
			return fmt.Errorf("generated problem %q: %w", row.ID, err)
		}
		dest := filepath.Join(g.run.opts.out, "problems", id, filepath.FromSlash(row.Path))
		if _, err := os.Stat(dest); os.IsNotExist(err) {
			// The committed row also contains the file, so it can restore a
			// problem whose directory entry did not survive a crash.
			if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
				return err
			}
			if err := writeAtomic(dest, []byte(row.File)); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		g.rememberProblem(id, row.Decl, statementKey(code[a:b]), row.StatementHash)
		if row.SketchIndex != nil {
			index := *row.SketchIndex
			if item.Node == nil || index < 0 || index >= len(item.Node.Problems) {
				return fmt.Errorf("generated problem %q has invalid sketch index %d", row.ID, index)
			}
			if g.sketches[id] == nil {
				g.sketches[id] = map[int]string{}
			}
			g.sketches[id][index] = "accepted"
		}
		return nil
	})
}

func (g *generator) rememberProblem(item, decl, statement, hash string) {
	short := decl[strings.LastIndex(decl, ".")+1:]
	g.names[decl], g.names[short] = true, true
	g.statements[statement] = true
	if g.hashes == nil {
		g.hashes = map[string]bool{}
	}
	g.hashes[hash] = true
	g.perItem[item]++
}

type generateTranscript struct {
	file   *os.File
	run    *runState
	buffer bytes.Buffer
	member *gzip.Writer
}

func openGenerateTranscript(r *runState, item string) (*generateTranscript, error) {
	dir := filepath.Join(r.opts.out, "transcripts", item)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "1.jsonl.gz"), os.O_CREATE|os.O_RDWR|os.O_APPEND, 0600)
	if err != nil {
		return nil, err
	}
	if err = repairGenerateTranscript(f); err != nil {
		f.Close()
		return nil, err
	}
	return &generateTranscript{file: f, run: r}, nil
}

// Each event is a complete gzip member. A killed writer can leave at most
// one incomplete member, while earlier events remain available on resume.
func repairGenerateTranscript(f *os.File) error {
	reader := bufio.NewReader(f)
	var offset int64
	for {
		if _, err := reader.Peek(1); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		member, err := gzip.NewReader(reader)
		if err == nil {
			member.Multistream(false)
			_, err = io.Copy(io.Discard, member)
			member.Close()
		}
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return f.Truncate(offset)
		}
		if err != nil {
			return err
		}
		position, err := f.Seek(0, io.SeekCurrent)
		if err != nil {
			return err
		}
		offset = position - int64(reader.Buffered())
	}
}

func (t *generateTranscript) write(record map[string]any) error {
	record["run"] = t.run.runID
	t.buffer.Reset()
	if t.member == nil {
		t.member = gzip.NewWriter(&t.buffer)
	} else {
		t.member.Reset(&t.buffer)
	}
	err := json.NewEncoder(t.member).Encode(redactValue(redactValue(record, t.run.secret), t.run.nodeSecret))
	if closeErr := t.member.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		_, err = t.file.Write(t.buffer.Bytes())
	}
	return err
}

func (t *generateTranscript) close() error {
	err := t.file.Sync()
	if closeErr := t.file.Close(); err == nil {
		err = closeErr
	}
	return err
}
