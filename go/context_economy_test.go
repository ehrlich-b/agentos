package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func captureProofRequests(t *testing.T, configure func(*runOptions), rules []fakeRule) [][]byte {
	t.Helper()
	image, key, tasks := integrationFixtures(t, 1)
	const row = `{"id":"golden","path":"Proof.lean","file":"import Mathlib\n\ntheorem foo : True := by\n  sorry\n","decl":"foo"}`
	if err := os.WriteFile(tasks, []byte(row+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	api := newFakeAPI(rules, fakeChaos{})
	var requests [][]byte
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		requests = append(requests, body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		api.ServeHTTP(w, r)
	})
	o := runOptions{
		provider: "deepseek", tasks: tasks, image: image, out: filepath.Join(t.TempDir(), "out"),
		model: "mock-local", effort: "max", leanURL: "http://node", keyFile: key, baseURL: "http://model",
		modelHTTP: &http.Client{Transport: testTransport{handler}},
		nodeHTTP:  &http.Client{Transport: testTransport{fakeLean()}},
		lanes:     1, attempts: 1, maxTokens: 65536, maxTurns: 3, budget: 1, allowPeak: true,
	}
	if configure != nil {
		configure(&o)
	}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if len(requests) != o.maxTurns || api.snapshot().Requests != int64(o.maxTurns) {
		t.Fatalf("sent %d requests, accepted %d, want %d", len(requests), api.snapshot().Requests, o.maxTurns)
	}
	return requests
}

func TestProofContextDefaultGolden(t *testing.T) {
	requests := captureProofRequests(t, nil, []fakeRule{{
		Turn: 3, Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck"}`),
	}})
	got := append(bytes.Join(requests, []byte("\n")), '\n')
	want, err := os.ReadFile("testdata/proof-requests-default.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("default request bytes changed:\ngot  %s\nwant %s", got, want)
	}
}

func requestMessages(t *testing.T, body []byte) []Message {
	t.Helper()
	var request fakeRequest
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatal(err)
	}
	return request.Messages
}

func TestProofContextLatestReasoning(t *testing.T) {
	requests := captureProofRequests(t, func(o *runOptions) {
		o.contextEconomy.ReplayReasoning = "latest"
	}, []fakeRule{{Turn: 3, Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck"}`)}})
	msg := requestMessages(t, requests[2])
	if err := validFakeMessages(msg); err != nil {
		t.Fatal(err)
	}
	if len(msg) != 6 || msg[2].Reasoning != reasoningOmitted || msg[4].Reasoning != "I will inspect and verify the proof." {
		t.Fatalf("unexpected reasoning replay: %+v", msg)
	}
	if msg[2].ToolCalls[0].ID != msg[3].ToolCallID || msg[4].ToolCalls[0].ID != msg[5].ToolCallID {
		t.Fatal("request broke tool-call pairing")
	}

	cfg := contextOptions{ReplayReasoning: "latest"}
	history := []Message{{Role: "assistant", Content: "a", Reasoning: "old"}, {Role: "assistant", Content: "b", Reasoning: "new"}}
	got, err := json.Marshal(cfg.replay(history, "sail"))
	want := `[{"role":"assistant","content":"a"},{"role":"assistant","content":"b","reasoning_content":"new"}]`
	if err != nil || string(got) != want || history[0].Reasoning != "old" {
		t.Fatalf("optional reasoning: got %s (%v), want %s with original history intact", got, err, want)
	}
	// FakeAPI also requires reasoning on text-only assistant turns when tools
	// are present, and some models emit an empty reasoning field with a call.
	history = append(history[:1], msg[2:4]...)
	history[1].Reasoning = ""
	gotMessages := cfg.replay(history, "openai-compat")
	if err := validFakeMessages(gotMessages); err != nil || gotMessages[0].Reasoning != reasoningOmitted || gotMessages[1].Reasoning != "[Reasoning unavailable.]" {
		t.Fatalf("required empty reasoning: %+v (%v)", gotMessages, err)
	}
}

func TestProofContextCompactToolOutput(t *testing.T) {
	rules := []fakeRule{
		{Turn: 1, Tool: "bash", Arguments: json.RawMessage(`{"command":"cd /work && cat 'Proof.lean'"}`)},
		{Turn: 2, Tool: "bash", Arguments: json.RawMessage(`{"command":"head -99 /work/Proof.lean"}`)},
		{Turn: 3, Tool: "lean_check"},
		{Turn: 4, Tool: "edit_file", Arguments: json.RawMessage(`{"path":"./Proof.lean","old_string":"sorry","new_string":"trivial"}`)},
		{Turn: 5, Tool: "bash", Arguments: json.RawMessage(`{"command":"lean_check"}`)},
		{Turn: 6, Tool: "bash", Arguments: json.RawMessage(`{"command":"cat ./Proof.lean | tail -n 99"}`)},
		{Turn: 7, Tool: "bash", Arguments: json.RawMessage(`{"command":"echo unrelated; cat ./Proof.lean"}`)},
		{Turn: 8, Tool: "edit_file", Arguments: json.RawMessage(`{"path":"./Proof.lean","old_string":"missing","new_string":"bad"}`)},
		{Turn: 9, Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck"}`)},
	}
	requests := captureProofRequests(t, func(o *runOptions) {
		o.contextEconomy.CompactToolOutput = true
		o.maxTurns = len(rules)
	}, rules)
	const fileSummary = `[Superseded file output for "/work/Proof.lean".]`
	const source = "import Mathlib\n\ntheorem foo : True := by\n  trivial\n"
	first := requestMessages(t, requests[1])
	if want := strings.Replace(source, "trivial", "sorry", 1); first[3].Content != want {
		t.Fatalf("first read = %q, want %q", first[3].Content, want)
	}
	afterEdit := requestMessages(t, requests[4])
	if afterEdit[3].Content != fileSummary || afterEdit[5].Content != fileSummary || afterEdit[9].Content != "updated" {
		t.Fatalf("successful edit did not supersede reads: %+v", afterEdit)
	}
	final := requestMessages(t, requests[8])
	var outputs []string
	for _, m := range final {
		if m.Role == "tool" {
			outputs = append(outputs, m.Content)
		}
	}
	latestCheck, err := json.Marshal(checkResult{
		Accepted: true, Outcome: "accepted", SHA: digest(source + "\x00foo"), Decl: "foo",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		fileSummary, fileSummary, "[Superseded lean_check output.]", fileSummary,
		string(latestCheck) + "\n", source, "unrelated\n" + source,
		"old_string must occur exactly once and be nonempty",
	}
	if !slices.Equal(outputs, want) {
		t.Fatalf("got %q, want %q", outputs, want)
	}
}

func TestProofContextFrontLoad(t *testing.T) {
	header := "module\n\npublic import Mathlib\npublic meta import Helpers\n"
	leading := "/-\ntheorem target : False := sorry\nimport Fake\n-/\nnamespace Demo\n"
	target := "theorem target : True := by\n  trivial\n"
	var before, after []string
	for i := 0; i < 150; i++ {
		before = append(before, fmt.Sprintf("-- preceding %03d\n", i))
		after = append(after, fmt.Sprintf("-- following %03d\n", i))
	}
	full := header + leading + strings.Join(before, "") + target + strings.Join(after, "") + "end Demo\n"
	task := task{taskInput: taskInput{proofTaskInput: proofTaskInput{ID: "proof", Path: "Proof.lean", File: full, Decl: "Demo.target"}}}
	want := header + "\n-- Lines omitted from this excerpt: 5–59.\n" +
		strings.Join(before[50:], "") + target + strings.Join(after[:100], "") + "-- Lines omitted from this excerpt: 262–312.\n"
	spec := &specRun{}
	_, _, got, _, _ := spec.assemble(task, runOptions{contextEconomy: contextOptions{FrontLoadContext: true}})
	if !strings.HasPrefix(got, proofExcerptPrefix) {
		t.Fatalf("missing excerpt instruction: %.150s", got)
	}
	gotTask, _, _ := fakeTask([]Message{{Role: "user", Content: got}})
	if gotTask.File != want || gotTask.Path != task.Path || gotTask.Decl != task.Decl {
		t.Fatalf("excerpt = %q, want %q", gotTask.File, want)
	}
	if task.File != full || frontLoadedProof(full, "unknown") != full || frontLoadedProof(header+target, "target") != header+target {
		t.Fatal("source changed or an unneeded excerpt was created")
	}
	if got := frontLoadedProof(header+strings.Join(before, "")+strings.Join(after, "")+target, "target"); !strings.Contains(got, after[0]) || !strings.HasSuffix(got, target) {
		t.Fatal("excerpt at EOF did not borrow surrounding lines from before the declaration")
	}
}

func TestProofContextConfiguration(t *testing.T) {
	f := flag.NewFlagSet("run", flag.ContinueOnError)
	o := runOptions{command: "run", provider: "deepseek"}
	o.contextEconomy.flags(f)
	if o.contextEconomy.enabled() {
		t.Fatal("context options must default off")
	}
	if err := f.Parse([]string{"--replay-reasoning=latest", "--compact-tool-output", "--front-load-context"}); err != nil {
		t.Fatal(err)
	}
	want := contextOptions{ReplayReasoning: "latest", CompactToolOutput: true, FrontLoadContext: true}
	compiled, err := compileLegacySpec(o, f)
	if err != nil || compiled.options().contextEconomy != want {
		t.Fatalf("legacy spec context = %+v, error %v", compiled.Context, err)
	}
	overrides := []string{"context.replay_reasoning=latest", "context.compact_tool_output=true", "context.front_load_context=true"}
	spec, err := loadRunSpec("testdata/tauceti-run-spec.json", overrides)
	if err != nil || spec.options().contextEconomy != want {
		t.Fatalf("spec context = %+v, error %v", spec.Context, err)
	}
	if _, err := loadRunSpec("testdata/tauceti-run-spec.json", []string{"context.replay_reasoning=later"}); err == nil {
		t.Fatal("invalid replay setting accepted")
	}
}

func TestProofContextShellAttribution(t *testing.T) {
	for _, tc := range []struct {
		command string
		path    string
	}{
		{`cd /work/project && sed -n '1,20p' "Source File.lean"`, "/work/project/Source File.lean"},
		{`sed -i -e 's/sorry/trivial/' ./Proof.lean`, "/work/Proof.lean"},
		{`cat ./Proof.lean | tail -60`, "/work/Proof.lean"},
		{`cat Proof.lean second.lean`, ""},
		{`sed -ne '1,20p' *.lean`, ""},
		{`cat "$PWD/Proof.lean"`, ""},
		{`cat Proof.lean | cat second.lean`, ""},
		{`cat Proof.lean; echo unrelated`, ""},
		{`cat Proof.lean > output.lean`, ""},
	} {
		if got := shellContextResult("/work", tc.command, true, false); got.path != tc.path {
			t.Errorf("%s: got %+v, want path %q", tc.command, got, tc.path)
		}
	}
	if got := shellContextResult("/work", "cat Proof.lean", false, false); got.path != "" {
		t.Fatal("failed read was attributed")
	}
}
