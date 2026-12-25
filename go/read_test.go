package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const summarySchema = `{"type":"object","properties":{"summary":{"type":"string","maxLength":4}},"required":["summary"],"additionalProperties":false}`

func TestReadTasksMixed(t *testing.T) {
	_, _, name := integrationFixtures(t, 1)
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(f, "\n{\"id\":\"read\",\"kind\":\"read\",\"prompt\":\"Summarize\",\"inline\":[\"docs/a.txt\"],\"schema\":%s,\"max_turns\":6}\n", summarySchema)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := readTasks(name)
	if err != nil || len(tasks) != 2 || tasks[0].isRead() || !tasks[1].isRead() || tasks[1].MaxTurns != 6 {
		t.Fatalf("tasks = %+v, %v", tasks, err)
	}
}

func TestReadInline(t *testing.T) {
	world := &World{files: map[string]string{"/work/docs/a": "a\nb", "/work/docs/b": "é猫abc", "/work/docs/c": "skipped"}}
	job := task{taskInput: taskInput{
		proofTaskInput: proofTaskInput{ID: "one"},
		Prompt:         "Shared preamble\nUnique prompt",
		Schema:         json.RawMessage(summarySchema),
		Inline:         []string{"docs/a", "docs/b", "docs/c"},
	}}
	msg, err := job.readMessage(world, 7)
	if err != nil {
		t.Fatal(err)
	}
	want := "Shared preamble\nUnique prompt\n\n=== FILE docs/a ===\na\nb\n\n=== FILE docs/b ===\né"
	if !strings.HasPrefix(msg, want) || !strings.Contains(msg, "truncated") || strings.Contains(msg, "�") || strings.Contains(msg, "skipped") {
		t.Fatalf("message = %q", msg)
	}
	job.Inline = []string{"missing"}
	if _, err := job.readMessage(world, 0); err == nil {
		t.Fatal("missing image entry accepted")
	}
}

func TestReadSchema(t *testing.T) {
	schema, err := parseReadSchema(json.RawMessage(`{
		"type":"object", "required":["labels","count"], "additionalProperties":{"type":"null"},
		"properties":{"labels":{"type":"array","items":{"enum":["猫",true],"maxLength":1}},"count":{"type":"integer","enum":[3]}}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ answer, feedback string }{
		{`{"answer":{"labels":["猫",true],"count":3.0,"extra":null}}`, ""},
		{`{"answer":{"labels":["dogs"],"count":3,"extra":false}}`, `$.labels[0]`},
		{`{"answer":{"labels":[],"count":3,"extra":false}}`, `$.extra`},
		{`{"answer":{"labels":[],"count":3.5}}`, `$.count`},
		{`{"answer":{"labels":[]}}`, `$.count`},
		{`{"answer":null}`, `expected object`},
		{`{}`, `answer is required`},
		{`{"answer":{"labels":[],"count":3}} trailing`, `invalid tool arguments`},
	} {
		_, _, err := submitReadAnswer(schema, tc.answer)
		if (tc.feedback == "" && err != nil) || (tc.feedback != "" && (err == nil || !strings.Contains(err.Error(), tc.feedback))) {
			t.Errorf("%s: feedback %v, want %q", tc.answer, err, tc.feedback)
		}
	}
}

func readRunFixture(t *testing.T, count int) runOptions {
	t.Helper()
	image, _, tasks := integrationFixtures(t, 1)
	var lines bytes.Buffer
	for i := 1; i <= count; i++ {
		fmt.Fprintf(&lines, "{\"id\":\"read-%d\",\"kind\":\"read\",\"prompt\":\"Shared preamble\\nTask %d\",\"schema\":%s,\"max_turns\":6}\n", i, i, summarySchema)
	}
	if err := os.WriteFile(tasks, lines.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	return runOptions{tasks: tasks, image: image, out: filepath.Join(t.TempDir(), "run"), baseURL: "http://model", model: "mock", lanes: 2, attempts: 1, maxTurns: 8, maxTokens: 1024, budget: 1}
}

func TestReadRunFakeAPI(t *testing.T) {
	o := readRunFixture(t, 3)
	api := newFakeAPI([]fakeRule{
		{TaskID: "read-2", Turn: 1, Tool: "submit_answer", Arguments: json.RawMessage(`{"answer":{"summary":"too long"}}`)},
		{TaskID: "read-2", LastToolContains: "$.summary", Tool: "submit_answer", Arguments: json.RawMessage(`{"answer":{"summary":"done"}}`)},
		{Tool: "submit_answer", Arguments: json.RawMessage(`{"answer":{"summary":"done"}}`)},
	}, fakeChaos{})
	_, o.keyFile, _ = integrationFixtures(t, 1)
	o.modelHTTP = &http.Client{Transport: testTransport{api}}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	rows, err := readAnswers(o.out, false)
	if err != nil || len(rows) != 3 || rows["read-2"].Turns != 2 || rows["read-1"].Turns != 1 || rows["read-3"].Usage.Completion == 0 {
		t.Fatalf("answers = %+v, %v", rows, err)
	}
	report, err := readReport(o.out)
	if err != nil || report.Accepted != 3 || report.CheckMode != "schema" || report.Reconciliation.RequestsOK != 4 {
		t.Fatalf("report = %+v, %v", report, err)
	}
	o.resume = o.out
	before := api.snapshot()
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if before.Requests != api.snapshot().Requests {
		t.Fatal("resume sent model requests for completed answers")
	}
}

func TestReadCanaryAndRepeatedInvalid(t *testing.T) {
	o := readRunFixture(t, 3)
	o.attempts, o.canary = 3, 1
	api := newFakeAPI([]fakeRule{{Tool: "submit_answer", Arguments: json.RawMessage(`{"answer":{"summary":"too long"}}`)}}, fakeChaos{})
	_, o.keyFile, _ = integrationFixtures(t, 1)
	o.modelHTTP = &http.Client{Transport: testTransport{api}}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	r, err := readReport(o.out)
	if err != nil || r.Total != 1 || r.Failures["stuck_rejection"] != 1 || r.Reconciliation.RequestsOK != 3 || r.Sessions != 1 {
		t.Fatalf("report = %+v, %v", r, err)
	}
	journal, err := os.ReadFile(filepath.Join(o.out, "journal.jsonl"))
	if err != nil || !bytes.Contains(journal, []byte(`"median_turns":3`)) || !bytes.Contains(journal, []byte(`"event":"canary"`)) {
		t.Fatalf("canary event missing: %v", err)
	}
}

func TestReadProxyNoKeyAndHeaders(t *testing.T) {
	o := readRunFixture(t, 1)
	o.keyFile = "none"
	o.priceSet, o.budget = true, 0
	headers := modelHeaderFlag{&o.headers}
	for _, value := range []string{"X-Arli-Job=rhmap", "X-Metadata=one=two", "X-Metadata=three"} {
		if err := headers.Set(value); err != nil {
			t.Fatal(err)
		}
	}
	if err := headers.Set("Authorization=secret"); err == nil {
		t.Fatal("accepted provider-owned Authorization header")
	}
	api := newFakeAPI([]fakeRule{{Tool: "submit_answer", Arguments: json.RawMessage(`{"answer":{"summary":"ok"}}`)}}, fakeChaos{})
	o.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if _, hasAuth := req.Header["Authorization"]; hasAuth {
			t.Error("unexpected Authorization header")
		}
		if req.Header.Get("X-Arli-Job") != "rhmap" || strings.Join(req.Header.Values("X-Metadata"), ",") != "one=two,three" {
			t.Errorf("headers = %v", req.Header)
		}
		// The fake handler itself requires a disposable bearer key.
		req.Header.Set("Authorization", "Bearer test")
		api.ServeHTTP(w, req)
	})}}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	rows, err := readAnswers(o.out, false)
	if err != nil || rows["read-1"].ID == "" || rows["read-1"].USD != 0 {
		t.Fatalf("answers = %+v, %v", rows, err)
	}
}
