package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const parityItem = `{"id":%q,"status":"open","lean_home":"TauCeti.Algebra/Fixture.lean","roadmap_refs":["roadmap:1"],"problems":[{"sketch":"Fixture"}]}`

func parityProblem(id, kind string) string {
	return fmt.Sprintf("module\npublic import TauCeti.Base\nnamespace TauCeti.Algebra.Fixture.lean\n/-- %s roadmap:1 -/\ntheorem proof_%s : %s → %s := sorry\n", id, id, kind, kind)
}

func parityModel(id, kind string) http.Handler {
	file := "/work/tauceti/TauCeti/Algebra/Fixture/lean/Problem.lean"
	args, _ := json.Marshal(map[string]string{"command": "cat > " + file + " <<'EOF'\n" + parityProblem(id, kind) + "EOF"})
	check, _ := json.Marshal(map[string]string{"path": file, "decl": "proof_" + id})
	submit, _ := json.Marshal(map[string]any{"path": file, "decl": "proof_" + id, "sketch_index": 0, "difficulty": "medium", "ladder_position": 0})
	return newFakeAPI([]fakeRule{
		{Turn: 1, Tool: "bash", Arguments: args},
		{Turn: 2, Tool: "lean_elab", Arguments: check},
		{Turn: 3, Tool: "submit_problem", Arguments: submit},
		{Turn: 4, Tool: "finish", Arguments: json.RawMessage(`{"summary":"done"}`)},
	}, fakeChaos{})
}

func parityNode(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/elab" {
		_ = json.NewEncoder(w).Encode(elabResult{Outcome: "sorry_only"})
		return
	}
	_ = json.NewEncoder(w).Encode(checkResult{Outcome: "error", ErrorCount: 1})
}

func readParityRows[T any](t *testing.T, path string) []T {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rows []T
	scan := bufio.NewScanner(bytes.NewReader(data))
	for scan.Scan() {
		var row T
		if err := json.Unmarshal(scan.Bytes(), &row); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	if err := scan.Err(); err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestGenerateResumeCountsDurableCanaryOnce(t *testing.T) {
	items, image := generateTestInputs(t, fmt.Sprintf(parityItem+"\n"+parityItem+"\n", "first", "second"))
	for _, journaled := range []bool{false, true} {
		t.Run(fmt.Sprintf("event_%t", journaled), func(t *testing.T) {
			out := t.TempDir()
			text := parityProblem("first", "Nat")
			taskPath := filepath.Join(out, "tasks-gen.jsonl")
			row, err := json.Marshal(generatedProblem{
				ID: "first-proof_first", ItemID: "first", SketchIndex: new(int),
				StatementHash: statementHash(text), Path: "TauCeti/Algebra/Fixture/lean/proof_first.lean",
				File: text, Decl: "proof_first",
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(taskPath, append(row, '\n'), 0600); err != nil {
				t.Fatal(err)
			}
			journalPath := filepath.Join(out, "journal.jsonl")
			journal := `{"event":"run_start","run":"fixture","mode":"generate","ts":"2026-01-01T00:00:00Z"}
{"event":"attempt_start","task":"first","attempt":1}
`
			if journaled {
				journal += `{"event":"tool","task":"first","tool":"submit_problem","result":"accepted"}
`
			}
			if err := os.WriteFile(journalPath, []byte(journal), 0600); err != nil {
				t.Fatal(err)
			}
			first := newFakeAPI([]fakeRule{{Tool: "finish", Arguments: json.RawMessage(`{"summary":"restored"}`)}}, fakeChaos{})
			second := parityModel("second", "Bool")
			model := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				var request fakeRequest
				if err := json.NewDecoder(req.Body).Decode(&request); err != nil || len(request.Messages) < 2 {
					t.Errorf("invalid request: %v", err)
					http.Error(w, "invalid request", http.StatusBadRequest)
					return
				}
				data, _ := json.Marshal(request)
				req.Body = io.NopCloser(bytes.NewReader(data))
				if strings.Contains(request.Messages[1].Content, `"id":"first"`) {
					if !strings.Contains(request.Messages[1].Content, "already submitted or skipped") {
						t.Error("the durable sketch was missed")
					}
					first.ServeHTTP(w, req)
				} else {
					second.ServeHTTP(w, req)
				}
			})
			o := runOptions{
				tasks: items, image: image, resume: out, model: "mock", baseURL: "http://model",
				keyFile:   parityKey(t),
				modelHTTP: &http.Client{Transport: testTransport{model}},
				nodeHTTP:  &http.Client{Transport: testTransport{http.HandlerFunc(parityNode)}},
				lanes:     1, maxTokens: 1024, maxTurns: 4, budget: 1, canary: 1,
				yieldWindow: 100, maxUSDPerProblem: 0.05, minAcceptRate: 0.15,
			}
			for attempt := 1; attempt <= 2; attempt++ {
				if err := runTauCetiGeneration(t, o); err != nil {
					data, _ := os.ReadFile(journalPath)
					t.Fatalf("resume %d: %v\n%s", attempt, err, data)
				}
				rows := readParityRows[generatedProblem](t, taskPath)
				if len(rows) != 2 || rows[0].ID != "first-proof_first" || rows[1].ID != "second-proof_second" {
					t.Fatalf("resume %d: expected two unique accepted rows, got %+v", attempt, rows)
				}
				canaries := 0
				for _, entry := range readParityRows[struct {
					Event             string
					Submits, Problems int
					Passed            bool
				}](t, journalPath) {
					if entry.Event != "canary" {
						continue
					}
					canaries++
					if entry.Submits != 1 || entry.Problems != 1 || !entry.Passed {
						t.Fatalf("resume %d: unexpected canary result %+v", attempt, entry)
					}
				}
				if canaries != 1 {
					t.Fatalf("resume %d: got %d canary records", attempt, canaries)
				}
			}
		})
	}
}

func parityKey(t *testing.T) string {
	t.Helper()
	key := filepath.Join(t.TempDir(), "fixture-key")
	if err := os.WriteFile(key, []byte("test-key"), 0600); err != nil {
		t.Fatal(err)
	}
	return key
}

func TestGenerateCustomEndpointProviderLabel(t *testing.T) {
	items, image := generateTestInputs(t, fmt.Sprintf(parityItem+"\n", "first"))
	model := httptest.NewServer(parityModel("first", "Nat"))
	defer model.Close()
	node := httptest.NewServer(http.HandlerFunc(parityNode))
	defer node.Close()
	secret := filepath.Join(t.TempDir(), "fixture-token")
	if err := os.WriteFile(secret, bytes.Repeat([]byte("x"), 32), 0600); err != nil {
		t.Fatal(err)
	}
	key := parityKey(t)
	for _, tc := range []struct{ name, provider, want string }{
		{"inferred", "", "127.0.0.1"},
		{"explicit", "fixture-provider", "fixture-provider"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := t.TempDir()
			args := []string{
				"--spec", tauCetiSpecFile, "--no-sandbox", "--items", items, "--image", image, "--out", out, "--budget-usd", "1",
				"--base-url", model.URL, "--key-file", key, "--lean-url", node.URL, "--node-secret-file", secret,
			}
			if tc.provider != "" {
				args = append(args, "--provider", tc.provider)
			}
			if err := parseGenerate(args); err != nil {
				data, _ := os.ReadFile(filepath.Join(out, "journal.jsonl"))
				t.Fatalf("%v\n%s", err, data)
			}
			rows := readParityRows[struct{ Provider string }](t, filepath.Join(out, "tasks-gen.jsonl"))
			if len(rows) != 1 || rows[0].Provider != tc.want {
				t.Fatalf("got %+v, want one row labeled %q", rows, tc.want)
			}
		})
	}
}
