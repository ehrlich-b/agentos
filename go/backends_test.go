package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func backendRunFixture(t *testing.T, tasks int, config string, dispatch func(http.ResponseWriter, *http.Request, task, int)) runOptions {
	t.Helper()
	o := readRunFixture(t, tasks)
	o.backendsFile = filepath.Join(t.TempDir(), "backends.json")
	if err := os.WriteFile(o.backendsFile, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	o.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "" {
			t.Error("backend sent unexpected Authorization")
		}
		var body fakeRequest
		data := new(bytes.Buffer)
		if _, err := data.ReadFrom(req.Body); err != nil || json.Unmarshal(data.Bytes(), &body) != nil {
			t.Errorf("read request body: %v", err)
			http.Error(w, "invalid", 400)
			return
		}
		req.Body = io.NopCloser(data)
		modelTask, turn, _ := fakeTask(body.Messages)
		dispatch(w, req, modelTask, turn)
	})}}
	return o
}

const twoBackends = `[
	{"name":"one","base_url":"http://one","model":"mock","key_file":"none","headers":{"X-Backend":"one"},"max_inflight":2},
	{"name":"two","base_url":"http://two","model":"mock","key_file":"none","headers":{"X-Backend":"two"},"max_inflight":2}
]`

func scriptedReadAPI() *fakeAPI {
	return newFakeAPI([]fakeRule{
		{Turn: 1, Tool: "submit_answer", Arguments: json.RawMessage(`{"answer":{"summary":"too long"}}`)},
		{Tool: "submit_answer", Arguments: json.RawMessage(`{"answer":{"summary":"ok"}}`)},
	}, fakeChaos{})
}

func serveBackendFake(api *fakeAPI, w http.ResponseWriter, req *http.Request) {
	req.Header.Set("Authorization", "Bearer disposable")
	api.ServeHTTP(w, req)
}

func TestBackendAffinity(t *testing.T) {
	var mu sync.Mutex
	endpoints := map[string][]string{}
	one, two := scriptedReadAPI(), scriptedReadAPI()
	o := backendRunFixture(t, 20, twoBackends, func(w http.ResponseWriter, req *http.Request, job task, _ int) {
		host := req.URL.Host
		if req.Header.Get("X-Backend") != host {
			t.Errorf("request %s headers = %v", host, req.Header)
		}
		mu.Lock()
		endpoints[job.ID] = append(endpoints[job.ID], host)
		mu.Unlock()
		api := one
		if host == "two" {
			api = two
		}
		serveBackendFake(api, w, req)
	})
	o.lanes = 8
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	rows, err := readAnswers(o.out, false)
	if err != nil || len(rows) != 20 || len(endpoints) != 20 {
		t.Fatalf("answered %d, reached %d: %v", len(rows), len(endpoints), err)
	}
	for id, hosts := range endpoints {
		if len(hosts) != 2 || hosts[0] != hosts[1] || hosts[0] != rows[id].Backend {
			t.Errorf("task %s endpoints %v, answer backend %s", id, hosts, rows[id].Backend)
		}
	}
	report, err := readReport(o.out)
	if err != nil || len(report.Backends) != 2 || report.Backends["one"].Accepted+report.Backends["two"].Accepted != 20 || report.Backends["one"].Accepted == 0 || report.Backends["two"].Accepted == 0 {
		t.Fatalf("backend report = %+v, %v", report.Backends, err)
	}
	if report.Reconciliation.AttemptsStarted != 20 || report.Reconciliation.RequestsOK != 40 {
		t.Fatalf("reconciliation = %+v", report.Reconciliation)
	}
	o.resume = o.out
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	replayed, err := readReport(o.out)
	if err != nil || replayed.Accepted != 20 || replayed.Reconciliation.RequestsOK != 40 {
		t.Fatalf("resumed report = %+v, %v", replayed, err)
	}
}

func TestBackendFailover(t *testing.T) {
	for _, budget := range []bool{false, true} {
		t.Run(fmt.Sprintf("budget=%t", budget), func(t *testing.T) {
			config := twoBackends
			if budget {
				config = strings.Replace(config, `"headers":{"X-Backend":"one"}`, `"price":[0,0,1000],"budget_usd":0.1,"headers":{"X-Backend":"one"}`, 1)
			}
			var calls []string
			one, two := scriptedReadAPI(), scriptedReadAPI()
			o := backendRunFixture(t, 1, config, func(w http.ResponseWriter, req *http.Request, _ task, turn int) {
				host := req.URL.Host
				calls = append(calls, fmt.Sprintf("%s:%d", host, turn))
				if host == "one" && turn > 1 && !budget {
					http.Error(w, "outage", http.StatusServiceUnavailable)
					return
				}
				if host == "one" {
					serveBackendFake(one, w, req)
				} else {
					serveBackendFake(two, w, req)
				}
			})
			o.maxTokens = 100
			o.lanes = 1
			if err := runCommand(context.Background(), o); err != nil {
				t.Fatal(err)
			}
			want := "one:1,one:2,one:2,one:2,two:1,two:2"
			reason := "backend_unavailable"
			if budget {
				want, reason = "one:1,two:1,two:2", "backend_budget"
			}
			if strings.Join(calls, ",") != want {
				t.Fatalf("requests = %v, want %s", calls, want)
			}
			data, err := os.ReadFile(filepath.Join(o.out, "journal.jsonl"))
			if err != nil || !bytes.Contains(data, []byte(`"event":"cache_cold_restart"`)) || !bytes.Contains(data, []byte(`"reason":"`+reason+`"`)) {
				t.Fatalf("missing cache-cold restart: %v\n%s", err, data)
			}
			report, err := readReport(o.out)
			if err != nil || report.Accepted != 1 || report.Backends["one"].Accepted != 0 || report.Backends["two"].Accepted != 1 || report.Reconciliation.AttemptsStarted != 2 {
				t.Fatalf("backend report = %+v, %v", report, err)
			}
		})
	}
}

func TestReadRunAllProviderAdapters(t *testing.T) {
	planTestCredential(t)
	o := readRunFixture(t, 3)
	o.lanes, o.planTransport = 1, "http"
	_, key, _ := integrationFixtures(t, 1)
	o.backendsFile = filepath.Join(t.TempDir(), "backends.json")
	config := fmt.Sprintf(`[
		{"name":"sail","provider":"sail","base_url":"http://sail","key_file":%q},
		{"name":"luna","provider":"openai-plan","base_url":"http://luna","model":"gpt-6-luna","headers":{"X-Job":"test"}},
		{"name":"proxy","base_url":"http://proxy","model":"DeepSeek-V4.1-Flash-1017","key_file":"none","price":"0,0,0"}
	]`, key)
	if err := os.WriteFile(o.backendsFile, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	fake := newFakeAPI([]fakeRule{{Tool: "submit_answer", Arguments: json.RawMessage(`{"answer":{"summary":"ok"}}`)}}, fakeChaos{})
	o.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Host {
		case "sail":
			if req.Header.Get("X-Sail-Completion-Window") != "balanced" || req.Header.Get("Authorization") == "" {
				t.Errorf("Sail headers = %v", req.Header)
			}
			fake.ServeHTTP(w, req)
		case "luna":
			var body struct {
				Model, Instructions string
				Tools               []struct {
					Name   string
					Strict *bool
				}
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.Model != "gpt-6-luna" || body.Instructions != readSystemPrompt || len(body.Tools) != 2 || body.Tools[1].Name != "submit_answer" || body.Tools[1].Strict == nil || *body.Tools[1].Strict {
				t.Errorf("Luna request = %+v, %v", body, err)
			}
			if req.Header.Get("Authorization") != "Bearer access-secret" || req.Header.Get("X-Job") != "test" {
				t.Errorf("incorrect Luna authentication or extra header")
			}
			fakeEvent(w, map[string]any{"type": "response.output_item.done", "output_index": 0, "item": map[string]any{"type": "function_call", "call_id": "call1", "name": "submit_answer", "arguments": `{"answer":{"summary":"ok"}}`}})
			fakeEvent(w, map[string]any{"type": "response.completed", "response": map[string]any{"usage": map[string]any{"input_tokens": 100, "output_tokens": 20}}})
		case "proxy":
			if req.Header.Get("Authorization") != "" {
				t.Error("proxy received Authorization")
			}
			serveBackendFake(fake, w, req)
		default:
			http.Error(w, "unexpected backend", http.StatusBadRequest)
		}
	})}}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	rows, err := readAnswers(o.out, false)
	if err != nil || len(rows) != 3 {
		t.Fatalf("answers = %+v, %v", rows, err)
	}
	if row := rows["read-1"]; row.Backend != "sail" || row.USD <= 0 {
		t.Errorf("Sail answer = %+v", row)
	}
	if row := rows["read-2"]; row.Backend != "luna" || row.USD != 0 || row.APIEquivalentUSD <= 0 {
		t.Errorf("Luna answer = %+v", row)
	}
	if row := rows["read-3"]; row.Backend != "proxy" || row.USD != 0 || row.APIEquivalentUSD != 0 {
		t.Errorf("proxy answer = %+v", row)
	}
}

func TestBackendBudgetAfterPartialStream(t *testing.T) {
	config := strings.Replace(twoBackends, `"headers":{"X-Backend":"one"}`, `"price":[0,0,1000],"budget_usd":0.1,"headers":{"X-Backend":"one"}`, 1)
	var calls []string
	api := scriptedReadAPI()
	o := backendRunFixture(t, 1, config, func(w http.ResponseWriter, req *http.Request, _ task, turn int) {
		calls = append(calls, fmt.Sprintf("%s:%d", req.URL.Host, turn))
		if req.URL.Host == "one" {
			fakeEvent(w, map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "partial"}}}})
			return
		}
		serveBackendFake(api, w, req)
	})
	o.lanes, o.maxTokens = 1, 100
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if want := "one:1,two:1,two:2"; strings.Join(calls, ",") != want {
		t.Fatalf("requests = %v, want %s", calls, want)
	}
	report, err := readReport(o.out)
	if err != nil || report.Backends["one"].USD != 0.1 || report.Backends["two"].Accepted != 1 {
		t.Fatalf("backend report = %+v, %v", report.Backends, err)
	}
}
