package main

import (
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// fakeRule is matched in order. Zero-valued match fields are wildcards.
type fakeScriptTool struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}
type fakeRule struct {
	TaskID           string           `json:"task_id"`
	Turn             int              `json:"turn"`
	LastToolContains string           `json:"last_tool_contains"`
	Tool             string           `json:"tool"`
	ToolCalls        []fakeScriptTool `json:"tool_calls"`
	Arguments        json.RawMessage  `json:"arguments"`
	Text             string           `json:"text"`
}
type fakeChaos struct{ Rate429, Rate500, Cut, Slow, TokensPerSecond float64 }

func parseChaos(spec string) (fakeChaos, error) {
	var c fakeChaos
	if spec == "" {
		return c, nil
	}
	for _, part := range strings.Split(spec, ",") {
		p := strings.SplitN(part, "=", 2)
		if len(p) != 2 {
			return c, fmt.Errorf("invalid chaos setting %q", part)
		}
		v, e := strconv.ParseFloat(p[1], 64)
		if e != nil || v < 0 {
			return c, fmt.Errorf("invalid chaos value %q", part)
		}
		switch p[0] {
		case "429":
			c.Rate429 = v
		case "500":
			c.Rate500 = v
		case "cut":
			c.Cut = v
		case "slow":
			c.Slow = v
		case "tps":
			c.TokensPerSecond = v
		default:
			return c, fmt.Errorf("unknown chaos setting %q", p[0])
		}
		if p[0] != "tps" && v > 1 {
			return c, fmt.Errorf("probability exceeds 1: %q", part)
		}
	}
	return c, nil
}

type fakeRequest struct {
	Model    string          `json:"model"`
	Messages []Message       `json:"messages"`
	Tools    json.RawMessage `json:"tools"`
	Stream   bool            `json:"stream"`
}
type fakeStats struct {
	Requests         int64   `json:"requests"`
	PromptTokens     int64   `json:"prompt_tokens"`
	HitTokens        int64   `json:"prompt_cache_hit_tokens"`
	MissTokens       int64   `json:"prompt_cache_miss_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	CacheHitShare    float64 `json:"cache_hit_share"`
	Connections      int64   `json:"connections"`
	InFlight         int64   `json:"in_flight"`
}
type fakeAPI struct {
	mu                                              sync.Mutex
	cache                                           map[[32]byte]bool
	stats                                           fakeStats
	rules                                           []fakeRule
	chaos                                           fakeChaos
	rng                                             *rand.Rand
	vllm                                            bool
	firstToken, jitter, stallDuration, slowDuration time.Duration
	stallRate                                       float64
}

func newFakeAPI(rules []fakeRule, chaos fakeChaos) *fakeAPI {
	return &fakeAPI{cache: map[[32]byte]bool{}, rules: rules, chaos: chaos, rng: rand.New(rand.NewSource(1))}
}
func (f *fakeAPI) connState(_ net.Conn, state http.ConnState) {
	if state == http.StateNew {
		f.mu.Lock()
		f.stats.Connections++
		f.mu.Unlock()
	}
}
func (f *fakeAPI) snapshot() fakeStats {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.stats
	if s.PromptTokens > 0 {
		s.CacheHitShare = float64(s.HitTokens) / float64(s.PromptTokens)
	}
	return s
}
func validFakeMessages(ms []Message) error {
	pending := map[string]bool{}
	seen := map[string]bool{}
	usesTools := false
	for _, m := range ms {
		if len(m.ToolCalls) > 0 || m.Role == "tool" {
			usesTools = true
		}
	}
	for _, m := range ms {
		if len(pending) > 0 && m.Role != "tool" {
			return fmt.Errorf("missing tool results")
		}
		switch m.Role {
		case "assistant":
			if usesTools && m.Reasoning == "" {
				return fmt.Errorf("assistant reasoning_content required for tool calls")
			}
			for _, c := range m.ToolCalls {
				if c.ID == "" || seen[c.ID] {
					return fmt.Errorf("invalid tool call id")
				}
				pending[c.ID] = true
				seen[c.ID] = true
			}
		case "tool":
			if !pending[m.ToolCallID] {
				return fmt.Errorf("unmatched tool_call_id")
			}
			delete(pending, m.ToolCallID)
		case "user", "system":
		default:
			return fmt.Errorf("invalid message role")
		}
	}
	if len(pending) > 0 {
		return fmt.Errorf("missing tool results")
	}
	return nil
}
func (f *fakeAPI) usage(req fakeRequest, answer Message) Usage {
	// Hash consecutive 256-byte prefix blocks, so any change invalidates all later blocks.
	tools, _ := json.Marshal(req.Tools)
	var b strings.Builder
	b.Write(tools)
	for _, m := range req.Messages {
		v, _ := json.Marshal(m)
		b.WriteByte('\n')
		b.Write(v)
	}
	raw := b.String()
	total := int64((len(raw) + 3) / 4)
	var hit int64
	f.mu.Lock()
	if f.vllm && len(f.cache) > 8192 {
		f.cache = map[[32]byte]bool{}
	}
	hash := sha256.New()
	for end := 256; end <= len(raw); end += 256 {
		_, _ = io.WriteString(hash, raw[end-256:end])
		var key [sha256.Size]byte
		copy(key[:], hash.Sum(nil))
		if f.cache[key] && hit == int64(end/4-64) {
			hit += 64
		}
		if f.vllm && len(f.cache) >= 8192 && !f.cache[key] {
			f.cache = map[[32]byte]bool{}
		}
		f.cache[key] = true
	}
	f.mu.Unlock()
	a, _ := json.Marshal(answer)
	u := Usage{PromptCacheHit: hit, PromptCacheMiss: total - hit, Completion: int64((len(a) + 3) / 4)}
	u.Details.Reasoning = int64((len(answer.Reasoning) + 3) / 4)
	return u
}
func fakeTask(ms []Message) (task, int, string) {
	var t task
	turn := 1
	last := ""
	for _, m := range ms {
		if m.Role == "user" && t.ID == "" {
			_, v, ok := strings.Cut(m.Content, "Task: ")
			if i := strings.LastIndex(m.Content, readTaskMarker); i >= 0 {
				v, ok = m.Content[i+len(readTaskMarker):], true
			}
			if ok {
				_ = json.Unmarshal([]byte(v), &t)
			}
		}
		if m.Role == "assistant" {
			turn++
		}
		if m.Role == "tool" {
			last = m.Content
		}
	}
	return t, turn, last
}
func fakeCall(name string, args any, turn int) Message {
	raw, _ := json.Marshal(args)
	c := ToolCall{ID: fmt.Sprintf("call-%d", turn), Type: "function"}
	c.Function.Name = name
	c.Function.Arguments = string(raw)
	return Message{Role: "assistant", Reasoning: "I will inspect and verify the proof.", ToolCalls: []ToolCall{c}}
}
func (f *fakeAPI) response(req fakeRequest) Message {
	if f.vllm && len(req.Messages) > 0 && req.Messages[0].Content == reviewerPrompt {
		return Message{Role: "assistant", Reasoning: "The candidate was inspected.", Content: "VERDICT: likely-ok"}
	}
	t, turn, last := fakeTask(req.Messages)
	for _, r := range f.rules {
		if (r.Turn == 0 || r.Turn == turn) && (r.TaskID == "" || r.TaskID == t.ID) && (r.LastToolContains == "" || strings.Contains(last, r.LastToolContains)) {
			if len(r.ToolCalls) > 0 {
				var calls []ToolCall
				for i, tool := range r.ToolCalls {
					args := string(tool.Arguments)
					if args == "" {
						args = "{}"
					}
					call := ToolCall{Index: i, ID: fmt.Sprintf("call-%d-%d", turn, i), Type: "function"}
					call.Function.Name, call.Function.Arguments = tool.Name, args
					calls = append(calls, call)
				}
				return Message{Role: "assistant", Reasoning: "I will inspect and verify the proof.", ToolCalls: calls}
			}
			if r.Tool != "" {
				var a any = map[string]any{}
				if len(r.Arguments) > 0 {
					_ = json.Unmarshal(r.Arguments, &a)
				}
				return fakeCall(r.Tool, a, turn)
			}
			return Message{Role: "assistant", Reasoning: "I have considered the result.", Content: r.Text}
		}
	}
	switch turn {
	case 1:
		return fakeCall("bash", map[string]string{"command": "cat '" + strings.ReplaceAll(t.Path, "'", "'\\''") + "'"}, turn)
	case 2:
		return fakeCall("bash", map[string]string{"command": "rg -n 'theorem|lemma' ."}, turn)
	case 3:
		return fakeCall("edit_file", map[string]string{"path": t.Path, "old_string": "sorry", "new_string": "exact False.elim"}, turn)
	case 4:
		return fakeCall("lean_check", map[string]string{}, turn)
	case 5:
		return fakeCall("edit_file", map[string]string{"path": t.Path, "old_string": "exact False.elim", "new_string": "trivial"}, turn)
	case 6:
		return fakeCall("lean_check", map[string]string{}, turn)
	default:
		return fakeCall("finish", map[string]string{"status": "proved", "summary": "Proof checked."}, turn)
	}
}
func fakeEvent(w io.Writer, v any) { b, _ := json.Marshal(v); fmt.Fprintf(w, "data: %s\n\n", b) }
func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/stats" && r.Method == "GET" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(f.snapshot())
		return
	}
	if !f.vllm && (!strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") || strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")) == "") {
		http.Error(w, "bearer token required", http.StatusUnauthorized)
		return
	}
	if r.Method == "GET" && r.URL.Path == "/v1/models" {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"object":"list","data":[{"id":"deepseek-flash","object":"model"}]}`)
		return
	}
	if r.Method == "GET" && r.URL.Path == "/user/balance" {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"is_available":true,"balance_infos":[{"currency":"USD","total_balance":"100.00","granted_balance":"0.00","topped_up_balance":"100.00"}]}`)
		return
	}
	if r.Method != "POST" || (r.URL.Path != "/chat/completions" && r.URL.Path != "/v1/chat/completions") {
		http.NotFound(w, r)
		return
	}
	f.mu.Lock()
	f.stats.Requests++
	f.stats.InFlight++
	rateLimit := f.rng.Float64() < f.chaos.Rate429
	serverError := f.rng.Float64() < f.chaos.Rate500
	cut := f.rng.Float64() < f.chaos.Cut
	slow := f.rng.Float64() < f.chaos.Slow
	stall := f.rng.Float64() < f.stallRate
	jitter := time.Duration(0)
	if f.jitter > 0 {
		jitter = time.Duration(f.rng.Int63n(int64(f.jitter)))
	}
	f.mu.Unlock()
	defer func() { f.mu.Lock(); f.stats.InFlight--; f.mu.Unlock() }()
	if rateLimit {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "rate limited", 429)
		return
	}
	if serverError {
		http.Error(w, "server error", 500)
		return
	}
	var req fakeRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20))
	if dec.Decode(&req) != nil {
		http.Error(w, "malformed JSON", 400)
		return
	}
	var extra any
	if dec.Decode(&extra) != io.EOF || len(req.Messages) == 0 {
		http.Error(w, "invalid request", 400)
		return
	}
	if e := validFakeMessages(req.Messages); e != nil {
		http.Error(w, e.Error(), 400)
		return
	}
	answer := f.response(req)
	usage := f.usage(req, answer)
	f.mu.Lock()
	f.stats.PromptTokens += usage.PromptCacheHit + usage.PromptCacheMiss
	f.stats.HitTokens += usage.PromptCacheHit
	f.stats.MissTokens += usage.PromptCacheMiss
	f.stats.CompletionTokens += usage.Completion
	f.mu.Unlock()
	delay := f.firstToken + jitter
	if slow {
		if f.slowDuration > 0 {
			delay += f.slowDuration
		} else {
			delay += time.Second
		}
	}
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
	}
	usageJSON := map[string]any{"prompt_tokens": usage.PromptCacheHit + usage.PromptCacheMiss, "prompt_cache_hit_tokens": usage.PromptCacheHit, "prompt_cache_miss_tokens": usage.PromptCacheMiss, "completion_tokens": usage.Completion, "total_tokens": usage.PromptCacheHit + usage.PromptCacheMiss + usage.Completion, "completion_tokens_details": usage.Details}
	if f.vllm {
		delete(usageJSON, "prompt_cache_hit_tokens")
		delete(usageJSON, "prompt_cache_miss_tokens")
		usageJSON["prompt_tokens_details"] = map[string]any{"cached_tokens": usage.PromptCacheHit}
	}
	finish := "stop"
	if len(answer.ToolCalls) > 0 {
		finish = "tool_calls"
	}
	w.Header().Set("Content-Type", "application/json")
	if !req.Stream {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "fake", "object": "chat.completion", "model": req.Model, "choices": []any{map[string]any{"index": 0, "message": answer, "finish_reason": finish}}, "usage": usageJSON})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	flush := func() {
		if x, ok := w.(http.Flusher); ok {
			x.Flush()
		}
	}
	send := func(delta any, reason any) {
		fakeEvent(w, map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": reason}}})
		flush()
	}
	reasoningKey := "reasoning_content"
	if f.vllm {
		reasoningKey = "reasoning"
	}
	send(map[string]any{reasoningKey: answer.Reasoning}, nil)
	if stall {
		select {
		case <-time.After(f.stallDuration):
		case <-r.Context().Done():
			return
		}
	}
	if f.chaos.TokensPerSecond > 0 {
		delay := time.Duration(float64(time.Second) * float64(usage.Completion) / f.chaos.TokensPerSecond)
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
	}
	if cut {
		if len(answer.ToolCalls) > 0 {
			c := answer.ToolCalls[0]
			c.Function.Arguments = c.Function.Arguments[:len(c.Function.Arguments)/2]
			send(map[string]any{"tool_calls": []ToolCall{c}}, nil)
		}
		return
	}
	if len(answer.ToolCalls) > 0 {
		send(map[string]any{"tool_calls": answer.ToolCalls}, nil)
	} else {
		send(map[string]any{"content": answer.Content}, nil)
	}
	send(map[string]any{}, finish)
	fakeEvent(w, map[string]any{"choices": []any{}, "usage": usageJSON})
	fmt.Fprint(w, "data: [DONE]\n\n")
	flush()
}
func parseFakeAPI(args []string) error {
	f := flag.NewFlagSet("fakeapi", flag.ContinueOnError)
	listen := f.String("listen", "127.0.0.1:18480", "listen address")
	script := f.String("script", "", "JSON rules")
	chaos := f.String("chaos", "", "comma-separated 429,500,cut,slow probabilities and tps")
	if e := f.Parse(args); e != nil {
		return e
	}
	if f.NArg() != 0 {
		return fmt.Errorf("unexpected fakeapi arguments")
	}
	c, e := parseChaos(*chaos)
	if e != nil {
		return e
	}
	var rules []fakeRule
	if *script != "" {
		b, e := os.ReadFile(*script)
		if e != nil {
			return e
		}
		if e = json.Unmarshal(b, &rules); e != nil {
			return e
		}
		for _, rule := range rules {
			if rule.Turn < 0 || (rule.Tool != "" && len(rule.ToolCalls) > 0) {
				return fmt.Errorf("invalid script rule")
			}
			for _, call := range rule.ToolCalls {
				if call.Name == "" || (len(call.Arguments) > 0 && !json.Valid(call.Arguments)) {
					return fmt.Errorf("invalid scripted tool call")
				}
			}
		}
	}
	api := newFakeAPI(rules, c)
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	server := &http.Server{Addr: *listen, Handler: api, ConnState: api.connState, Protocols: protocols, ReadHeaderTimeout: 10 * time.Second}
	return server.ListenAndServe()
}
