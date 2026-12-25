package main

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRequiredLeanVerifierAttemptDeadline(t *testing.T) {
	var checks atomic.Int32
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var check checkRequest
		if err := json.NewDecoder(req.Body).Decode(&check); err != nil || req.URL.Path != "/check" || check.Decl != "foo" || !strings.Contains(check.Text, "trivial") {
			t.Errorf("unexpected Lean request: %s, %s, %v", req.URL.Path, check.Decl, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		checks.Add(1)
		<-req.Context().Done()
	}))
	defer node.Close()

	image, _, tasks := integrationFixtures(t, 1)
	spec := RunSpec{
		Version: 1, Name: "required-lean", World: worldSpec{Image: image, Access: "overlay"},
		Tasks:    tasksSpec{File: tasks, Profile: "lean_proof", Attempts: 1, MaxTurns: 1},
		Profiles: map[string]profileSpec{"lean_proof": {MaxTokens: 1024}},
		Backends: []backendSpec{testSpecBackend("fake", "metered", 1)},
		Verifiers: []verifierSpec{{Name: "lean", Type: "lean", URL: node.URL,
			When: "inline", Authority: "gate", OnReject: "fail"}},
	}
	model := newFakeAPI([]fakeRule{{ToolCalls: []fakeScriptTool{
		{Name: "edit_file", Arguments: json.RawMessage(`{"path":"Proof.lean","old_string":"sorry","new_string":"trivial"}`)},
		{Name: "finish", Arguments: json.RawMessage(`{"status":"proved"}`)},
	}}}, fakeChaos{})
	o := spec.options()
	o.specRun = &specRun{spec: spec}
	o.out = filepath.Join(t.TempDir(), "out")
	o.attemptTimeout, o.leanRetryMax = 750*time.Millisecond, 2*time.Second
	o.nodeHTTP = node.Client()
	o.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		serveBackendFake(model, w, req)
	})}}

	if err := runCommand(t.Context(), o); err != nil {
		t.Fatal(err)
	}
	unchecked := 0
	root := filepath.Join(o.out, "unchecked")
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if path == root && os.IsNotExist(err) {
			return nil
		}
		if err == nil && !entry.IsDir() {
			unchecked++
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	report, err := readReport(o.out)
	if err != nil {
		t.Fatal(err)
	}
	var outcomes []string
	for _, event := range readBusyJournal(t, o.out) {
		if event["event"] == "attempt_end" {
			outcomes = append(outcomes, str(event["outcome"]))
		}
	}
	t.Logf("Lean requests=%d accepted=%d unchecked files=%d infra_error=%d attempt outcomes=%v", checks.Load(), report.Accepted, unchecked, report.InfraErrors, outcomes)
	if checks.Load() != 1 || report.Accepted != 0 || unchecked != 0 || report.InfraErrors != 1 || len(outcomes) != 1 || outcomes[0] != "infra_error" {
		t.Fatal("required Lean check interrupted at the attempt deadline must end as an infrastructure error without publishing")
	}
}

func TestLeanNodeOutageHoldsThroughGateway500(t *testing.T) {
	o := outageRun(t, 1, func(task, int, string) {})
	var requests atomic.Int32
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var check checkRequest
		if err := json.NewDecoder(req.Body).Decode(&check); err != nil || req.URL.Path != "/check" || check.Decl != "foo" || !strings.Contains(check.Text, "trivial") {
			t.Errorf("unexpected gateway request: %s, %s, %v", req.URL.Path, check.Decl, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch requests.Add(1) {
		case 1:
			w.WriteHeader(http.StatusBadGateway)
		case 2:
			w.WriteHeader(http.StatusInternalServerError)
		case 3:
			journal, err := os.ReadFile(filepath.Join(o.out, "journal.jsonl"))
			if err != nil || strings.Contains(string(journal), `"event":"node_up"`) {
				t.Errorf("node_up must wait for a decoded verdict, journal read error: %v", err)
			}
			_ = json.NewEncoder(w).Encode(checkResult{Accepted: true, Outcome: "accepted"})
		default:
			t.Error("unexpected retry after the verdict")
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer gateway.Close()
	o.leanURL, o.nodeHTTP, o.leanRetryMax = gateway.URL, gateway.Client(), 3*time.Second

	if err := runCommand(t.Context(), o); err != nil {
		t.Fatal(err)
	}
	report, err := readReport(o.out)
	if err != nil {
		t.Fatal(err)
	}
	var transitions, outcomes []string
	for _, event := range readBusyJournal(t, o.out) {
		switch event["event"] {
		case "node_down", "node_up":
			transitions = append(transitions, str(event["event"]))
		case "attempt_end":
			outcomes = append(outcomes, str(event["outcome"]))
		}
	}
	t.Logf("gateway requests=%d transitions=%v accepted=%d infra_error=%d attempt outcomes=%v", requests.Load(), transitions, report.Accepted, report.InfraErrors, outcomes)
	if requests.Load() != 3 || strings.Join(transitions, ",") != "node_down,node_up" || report.Accepted != 1 || report.InfraErrors != 0 || len(outcomes) != 1 || outcomes[0] != "accepted" {
		t.Fatal("outage hold must survive HTTP 500 and recover when the gateway serves a verdict")
	}
}
