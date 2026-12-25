package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRunModelRetryMax(t *testing.T) {
	const capacityBody = `{"error":{"code":"model_capacity_unavailable"}}`
	for _, tc := range []struct {
		name, provider string
		status         int
		failures       int32
		retryMax       string
		failAtRequest  int32
	}{
		{"capacity_three_with_flag", "subq", http.StatusTooManyRequests, 3, "2m", 0},
		{"capacity_three_default", "subq", http.StatusTooManyRequests, 3, "", 0},
		{"bad_gateway_with_flag", "subq", http.StatusBadGateway, 1, "2m", 0},
		{"bad_gateway_default", "subq", http.StatusBadGateway, 1, "", 0},
		{"subq_capacity_explicit_zero", "subq", http.StatusTooManyRequests, 3, "0", 1},
		{"subq_bad_gateway_explicit_zero", "subq", http.StatusBadGateway, 1, "0", 1},
		{"bad_gateway_window_exhausted", "subq", http.StatusBadGateway, 1, "10ms", 1},
		{"deepseek_capacity_default", "deepseek", http.StatusTooManyRequests, 3, "", 0},
		{"deepseek_bad_gateway_default", "deepseek", http.StatusBadGateway, 1, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			image, key, tasks := integrationFixtures(t, 1)
			nodeSecretFile := filepath.Join(t.TempDir(), "node-secret")
			if err := os.WriteFile(nodeSecretFile, []byte(strings.Repeat("a", 32)), 0600); err != nil {
				t.Fatal(err)
			}
			node := httptest.NewServer(fakeLean())
			defer node.Close()
			var requests atomic.Int32
			model := newFakeAPI(nil, fakeChaos{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer test" {
					t.Errorf("unexpected model request path or authorization: %s", r.URL.Path)
				}
				if requests.Add(1) <= tc.failures {
					w.WriteHeader(tc.status)
					if tc.status == http.StatusTooManyRequests {
						_, _ = io.WriteString(w, capacityBody)
					}
					return
				}
				model.ServeHTTP(w, r)
			}))
			defer server.Close()

			out := t.TempDir()
			args := []string{"--no-sandbox", "--provider", tc.provider, "--tasks", tasks, "--image", image, "--out", out,
				"--base-url", server.URL + "/v1", "--key-file", key, "--lean-url", node.URL,
				"--node-secret-file", nodeSecretFile, "--budget-usd=1"}
			if tc.retryMax != "" {
				args = append(args, "--model-retry-max="+tc.retryMax)
			}
			err := parseRun(args)
			if tc.failAtRequest != 0 {
				if err == nil || !strings.Contains(err.Error(), "run failed for 1 task") || requests.Load() != tc.failAtRequest {
					t.Fatalf("expected failure after %d requests, got %d, error %v", tc.failAtRequest, requests.Load(), err)
				}
			} else {
				if err != nil {
					t.Fatalf("expected proof after %d transient failures: %v", tc.failures, err)
				}
				if !completeProofPacket(out, "task000") || requests.Load() <= tc.failures {
					t.Fatalf("missing proof after %d requests", requests.Load())
				}
			}
			flags, err := resumeFlags(out)
			if err != nil {
				t.Fatal(err)
			}
			if tc.retryMax == "" {
				if _, ok := flags["model_retry_max"]; ok {
					t.Fatal("default retry window changed the recorded run options")
				}
			} else {
				want, err := time.ParseDuration(tc.retryMax)
				if err != nil || flags["model_retry_max"] != want.String() {
					t.Fatalf("recorded retry window: %v, want %s", flags["model_retry_max"], want)
				}
			}
		})
	}
}

func TestRunSubQRateLimitRetryMax(t *testing.T) {
	for _, body := range []struct {
		code, json string
	}{
		{"rate_limit_exceeded", `{"error":{"message":"Concurrent requests limit exceeded for model 'subq-savant-1.4'","type":"rate_limit_error","code":"rate_limit_exceeded"}}`},
		{"model_rejected_request", `{"error":{"type":"rate_limit_error","code":"model_rejected_request","message":"The model is receiving too many requests. Please retry shortly."}}`},
	} {
		for _, tc := range []struct {
			name, provider, retryMax, outcome string
			failAtRequest                     int32
		}{
			{"subq_default", "subq", "", "accepted", 0},
			{"subq_explicit_zero", "subq", "0", "model_unavailable", 1},
			{"deepseek_default", "deepseek", "", "model_unavailable", 4},
		} {
			t.Run(body.code+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				image, key, tasks := integrationFixtures(t, 1)
				nodeSecretFile := filepath.Join(t.TempDir(), "node-secret")
				if err := os.WriteFile(nodeSecretFile, []byte(strings.Repeat("a", 32)), 0600); err != nil {
					t.Fatal(err)
				}
				node := httptest.NewServer(fakeLean())
				defer node.Close()

				var requests atomic.Int32
				model := newFakeAPI(nil, fakeChaos{})
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if requests.Add(1) <= 4 {
						w.WriteHeader(http.StatusTooManyRequests)
						_, _ = io.WriteString(w, body.json)
						return
					}
					model.ServeHTTP(w, r)
				}))
				defer server.Close()

				out := t.TempDir()
				args := []string{"--no-sandbox", "--provider", tc.provider, "--tasks", tasks, "--image", image, "--out", out,
					"--base-url", server.URL + "/v1", "--key-file", key, "--lean-url", node.URL,
					"--node-secret-file", nodeSecretFile, "--budget-usd=1"}
				if tc.retryMax != "" {
					args = append(args, "--model-retry-max", tc.retryMax)
				}
				err := parseRun(args)
				if tc.failAtRequest != 0 {
					if err == nil || !strings.Contains(err.Error(), "run failed for 1 task") || requests.Load() != tc.failAtRequest {
						t.Fatalf("expected failure after %d requests, got %d, error %v", tc.failAtRequest, requests.Load(), err)
					}
				} else if err != nil || requests.Load() <= 4 || !completeProofPacket(out, "task000") {
					t.Fatalf("expected proof after four 429s, got %d requests, error %v", requests.Load(), err)
				}
				journal, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Contains(journal, []byte(`"outcome":"`+tc.outcome+`"`)) {
					t.Fatalf("missing outcome %q in %s", tc.outcome, journal)
				}
			})
		}
	}
}

func TestRunExitOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name, wantOutcome string
		model             http.Handler
		blockPacket       bool
		wantError         bool
	}{
		{"model error", "error", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "bad request", http.StatusBadRequest) }), false, true},
		{"packet write error", "error", newFakeAPI(nil, fakeChaos{}), true, true},
		{"stuck", "stuck", newFakeAPI([]fakeRule{{Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck","summary":"unsolved"}`)}}, fakeChaos{}), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image, key, tasks := integrationFixtures(t, 1)
			out := filepath.Join(t.TempDir(), "out")
			if tc.blockPacket {
				if err := os.MkdirAll(out, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(out, "packets"), []byte("block"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			o := runOptions{tasks: tasks, image: image, out: out, model: "mock", leanURL: "http://node", keyFile: key, baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{tc.model}}, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 10, budget: 1, allowPeak: true}
			err := runCommand(context.Background(), o)
			if (err != nil) != tc.wantError {
				t.Fatalf("run error: %v", err)
			}
			journal, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(journal, []byte(`"outcome":"`+tc.wantOutcome+`"`)) {
				t.Fatalf("missing outcome in %s", journal)
			}
			if tc.blockPacket && !bytes.Contains(journal, []byte("write accepted packet:")) {
				t.Fatalf("missing packet error in %s", journal)
			}
		})
	}
}

func TestLeanConnectionFailureAppearsInJournal(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
		status           int
	}{
		{"unavailable", "node unavailable", "Lean check: node: HTTP 500: node unavailable", http.StatusInternalServerError},
		{"unauthorized", "", "Lean check: node: HTTP 401 Unauthorized", http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image, key, tasks := integrationFixtures(t, 1)
			out := filepath.Join(t.TempDir(), "out")
			model := newFakeAPI(nil, fakeChaos{})
			node := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			o := runOptions{tasks: tasks, image: image, out: out, model: "mock", leanURL: "http://node", keyFile: key, baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{model}}, nodeHTTP: &http.Client{Transport: testTransport{node}}, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 10, budget: 1, allowPeak: true}
			_ = runCommand(context.Background(), o)
			journal, err := os.Open(filepath.Join(out, "journal.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			defer journal.Close()
			scanner := bufio.NewScanner(journal)
			found := false
			for scanner.Scan() {
				var event struct {
					Event string `json:"event"`
					Error string `json:"error"`
				}
				if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
					t.Fatal(err)
				}
				if event.Event == "error" && event.Error == tc.want {
					found = true
				}
			}
			if err := scanner.Err(); err != nil {
				t.Fatal(err)
			}
			if !found {
				t.Fatalf("missing error event with error %q", tc.want)
			}
		})
	}
}

func TestRunPreservesAcceptedProof(t *testing.T) {
	const prefix = "import Mathlib\n\n"
	const declaration = "theorem foo : True := by\n  "
	const suffix = "theorem after : True := True.intro\n"
	const initial = "exact True.intro"
	const golfed = "trivial"
	const broken = "exact False.elim"
	edit := func(old, replacement string) fakeScriptTool {
		args, _ := json.Marshal(map[string]string{"path": "Proof.lean", "old_string": old, "new_string": replacement})
		return fakeScriptTool{Name: "edit_file", Arguments: args}
	}
	check := fakeScriptTool{Name: "lean_check"}
	for _, tc := range []struct {
		name, edit, wantProof, exitReason, lastCheck string
		recheck                                      bool
		maxTurns, checks                             int
		budget                                       float64
	}{
		{name: "broken_golf", edit: broken, wantProof: initial, exitReason: "unverified_finish", lastCheck: "error", recheck: true, maxTurns: 5, checks: 2, budget: 1},
		{name: "last_turn", wantProof: initial, exitReason: "turn_limit", lastCheck: "accepted", maxTurns: 1, checks: 1, budget: 1},
		{name: "attempt_timeout", wantProof: initial, exitReason: "attempt_timeout", lastCheck: "accepted", maxTurns: 5, checks: 1, budget: 1},
		{name: "budget", wantProof: initial, exitReason: "budget", lastCheck: "accepted", maxTurns: 5, checks: 1, budget: 0.005},
		{name: "output_limit", wantProof: initial, exitReason: "output_limit", lastCheck: "accepted", maxTurns: 5, checks: 1, budget: 1},
		{name: "unchecked_golf", edit: golfed, wantProof: initial, exitReason: "unverified_finish", lastCheck: "accepted", maxTurns: 5, checks: 1, budget: 1},
		{name: "verified_golf", edit: golfed, wantProof: golfed, lastCheck: "accepted", recheck: true, maxTurns: 5, checks: 2, budget: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image, key, tasks := integrationFixtures(t, 1)
			row, _ := json.Marshal(taskInput{proofTaskInput: proofTaskInput{ID: "one", Path: "Proof.lean", File: prefix + declaration + "sorry\n" + suffix, Decl: "foo"}})
			if err := os.WriteFile(tasks, append(row, '\n'), 0600); err != nil {
				t.Fatal(err)
			}
			rules := []fakeRule{{Turn: 1, ToolCalls: []fakeScriptTool{edit("sorry", initial), check}}}
			if tc.edit != "" {
				calls := []fakeScriptTool{edit(initial, tc.edit)}
				if tc.recheck {
					calls = append(calls, check)
				}
				rules = append(rules, fakeRule{Turn: 2, ToolCalls: calls})
			}
			rules = append(rules, fakeRule{Tool: "finish", Arguments: json.RawMessage(`{"status":"proved","summary":"Golfed and checked."}`)})
			api := newFakeAPI(rules, fakeChaos{})
			requests := 0
			model := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if tc.exitReason == "attempt_timeout" && requests > 1 {
					<-r.Context().Done()
					return
				}
				if tc.exitReason == "output_limit" && requests > 1 {
					w.Header().Set("Content-Type", "text/event-stream")
					fakeEvent(w, map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "length"}}})
					_, _ = w.Write([]byte("data: [DONE]\n\n"))
					return
				}
				api.ServeHTTP(w, r)
			})
			checks := 0
			var acceptedSHA string
			lean := &leanNode{work: t.TempDir(), slots: make(chan struct{}, 1), inflight: map[string]chan struct{}{}}
			lean.run = func(_ context.Context, _, file string) (string, string, int, error) {
				if filepath.Base(file) == "Axioms.lean" {
					return fakeAxiomOutput(t, file, "'foo' does not depend on any axioms"), "", 0, nil
				}
				data, err := os.ReadFile(file)
				if err != nil {
					return "", "", -1, err
				}
				if bytes.Contains(data, []byte(broken)) {
					return "Check.lean:4:3: error: invalid proof\n", "", 1, nil
				}
				return "", "", 0, nil
			}
			node := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				checks++
				var req checkRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				if !strings.HasPrefix(req.Text, prefix+declaration) || req.Decl != "foo" || strings.Contains(req.Text, suffix) {
					t.Errorf("unexpected check input %q for %q", req.Text, req.Decl)
				}
				result, err := lean.check(r.Context(), req)
				if err != nil {
					t.Error(err)
					return
				}
				if result.Accepted {
					acceptedSHA = result.SHA
				}
				if tc.exitReason == "budget" {
					// The first request fits, but carrying this check result into the next request exceeds the budget.
					result.Prefix = strings.Repeat("x", 64<<10)
				}
				_ = json.NewEncoder(w).Encode(result)
			})
			out := filepath.Join(t.TempDir(), "out")
			opts := runOptions{tasks: tasks, image: image, out: out, model: "mock", leanURL: "http://node", keyFile: key, baseURL: "http://model", modelHTTP: &http.Client{Transport: contextAwareNode{model}}, nodeHTTP: &http.Client{Transport: testTransport{node}}, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: tc.maxTurns, budget: tc.budget}
			if tc.exitReason == "attempt_timeout" {
				opts.attemptTimeout = time.Second
			}
			if err := runCommand(context.Background(), opts); err != nil {
				t.Fatal(err)
			}
			if checks != tc.checks {
				t.Fatalf("Lean checks = %d, want %d", checks, tc.checks)
			}
			if (tc.exitReason == "turn_limit" || tc.exitReason == "budget") && requests != 1 {
				t.Fatalf("model requests = %d, want 1", requests)
			}
			journal, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			var attempt struct {
				Event, Outcome  string
				ExitReason      string `json:"exit_reason"`
				LastLeanOutcome string `json:"last_lean_outcome"`
			}
			for _, line := range bytes.Split(bytes.TrimSpace(journal), []byte("\n")) {
				if err := json.Unmarshal(line, &attempt); err != nil {
					t.Fatal(err)
				}
				if attempt.Event == "attempt_end" {
					break
				}
			}
			exitReason := attempt.ExitReason
			if exitReason == "" && attempt.Outcome != "accepted" {
				exitReason = attempt.Outcome
			}
			if attempt.Event != "attempt_end" || exitReason != tc.exitReason || attempt.LastLeanOutcome != tc.lastCheck {
				t.Fatalf("attempt = %+v, want exit reason %q and last Lean outcome %q", attempt, tc.exitReason, tc.lastCheck)
			}
			packet := filepath.Join(out, "packets", "one")
			region := declaration + tc.wantProof + "\n"
			file := prefix + region + suffix
			packetFile, err := os.ReadFile(filepath.Join(packet, "file.lean"))
			if err != nil || string(packetFile) != file {
				t.Fatalf("exit %q, Lean checks %d, packet file = %q, want %q (%v)", exitReason, checks, packetFile, file, err)
			}
			packetRegion, err := os.ReadFile(filepath.Join(packet, "decl.lean"))
			if err != nil || string(packetRegion) != region {
				t.Fatalf("packet region = %q, want %q (%v)", packetRegion, region, err)
			}
			checkJSON, err := os.ReadFile(filepath.Join(packet, "check.json"))
			if err != nil {
				t.Fatal(err)
			}
			var result checkResult
			packetText := strings.TrimSuffix(string(packetFile), suffix)
			wantSHA := fmt.Sprintf("%x", sha256.Sum256([]byte(packetText+"\x00foo")))
			if err := json.Unmarshal(checkJSON, &result); err != nil || !result.Accepted || result.Decl != "foo" || result.SHA != acceptedSHA || result.SHA != wantSHA {
				t.Fatalf("packet check: accepted=%v decl=%q SHA=%s, node SHA=%s, computed SHA=%s (%v)", result.Accepted, result.Decl, result.SHA, acceptedSHA, wantSHA, err)
			}
			meta, err := os.ReadFile(filepath.Join(packet, "meta.json"))
			if err != nil {
				t.Fatal(err)
			}
			if (tc.exitReason == "") != bytes.Contains(meta, []byte("Golfed and checked.")) || attempt.Outcome != "accepted" {
				t.Fatalf("attempt = %+v, packet metadata = %s", attempt, meta)
			}
			t.Logf("exit %q, Lean checks %d, retained %q with node SHA %s", exitReason, checks, tc.wantProof, result.SHA)
		})
	}
}

func TestRunSpecPreservesAcceptedProof(t *testing.T) {
	const skeleton = "import Mathlib\n\ntheorem foo : True := by\n  sorry\ntheorem after : True := True.intro\n"
	const checkedFile = "import Mathlib\n\ntheorem foo : True := by\n  trivial\ntheorem after : True := True.intro\n"
	for _, tc := range []struct {
		name, review, onReject string
		explicitFinish         bool
		wantPacket             bool
	}{
		{name: "last turn", wantPacket: true},
		{name: "review sees the checked revision", review: "likely-ok", onReject: "fail", wantPacket: true},
		{name: "respect review gate", review: "likely-error", onReject: "fail"},
		{name: "do not retry rejected submission on exit", review: "likely-error", onReject: "feedback", explicitFinish: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image, _, tasks := integrationFixtures(t, 1)
			row, _ := json.Marshal(taskInput{proofTaskInput: proofTaskInput{ID: "one", Path: "Proof.lean", File: skeleton, Decl: "foo"}})
			if err := os.WriteFile(tasks, append(row, '\n'), 0600); err != nil {
				t.Fatal(err)
			}
			spec := RunSpec{
				Version: 1, Name: "checked-proof", World: worldSpec{Image: image, Access: "overlay"},
				Tasks:     tasksSpec{File: tasks, Profile: "lean_proof", Attempts: 1, MaxTurns: 1},
				Profiles:  map[string]profileSpec{"lean_proof": {MaxTokens: 1024}},
				Backends:  []backendSpec{testSpecBackend("fake", "metered", 1)},
				Verifiers: []verifierSpec{{Name: "lean", Type: "lean", URL: "http://node", When: "inline", OnReject: "feedback"}},
			}
			if tc.review != "" {
				spec.Verifiers = append(spec.Verifiers, verifierSpec{Name: "review", Type: "review", Backend: "fake", When: "inline", OnReject: tc.onReject})
			}
			calls := []fakeScriptTool{
				{Name: "edit_file", Arguments: json.RawMessage(`{"path":"Proof.lean","old_string":"sorry","new_string":"trivial"}`)},
				{Name: "lean_check"},
			}
			if tc.explicitFinish {
				calls = append(calls, fakeScriptTool{Name: "finish", Arguments: json.RawMessage(`{"status":"proved"}`)})
			} else {
				calls = append(calls, fakeScriptTool{Name: "edit_file", Arguments: json.RawMessage(`{"path":"Proof.lean","old_string":"trivial","new_string":"exact True.intro"}`)})
			}
			api := newFakeAPI([]fakeRule{{ToolCalls: calls}}, fakeChaos{})
			reviewer := newFakeAPI([]fakeRule{{Text: "VERDICT: " + tc.review}}, fakeChaos{})
			var reviews, checks atomic.Int32
			o := spec.options()
			o.out = filepath.Join(t.TempDir(), "out")
			o.specRun = &specRun{spec: spec}
			o.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				r.Body = io.NopCloser(bytes.NewReader(body))
				if bytes.Contains(body, []byte("Candidate file:")) {
					reviews.Add(1)
					if !bytes.Contains(body, []byte(`Candidate file:\n`+strings.ReplaceAll(checkedFile, "\n", `\n`))) {
						t.Errorf("review did not receive the checked revision: %s", body)
					}
					serveBackendFake(reviewer, w, r)
					return
				}
				serveBackendFake(api, w, r)
			})}}
			o.nodeHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				checks.Add(1)
				fakeLean().ServeHTTP(w, r)
			})}}
			if err := runCommand(context.Background(), o); err != nil {
				t.Fatal(err)
			}
			if checks.Load() != 1 || (tc.review == "" && reviews.Load() != 0) || (tc.review != "" && reviews.Load() != 1) {
				t.Fatalf("Lean checks=%d, model reviews=%d", checks.Load(), reviews.Load())
			}
			packet := filepath.Join(o.out, "packets", "one")
			file, err := os.ReadFile(filepath.Join(packet, "file.lean"))
			if !tc.wantPacket {
				if !os.IsNotExist(err) {
					t.Fatalf("rejected proof produced a packet: %s (%v)", file, err)
				}
				return
			}
			if err != nil || string(file) != checkedFile {
				t.Fatalf("packet = %q (%v), want %q", file, err, checkedFile)
			}
			verdicts, err := os.ReadFile(filepath.Join(packet, "verifiers.json"))
			if err != nil || !bytes.Contains(verdicts, []byte(`"kind": "kernel_checked"`)) {
				t.Fatalf("verifiers = %s (%v)", verdicts, err)
			}
			journal, err := os.ReadFile(filepath.Join(o.out, "journal.jsonl"))
			if err != nil || !bytes.Contains(journal, []byte(`"exit_reason":"turn_limit"`)) {
				t.Fatalf("missing turn limit in journal: %s (%v)", journal, err)
			}
		})
	}
}

func TestSpecProofTaskWithMetadata(t *testing.T) {
	image, _, _ := integrationFixtures(t, 1)
	spec := RunSpec{
		Version: 1, Name: "proof-metadata", World: worldSpec{Image: image, Access: "overlay"},
		Tasks:    tasksSpec{File: "testdata/spec-proof-metadata.jsonl", Profile: "lean_proof", Attempts: 1, MaxTurns: 3},
		Backends: []backendSpec{testSpecBackend("fake", "metered", 1)},
		Verifiers: []verifierSpec{
			{Name: "lean", Type: "lean", URL: "http://node", When: "inline", OnReject: "feedback"},
		},
	}
	model := newFakeAPI([]fakeRule{{ToolCalls: []fakeScriptTool{
		{Name: "edit_file", Arguments: json.RawMessage(`{"path":"Proof.lean","old_string":"sorry","new_string":"trivial"}`)},
		{Name: "lean_check"},
		{Name: "finish", Arguments: json.RawMessage(`{"status":"proved"}`)},
	}}}, fakeChaos{})
	o := spec.options()
	o.out = filepath.Join(t.TempDir(), "out")
	o.specRun = &specRun{spec: spec}
	o.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveBackendFake(model, w, r)
	})}}
	o.nodeHTTP = &http.Client{Transport: testTransport{fakeLean()}}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	file, err := os.ReadFile(filepath.Join(o.out, "packets", "tau-proof", "file.lean"))
	if err != nil || string(file) != "theorem demo : True := by\n  trivial\n" {
		t.Fatalf("unexpected proof packet: %q (%v)", file, err)
	}
}

func TestLegacyProofTaskWithMetadata(t *testing.T) {
	image, key, _ := integrationFixtures(t, 1)
	model := newFakeAPI([]fakeRule{{ToolCalls: []fakeScriptTool{
		{Name: "edit_file", Arguments: json.RawMessage(`{"path":"Proof.lean","old_string":"sorry","new_string":"trivial"}`)},
		{Name: "lean_check"},
		{Name: "finish", Arguments: json.RawMessage(`{"status":"proved"}`)},
	}}}, fakeChaos{})
	o := runOptions{
		tasks: "testdata/legacy-proof-metadata.jsonl", image: image, out: filepath.Join(t.TempDir(), "out"),
		model: "fake", keyFile: key, baseURL: "http://model", leanURL: "http://node", checkMode: "lean",
		lanes: 1, attempts: 1, maxTokens: 2048, maxTurns: 3, budget: 1,
		modelHTTP: &http.Client{Transport: testTransport{model}},
		nodeHTTP:  &http.Client{Transport: testTransport{fakeLean()}},
	}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	file, err := os.ReadFile(filepath.Join(o.out, "packets", "metadata-proof", "file.lean"))
	if err != nil || string(file) != "theorem demo : True := by\n  trivial\n" {
		t.Fatalf("unexpected proof packet: %q (%v)", file, err)
	}
}

func TestRunMockEndToEnd(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source")
	if e := os.Mkdir(source, 0755); e != nil {
		t.Fatal(e)
	}
	image := filepath.Join(dir, "image.tar.gz")
	if e := buildImage(image, []string{"tauceti=" + source}); e != nil {
		t.Fatal(e)
	}
	key := filepath.Join(dir, "key")
	if e := os.WriteFile(key, []byte("fake-test-key"), 0600); e != nil {
		t.Fatal(e)
	}
	tasks := filepath.Join(dir, "tasks.jsonl")
	taskData := taskInput{proofTaskInput: proofTaskInput{ID: "one", Path: "Proof.lean", File: "import Mathlib\n\n" + duplicateAxiomsPrefix + "theorem foo : True := by\n  sorry\n", Decl: "foo"}}
	b, _ := json.Marshal(taskData)
	if e := os.WriteFile(tasks, append(b, '\n'), 0600); e != nil {
		t.Fatal(e)
	}
	model := newFakeAPI([]fakeRule{{Turn: 7, Tool: "finish", Arguments: json.RawMessage(`{"status":"proved","summary":"unused hypothesis h"}`)}}, fakeChaos{})
	const toolchain = "Lean (version test)"
	secret := strings.Repeat("s", 32)
	secretFile := filepath.Join(dir, "node.secret")
	if e := os.WriteFile(secretFile, []byte(secret), 0600); e != nil {
		t.Fatal(e)
	}
	checker := &leanNode{work: t.TempDir(), secret: secret, baseSHA: testBaseSHA, toolchain: toolchain, slots: make(chan struct{}, 1), inflight: map[string]chan struct{}{}}
	checker.run = func(_ context.Context, _, file string) (string, string, int, error) {
		source, err := os.ReadFile(file)
		if err != nil {
			return "", "", -1, err
		}
		if !bytes.Contains(source, []byte("trivial")) {
			return "Check.lean:5:2: error: type mismatch\n", "", 1, nil
		}
		stdout := noAxiomsReport + "\n" // The submitted prefix prints the same line as #print axioms.
		if filepath.Base(file) == "Axioms.lean" {
			stdout += fakeAxiomOutput(t, file, noAxiomsReport)
		}
		return stdout, "", 0, nil
	}
	var checks atomic.Int32
	node := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checks.Add(1)
		checker.ServeHTTP(w, r)
	})
	out := filepath.Join(dir, "out")
	o := runOptions{tasks: tasks, image: image, out: out, model: "mock", effort: "low", leanURL: "http://node", nodeSecretFile: secretFile, keyFile: key, baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{model}}, nodeHTTP: &http.Client{Transport: testTransport{node}}, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 10, budget: 1, allowPeak: true}
	if e := runCommand(context.Background(), o); e != nil {
		t.Fatal(e)
	}
	meta, e := os.ReadFile(filepath.Join(out, "packets/one/meta.json"))
	if e != nil || !strings.Contains(string(meta), `"summary": "unused hypothesis h"`) {
		t.Fatalf("packet summary: %s %v", meta, e)
	}
	packet, e := os.ReadFile(filepath.Join(out, "packets/one/file.lean"))
	if e != nil || !strings.Contains(string(packet), duplicateAxiomsPrefix) || !strings.Contains(string(packet), "trivial") || checks.Load() != 2 || model.snapshot().Requests != 7 {
		t.Fatal(string(packet), checks.Load(), model.snapshot().Requests, e)
	}
	verdict, e := os.ReadFile(filepath.Join(out, "packets/one/check.json"))
	if e != nil {
		t.Fatal(e)
	}
	var saved checkResult
	if e = json.Unmarshal(verdict, &saved); e != nil || !saved.Accepted {
		t.Fatalf("saved verdict: %s (%v)", verdict, e)
	}
	assertNodeVerdict(t, saved, []string{}, noAxiomsReport, testBaseSHA, toolchain)
	var compact bytes.Buffer
	if e := json.Compact(&compact, verdict); e != nil {
		t.Fatal(e)
	}
	t.Logf("packet check.json: %s", compact.Bytes())
	journal, e := os.Open(filepath.Join(out, "journal.jsonl"))
	if e != nil {
		t.Fatal(e)
	}
	defer journal.Close()
	seen := map[string]int{}
	runID := ""
	sc := bufio.NewScanner(journal)
	for sc.Scan() {
		var v map[string]any
		if e = json.Unmarshal(sc.Bytes(), &v); e != nil {
			t.Fatal(e)
		}
		if bytes.Contains(sc.Bytes(), []byte("fake-test-key")) {
			t.Fatal("key logged")
		}
		stamp, ok := v["ts"].(string)
		if !ok {
			t.Fatal(v)
		}
		if _, e = time.Parse("2006-01-02T15:04:05.000Z", stamp); e != nil {
			t.Fatal(stamp, e)
		}
		id, _ := v["run"].(string)
		if id == "" || runID != "" && runID != id {
			t.Fatal(v)
		}
		runID = id
		event, _ := v["event"].(string)
		seen[event]++
		if event == "request" {
			for _, field := range []string{"usage", "first_token_ms", "latency_ms", "http_status", "retry_count", "retry_reasons", "connection_reused", "connection_id", "bytes_sent", "bytes_received", "finish_reason", "tool_calls"} {
				if _, ok := v[field]; !ok {
					t.Fatalf("request missing %s", field)
				}
			}
		}
		if event == "tool" {
			for _, field := range []string{"tool", "args_bytes", "result_bytes", "duration_ms", "result_class"} {
				if _, ok := v[field]; !ok {
					t.Fatalf("tool missing %s", field)
				}
			}
		}
	}
	if sc.Err() != nil {
		t.Fatal(sc.Err())
	}
	for _, event := range []string{"run_start", "request", "tool", "attempt_end", "task_end", "run_end"} {
		if seen[event] == 0 {
			t.Fatalf("missing %s: %v", event, seen)
		}
	}
	transcript, e := os.Open(filepath.Join(out, "transcripts/one/1.jsonl.gz"))
	if e != nil {
		t.Fatal(e)
	}
	gz, e := gzip.NewReader(transcript)
	if e != nil {
		t.Fatal(e)
	}
	defer transcript.Close()
	defer gz.Close()
	scanner := bufio.NewScanner(gz)
	scanner.Buffer(make([]byte, 4096), 16<<20)
	var messages, completions, results int
	for scanner.Scan() {
		var v struct {
			Type    string  `json:"type"`
			Message Message `json:"message"`
			Usage   *Usage  `json:"usage"`
		}
		if e := json.Unmarshal(scanner.Bytes(), &v); e != nil {
			t.Fatal(e)
		}
		if v.Type == "completion" {
			completions++
			if v.Usage == nil || len(v.Message.ToolCalls) == 0 {
				t.Fatalf("incomplete completion: %+v", v)
			}
		}
		if v.Type == "message" {
			messages++
			if v.Message.Role == "tool" {
				results++
				if v.Message.ToolCallID == "" {
					t.Fatal("missing tool call id")
				}
			}
		}
	}
	if scanner.Err() != nil || completions != 7 || messages != 9 || results != 7 {
		t.Fatalf("transcript messages=%d completions=%d results=%d: %v", messages, completions, results, scanner.Err())
	}
	report, e := readReport(out)
	if e != nil || report.Accepted != 1 || report.Total != 1 || report.Tools["lean_check"] != 2 || report.StopReason != "all_tasks_done" || len(report.Tasks) != 1 || report.Tasks[0].Attempts != 1 || report.Tasks[0].Turns != 7 || report.Tasks[0].LastLeanOutcome != "accepted" {
		t.Fatalf("report: %+v %v", report, e)
	}
	var textOutput bytes.Buffer
	if e = reportCommand([]string{out}, &textOutput); e != nil || !strings.Contains(textOutput.String(), "Attempts  Turns  Cost  Last Lean outcome") || !strings.Contains(textOutput.String(), "accepted  1  7") {
		t.Fatalf("report: %s %v", textOutput.String(), e)
	}
	var output bytes.Buffer
	if e = reportCommand([]string{out, "--json"}, &output); e != nil || !json.Valid(output.Bytes()) {
		t.Fatal(output.String(), e)
	}
}

func TestLegacyProofPacketLoads(t *testing.T) {
	out := t.TempDir()
	dir := filepath.Join(out, "packets", "legacy")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string]string{
		"meta.json":  `{"verdict":"kernel_checked"}`,
		"check.json": `{"accepted":true,"decl":"foo","outcome":"accepted","elapsed":0.1,"cache_hit":false}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, "check.json"))
	var check checkResult
	if err != nil || json.Unmarshal(data, &check) != nil || !check.Accepted || check.Outcome != "accepted" {
		t.Fatal("existing accepted packet did not load")
	}
}

// testTransport sends HTTP requests through httptest recorders without opening sockets.
type testTransport struct{ handler http.Handler }

func (t testTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	t.handler.ServeHTTP(recorder, req)
	return recorder.Result(), nil
}

func TestShellLeanCheckUsesTaskValidationAndNode(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source")
	if err := os.Mkdir(source, 0755); err != nil {
		t.Fatal(err)
	}
	image := filepath.Join(dir, "image.tar.gz")
	if err := buildImage(image, []string{"tauceti=" + source}); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(dir, "key")
	if err := os.WriteFile(key, []byte("test-key"), 0600); err != nil {
		t.Fatal(err)
	}
	taskFile := filepath.Join(dir, "tasks")
	taskJSON, _ := json.Marshal(taskInput{proofTaskInput: proofTaskInput{ID: "shell", Path: "Proof.lean", File: "theorem foo : True := by\n  sorry\n", Decl: "foo"}})
	if err := os.WriteFile(taskFile, append(taskJSON, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	model := newFakeAPI([]fakeRule{
		{Turn: 1, Tool: "edit_file", Arguments: json.RawMessage(`{"path":"Proof.lean","old_string":"sorry","new_string":"exact False.elim"}`)},
		{Turn: 2, Tool: "bash", Arguments: json.RawMessage(`{"command":"lean_check Proof.lean"}`)},
		{Turn: 3, Tool: "lean_check", Arguments: json.RawMessage(`{}`)},
		{Turn: 4, Tool: "bash", Arguments: json.RawMessage(`{"command":"lean_check /tmp/other"}`)},
		{Turn: 5, Tool: "edit_file", Arguments: json.RawMessage(`{"path":"Proof.lean","old_string":"exact False.elim","new_string":"trivial"}`)},
		{Turn: 6, Tool: "bash", Arguments: json.RawMessage(`{"command":"lean_check"}`)},
	}, fakeChaos{})
	var checks atomic.Int32
	node := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checks.Add(1)
		var req checkRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		result := checkResult{Accepted: strings.Contains(req.Text, "trivial"), Outcome: "error", ErrorCount: 1}
		if result.Accepted {
			result.Outcome = "accepted"
		}
		_ = json.NewEncoder(w).Encode(result)
	})
	out := filepath.Join(dir, "out")
	options := runOptions{tasks: taskFile, image: image, out: out, model: "mock", leanURL: "http://node", keyFile: key, baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{model}}, nodeHTTP: &http.Client{Transport: testTransport{node}}, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 10, budget: 1, allowPeak: true}
	if err := runCommand(context.Background(), options); err != nil {
		t.Fatal(err)
	}
	if checks.Load() != 2 {
		t.Fatalf("expected shared cache and no check for invalid path, got %d node checks", checks.Load())
	}
	report, err := readReport(out)
	if err != nil || report.Accepted != 1 || report.Tasks[0].LastLeanOutcome != "accepted" {
		t.Fatalf("report: %+v %v", report, err)
	}
	file, err := os.Open(filepath.Join(out, "transcripts/shell/1.jsonl.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	sc := bufio.NewScanner(gz)
	var results []string
	for sc.Scan() {
		var v struct {
			Message Message `json:"message"`
		}
		if err := json.Unmarshal(sc.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		if v.Message.Role == "tool" {
			results = append(results, v.Message.Content)
		}
	}
	if sc.Err() != nil || len(results) != 7 {
		t.Fatalf("results %q: %v", results, sc.Err())
	}
	var shellResult, toolResult checkResult
	if err := json.Unmarshal([]byte(results[1]), &shellResult); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(results[2]), &toolResult); err != nil {
		t.Fatal(err)
	}
	if shellResult.Outcome != toolResult.Outcome || shellResult.Accepted != toolResult.Accepted || !toolResult.ClientCacheHit || !strings.Contains(results[3], "can only check the assigned file") || !strings.Contains(results[5], `"accepted":true`) {
		t.Fatalf("results %q", results)
	}
}

func testClientVerdictCacheCount(t *testing.T) {
	var calls int
	node := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		_ = json.NewEncoder(w).Encode(checkResult{Accepted: true, Outcome: "accepted"})
	})
	r := newVerdictCacheTestClient(node, 2, 64<<10)
	var hits []bool
	for _, proof := range []string{"A", "B", "C", "C", "A"} {
		out, err := r.check(context.Background(), proof, "foo")
		if err != nil || !out.Accepted || out.Outcome != "accepted" {
			t.Fatalf("proof %s: %+v, %v", proof, out, err)
		}
		hits = append(hits, out.ClientCacheHit)
	}
	if calls != 4 || hits[0] || hits[1] || hits[2] || !hits[3] || hits[4] {
		t.Fatalf("node calls=%d, hits for A,B,C,C,A=%v, want 4 calls and [false false false true false]", calls, hits)
	}
	t.Logf("node calls=%d, hits for A,B,C,C,A=%v", calls, hits)
}

func TestClientVerdictCacheBound(t *testing.T) {
	t.Run("count", testClientVerdictCacheCount)
	t.Run("bytes", func(t *testing.T) {
		const byteLimit = 1024
		oversized := checkResult{Outcome: "error", ErrorCount: 1, Region: strings.Repeat("x", 4096)}
		medium := checkResult{Outcome: "error", ErrorCount: 1, Region: strings.Repeat("y", 600)}
		largeJSON, _ := json.Marshal(oversized)
		mediumJSON, _ := json.Marshal(medium)
		if len(largeJSON) <= byteLimit || len(largeJSON) >= 1<<20 || len(mediumJSON) > byteLimit || 2*len(mediumJSON) <= byteLimit {
			t.Fatal("fixture does not exercise both byte limits")
		}
		var calls int
		node := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			calls++
			var request checkRequest
			if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
				t.Error(err)
				return
			}
			result := medium
			if request.Text == "oversized" {
				result = oversized
			}
			_ = json.NewEncoder(w).Encode(result)
		})
		r := newVerdictCacheTestClient(node, 2, byteLimit)
		for range 2 {
			out, err := r.check(context.Background(), "oversized", "foo")
			encoded, _ := json.Marshal(out)
			if err != nil || !bytes.Equal(encoded, largeJSON) {
				t.Fatalf("oversized verdict: outcome=%q diagnostic bytes=%d hit=%t err=%v", out.Outcome, len(out.Region), out.ClientCacheHit, err)
			}
		}
		if calls != 2 || len(r.checkVerdicts.entries) != 0 {
			t.Fatalf("oversized verdict: calls=%d entries=%d, want 2 calls and 0 entries", calls, len(r.checkVerdicts.entries))
		}
		t.Logf("oversized verdict: entries=%d payload bytes=%d node calls=%d", len(r.checkVerdicts.entries), len(largeJSON), calls)
		for _, proof := range []string{"A", "B", "A"} {
			out, err := r.check(context.Background(), proof, "foo")
			if err != nil || out.ClientCacheHit || out.Region != medium.Region {
				t.Fatalf("byte eviction for %s: diagnostic bytes=%d hit=%t err=%v", proof, len(out.Region), out.ClientCacheHit, err)
			}
		}
		if calls != 5 || len(r.checkVerdicts.entries) != 1 || r.checkVerdicts.bytes != len(mediumJSON) {
			t.Fatalf("aggregate byte bound: calls=%d entries=%d retained bytes=%d", calls, len(r.checkVerdicts.entries), r.checkVerdicts.bytes)
		}
		t.Logf("aggregate byte bound: entries=%d payload bytes=%d node calls=%d", len(r.checkVerdicts.entries), r.checkVerdicts.bytes, calls-2)
	})
	t.Run("in_flight", func(t *testing.T) {
		ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		started, release := make(chan struct{}), make(chan struct{})
		var activeCalls, calls atomic.Int32
		var retries int
		node := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			calls.Add(1)
			var request checkRequest
			if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
				t.Error(err)
				return
			}
			result := checkResult{Accepted: true, Outcome: "accepted"}
			switch request.Text {
			case "active":
				if activeCalls.Add(1) == 1 {
					close(started)
				}
				select {
				case <-release:
				case <-req.Context().Done():
					return
				}
			case "retry":
				retries++
				if retries == 1 {
					result = checkResult{Outcome: "infra_error"}
				}
			}
			_ = json.NewEncoder(w).Encode(result)
		})
		r := newVerdictCacheTestClient(node, 2, 64<<10)
		type reply struct {
			result checkResult
			err    error
		}
		checkAsync := func(ctx context.Context) <-chan reply {
			done := make(chan reply, 1)
			go func() {
				result, err := r.requestCheckOnce(ctx, checkRequest{Text: "active", Decl: "foo"}, false)
				done <- reply{result, err}
			}()
			return done
		}
		waitFor := func(ready <-chan struct{}) {
			t.Helper()
			select {
			case <-ready:
			case <-ctx.Done():
				t.Fatal("active check or waiter did not start")
			}
		}
		leader := checkAsync(ctx)
		waitFor(started)
		waiterCtx := &verdictCacheWaitContext{Context: ctx, waiting: make(chan struct{})}
		waiter := checkAsync(waiterCtx)
		waitFor(waiterCtx.waiting)
		cancelCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		cancelWaiterCtx := &verdictCacheWaitContext{Context: cancelCtx, waiting: make(chan struct{})}
		cancelled := checkAsync(cancelWaiterCtx)
		waitFor(cancelWaiterCtx.waiting)
		for _, proof := range []string{"A", "B", "C", "A"} {
			out, err := r.check(ctx, proof, "foo")
			if err != nil || !out.Accepted || out.ClientCacheHit {
				t.Fatalf("eviction during active check for %s: %+v, %v", proof, out, err)
			}
		}
		cancel()
		select {
		case got := <-cancelled:
			if !errors.Is(got.err, context.Canceled) {
				t.Fatalf("cancelled waiter: %+v", got)
			}
		case <-ctx.Done():
			t.Fatal("cancelling a waiter did not release it before the active check completed")
		}
		close(release)
		first, shared := <-leader, <-waiter
		if first.err != nil || !first.result.Accepted || first.result.ClientCacheHit || shared.err != nil || !shared.result.Accepted || !shared.result.ClientCacheHit || activeCalls.Load() != 1 {
			t.Fatalf("leader=%+v waiter=%+v active node calls=%d", first, shared, activeCalls.Load())
		}
		for i, want := range []string{"infra_error", "accepted", "accepted"} {
			out, err := r.check(ctx, "retry", "foo")
			if err != nil || out.Outcome != want || out.ClientCacheHit != (i == 2) {
				t.Fatalf("retry %d: %+v, %v", i, out, err)
			}
		}
		if len(r.checks) != 0 || len(r.checkVerdicts.entries) != 2 || retries != 2 || calls.Load() != 7 {
			t.Fatalf("active=%d completed=%d retry node calls=%d total node calls=%d", len(r.checks), len(r.checkVerdicts.entries), retries, calls.Load())
		}
		t.Logf("entries=%d active node calls=%d retry node calls=%d total node calls=%d", len(r.checkVerdicts.entries), activeCalls.Load(), retries, calls.Load())
	})
}

func newVerdictCacheTestClient(node http.Handler, entries, bytes int) *runState {
	return &runState{
		opts:          runOptions{leanURL: "http://node", nodeHTTP: &http.Client{Transport: testTransport{node}}},
		checkVerdicts: clientVerdictCache{maxEntries: entries, maxBytes: bytes},
	}
}

type verdictCacheWaitContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *verdictCacheWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestClientDoesNotCacheInfrastructureFailure(t *testing.T) {
	calls := 0
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls == 1 {
			_ = json.NewEncoder(w).Encode(checkResult{Outcome: "infra_error", Region: "failed to start"})
			return
		}
		_ = json.NewEncoder(w).Encode(checkResult{Outcome: "accepted", Accepted: true})
	})
	r := &runState{opts: runOptions{leanURL: "http://node", nodeHTTP: &http.Client{Transport: testTransport{handler}}}, checks: map[string]*checkWait{}}
	first, err := r.check(context.Background(), "text", "foo")
	if err != nil || first.Outcome != "infra_error" {
		t.Fatalf("first: %+v %v", first, err)
	}
	second, err := r.check(context.Background(), "text", "foo")
	if err != nil || !second.Accepted || second.CacheHit || second.ClientCacheHit || calls != 2 {
		t.Fatalf("retry: %+v, calls %d, %v", second, calls, err)
	}
	third, err := r.check(context.Background(), "text", "foo")
	if err != nil || !third.ClientCacheHit || calls != 2 {
		t.Fatalf("cached success: %+v, calls %d, %v", third, calls, err)
	}
}

func TestProverPromptSnapshot(t *testing.T) {
	snapshot, err := os.ReadFile("testdata/prover-prompt.txt")
	if err != nil {
		t.Fatal(err)
	}
	defaultPrompt := strings.TrimSuffix(string(snapshot), "\n")
	if strings.Contains(defaultPrompt, "proof-golf") {
		t.Fatal("the default snapshot contains the mandatory proof-golf instruction")
	}
	image, _, tasks := integrationFixtures(t, 1)
	secretFile := filepath.Join(t.TempDir(), "node-secret")
	if err := os.WriteFile(secretFile, []byte(strings.Repeat("a", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	const instruction = " After a successful check, make a short proof-golf pass; check any edited proof again before finish."
	for _, tc := range []struct {
		name string
		flag []string
		want string
	}{
		{"default", nil, defaultPrompt},
		{"opt_in", []string{"--golf"}, defaultPrompt + instruction},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prompts := make(chan string, 1)
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req fakeRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) == 0 || req.Messages[0].Role != "system" {
					t.Errorf("malformed model request: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				prompts <- req.Messages[0].Content
				w.Header().Set("Content-Type", "text/event-stream")
				fakeEvent(w, map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}})
				_, _ = w.Write([]byte("data: [DONE]\n\n"))
			}))
			defer model.Close()
			args := []string{"--no-sandbox", "--tasks", tasks, "--image", image, "--out", t.TempDir(), "--base-url", model.URL, "--lean-url", model.URL, "--node-secret-file", secretFile, "--budget-usd", "1", "--max-turns", "1"}
			if err := parseRun(append(args, tc.flag...)); err != nil {
				t.Fatal(err)
			}
			select {
			case got := <-prompts:
				if got != tc.want {
					t.Fatalf("prover prompt differs from snapshot for %s: %q", tc.name, got)
				}
			default:
				t.Fatal("model received no system prompt")
			}
		})
	}
}

func TestNodeClientsIncludeHTTPStatus(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
		status           int
	}{
		{"unavailable", "node unavailable\n", "node: HTTP 500: node unavailable", http.StatusInternalServerError},
		{"unauthorized", "missing secret\n", "node: HTTP 401 Unauthorized: missing secret", http.StatusUnauthorized},
	} {
		for _, endpoint := range []string{"check", "elab", "search"} {
			t.Run(tc.name+"/"+endpoint, func(t *testing.T) {
				node := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					if req.URL.Path != "/"+endpoint {
						t.Errorf("path = %q", req.URL.Path)
					}
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				})
				r := &runState{opts: runOptions{leanURL: "http://node", nodeHTTP: &http.Client{Transport: testTransport{node}}}, checks: map[string]*checkWait{}}
				var err error
				switch endpoint {
				case "check":
					_, err = r.check(context.Background(), "text", "foo")
				case "elab":
					_, err = (&generator{run: r}).callElab(context.Background(), "text", "foo")
				case "search":
					_, err = r.search(context.Background(), "text", "foo")
				}
				if err == nil || err.Error() != tc.want {
					t.Fatalf("error = %v, want %q", err, tc.want)
				}
			})
		}
	}
}
