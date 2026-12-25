package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestResumePacketBinding(t *testing.T) {
	const skeleton = "import Mathlib\n\ntheorem foo : True := by\n  sorry\ntheorem after : True := True.intro\n"
	image, _, tasks := integrationFixtures(t, 1)
	row, _ := json.Marshal(taskInput{proofTaskInput: proofTaskInput{ID: "golden", Path: "Proof.lean", File: skeleton, Decl: "foo"}})
	if err := os.WriteFile(tasks, append(row, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	spec := RunSpec{Version: 1, Name: "packet-resume", World: worldSpec{Image: image, Access: "overlay"}, Tasks: tasksSpec{File: tasks, Profile: "lean_proof", Attempts: 1, MaxTurns: 1}, Profiles: map[string]profileSpec{"lean_proof": {MaxTokens: 1024}}, Backends: []backendSpec{testSpecBackend("fake", "metered", 1)}, Verifiers: []verifierSpec{{Name: "lean", Type: "lean", URL: "http://node", When: "inline", OnReject: "feedback"}}}
	model := newFakeAPI([]fakeRule{{ToolCalls: []fakeScriptTool{{Name: "edit_file", Arguments: json.RawMessage(`{"path":"Proof.lean","old_string":"sorry","new_string":"trivial"}`)}, {Name: "lean_check"}}}}, fakeChaos{})
	o := spec.options()
	o.out = filepath.Join(t.TempDir(), "original")
	o.specRun = &specRun{spec: spec}
	o.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { serveBackendFake(model, w, r) })}}
	o.nodeHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q checkRequest
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			t.Error(err)
			return
		}
		json.NewEncoder(w).Encode(checkResult{Accepted: true, Outcome: "accepted", SHA: digest(q.Text + "\x00" + q.Decl)})
	})}}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	original := o.out
	for _, name := range []string{"intact", "missing_decl", "empty_decl", "missing_file", "empty_file", "wrong_digest", "altered_suffix", "changed_signature"} {
		t.Run(name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "out")
			err := filepath.Walk(original, func(p string, info os.FileInfo, err error) error {
				if err != nil {
					return err
				}
				rel, err := filepath.Rel(original, p)
				if err != nil {
					return err
				}
				dst := filepath.Join(out, rel)
				if info.IsDir() {
					return os.MkdirAll(dst, 0700)
				}
				b, err := os.ReadFile(p)
				if err != nil {
					return err
				}
				return os.WriteFile(dst, b, 0600)
			})
			if err != nil {
				t.Fatal(err)
			}
			journal := filepath.Join(out, "journal.jsonl")
			b, err := os.ReadFile(journal)
			if err != nil {
				t.Fatal(err)
			}
			first := bytes.SplitN(b, []byte("\n"), 2)[0]
			if err := os.WriteFile(journal, append(first, '\n'), 0600); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(out, "packets", "golden")
			read := func(n string) []byte {
				b, e := os.ReadFile(filepath.Join(dir, n))
				if e != nil {
					t.Fatal(e)
				}
				return b
			}
			write := func(n string, b []byte) {
				if e := os.WriteFile(filepath.Join(dir, n), b, 0600); e != nil {
					t.Fatal(e)
				}
			}
			switch name {
			case "missing_decl":
				if err := os.Remove(filepath.Join(dir, "decl.lean")); err != nil {
					t.Fatal(err)
				}
			case "missing_file":
				if err := os.Remove(filepath.Join(dir, "file.lean")); err != nil {
					t.Fatal(err)
				}
			case "empty_decl":
				write("decl.lean", nil)
			case "empty_file":
				write("file.lean", nil)
			case "wrong_digest":
				var c map[string]any
				if err := json.Unmarshal(read("check.json"), &c); err != nil {
					t.Fatal(err)
				}
				c["sha"] = "wrong"
				b, _ := json.Marshal(c)
				write("check.json", b)
			case "altered_suffix":
				write("file.lean", append(read("file.lean"), []byte("-- altered\n")...))
			case "changed_signature":
				decl := strings.Replace(string(read("decl.lean")), "True", "False", 1)
				file := strings.Replace(string(read("file.lean")), "True", "False", 1)
				write("decl.lean", []byte(decl))
				write("file.lean", []byte(file))
				var c map[string]any
				if err := json.Unmarshal(read("check.json"), &c); err != nil {
					t.Fatal(err)
				}
				c["sha"] = digest("import Mathlib\n\n" + decl + "\x00foo")
				b, _ := json.Marshal(c)
				write("check.json", b)
			}
			before := map[string][]byte{}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				before[e.Name()] = read(e.Name())
			}
			resumed := spec.options()
			resumed.out, resumed.resume = out, out
			resumed.specRun = &specRun{spec: spec}
			var requests atomic.Int32
			failed := newFakeAPI([]fakeRule{{Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck"}`)}}, fakeChaos{})
			resumed.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); serveBackendFake(failed, w, r) })}}
			resumed.nodeHTTP = &http.Client{Transport: testTransport{fakeLean()}}
			_ = runCommand(context.Background(), resumed)
			report, err := readReport(out)
			if err != nil {
				t.Fatal(err)
			}
			want := 0
			if name == "intact" {
				want = 1
			}
			if report.Accepted != want {
				t.Errorf("golden %s accepted=%d, want %d", name, report.Accepted, want)
			}
			if name == "intact" && requests.Load() != 0 {
				t.Errorf("golden recovered but retried %d times", requests.Load())
			}
			entries, err = os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != len(before) {
				t.Errorf("golden packet entries changed")
			}
			for _, e := range entries {
				if !bytes.Equal(read(e.Name()), before[e.Name()]) {
					t.Errorf("golden %s changed", e.Name())
				}
			}
			if name != "intact" {
				log, err := os.Open(journal)
				if err != nil {
					t.Fatal(err)
				}
				data, err := io.ReadAll(log)
				log.Close()
				found := false
				for _, line := range bytes.Split(data, []byte("\n")) {
					var event struct{ Event, Task, Error string }
					if json.Unmarshal(line, &event) == nil && event.Event == "error" && event.Task == "golden" && event.Error == "proof packet incomplete or does not match task" {
						found = true
					}
				}
				if err != nil || !found {
					t.Errorf("golden rejection evidence missing: %s (%v)", data, err)
				}
			}
		})
	}
}
