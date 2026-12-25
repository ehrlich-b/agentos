package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type acceptingWarmLeanProcess struct{}

func (acceptingWarmLeanProcess) check(context.Context, string, bool) (warmLeanReply, error) {
	return warmLeanReply{RSSKiB: 1}, nil
}

func (acceptingWarmLeanProcess) stop() {}

func TestWarmLeanReusesWorkerAcrossTasks(t *testing.T) {
	starts := 0
	node := &leanNode{
		work:     t.TempDir(),
		slots:    make(chan struct{}, 1),
		inflight: map[string]chan struct{}{},
		warm: []warmLeanSlot{{maxRSSKiB: 4096 * 1024, start: func() (warmLeanProcess, error) {
			starts++
			return acceptingWarmLeanProcess{}, nil
		}}},
		run: func(_ context.Context, _, file string) (string, string, int, error) {
			if filepath.Base(file) != "Axioms.lean" {
				t.Fatalf("unexpected cold check of %s", file)
			}
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			_, query, _ := strings.Cut(string(data), "#print axioms ")
			decl, _, _ := strings.Cut(query, "\n")
			return fakeAxiomOutput(t, file, fmt.Sprintf("'%s' does not depend on any axioms", decl)), "", 0, nil
		},
	}
	t.Cleanup(node.warm[0].stop)
	for i, decl := range []string{"a", "b", "a"} {
		req := checkRequest{
			Decl: decl,
			Text: fmt.Sprintf("import Mathlib\ntheorem %s : True := by\n  -- check %d\n  exact True.intro\n", decl, i+1),
		}
		result, err := node.check(context.Background(), req)
		if err != nil || !result.Accepted || !result.warm || result.CacheHit {
			t.Fatalf("check %d (%s): result=%+v, err=%v", i+1, decl, result, err)
		}
	}
	if starts != 1 {
		t.Fatalf("warm worker starts = %d, want 1", starts)
	}
}
