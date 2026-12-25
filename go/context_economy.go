package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

type contextOptions struct {
	ReplayReasoning   string `json:"replay_reasoning,omitempty"`
	CompactToolOutput bool   `json:"compact_tool_output,omitempty"`
	FrontLoadContext  bool   `json:"front_load_context,omitempty"`
}

func (o *contextOptions) flags(f *flag.FlagSet) {
	f.StringVar(&o.ReplayReasoning, "replay-reasoning", "all", "assistant reasoning to replay: all or latest")
	f.BoolVar(&o.CompactToolOutput, "compact-tool-output", false, "summarize superseded file and Lean tool results")
	f.BoolVar(&o.FrontLoadContext, "front-load-context", false, "show imports and the target proof's surrounding lines in the first user message")
}

func (o contextOptions) validate() error {
	if !oneOf(o.ReplayReasoning, "", "all", "latest") {
		return fmt.Errorf("invalid replay_reasoning %q: expected all or latest", o.ReplayReasoning)
	}
	return nil
}

func (o contextOptions) enabled() bool {
	return o.ReplayReasoning == "latest" || o.CompactToolOutput || o.FrontLoadContext
}

func (o runOptions) proofRequest(messages []Message, tools []any, maxTokens int) map[string]any {
	replay := o.contextEconomy.replay(messages, o.provider)
	body := map[string]any{"model": o.model, "messages": replay, "tools": tools, "tool_choice": "auto", "stream": true, "stream_options": map[string]any{"include_usage": true}, "max_tokens": maxTokens, "temperature": 1.0, "top_p": 1.0}
	o.setReasoningEffort(body, o.effort)
	return body
}

const reasoningOmitted = "[Earlier reasoning omitted.]"

type contextToolResult struct {
	path string
	lean bool
}

func (o contextOptions) replay(messages []Message, provider string) []Message {
	latestOnly := o.ReplayReasoning == "latest"
	if !latestOnly && !o.CompactToolOutput {
		return messages
	}
	replay := slices.Clone(messages)
	// DeepSeek-compatible tool conversations require a nonempty reasoning
	// field on each assistant message, including text-only continuations.
	requireReasoning := latestOnly && oneOf(provider, "deepseek", "openai-compat") && slices.ContainsFunc(messages, func(m Message) bool {
		return len(m.ToolCalls) > 0 || m.Role == "tool"
	})
	seenAssistant, seenLean := false, false
	var seenFiles map[string]bool
	if o.CompactToolOutput {
		seenFiles = make(map[string]bool)
	}
	for i := len(replay) - 1; i >= 0; i-- {
		m := &replay[i]
		if latestOnly && m.Role == "assistant" {
			switch {
			case requireReasoning && seenAssistant:
				m.Reasoning = reasoningOmitted
			case requireReasoning && m.Reasoning == "":
				m.Reasoning = "[Reasoning unavailable.]"
			case seenAssistant:
				m.Reasoning = ""
				m.omitReasoning = true
			}
			seenAssistant = true
		}
		if !o.CompactToolOutput || m.Role != "tool" {
			continue
		}
		if m.contextResult.lean {
			if seenLean {
				m.Content = "[Superseded lean_check output.]"
			}
			seenLean = true
		} else if file := m.contextResult.path; file != "" {
			if seenFiles[file] {
				m.Content = fmt.Sprintf("[Superseded file output for %q.]", file)
			}
			seenFiles[file] = true
		}
	}
	return replay
}

const proofInstruction = "Change only the proof in this declaration."
const proofTaskPrefix = proofInstruction + " Task: "
const proofExcerptPrefix = proofInstruction + " The file field is an excerpt. Use bash to read the full file at the task path. Task: "
const surroundingProofLines = 200

func (t task) proofUserMessage(frontLoad bool) string {
	prefix := proofTaskPrefix
	if frontLoad {
		if excerpt := frontLoadedProof(t.File, t.Decl); excerpt != t.File {
			t.File = excerpt
			prefix = proofExcerptPrefix
		}
	}
	raw, _ := json.Marshal(t)
	return prefix + string(raw)
}

var leanImportLine = regexp.MustCompile(`^(?:(?:public|private|meta)[ \t]+)*import(?:[ \t]|$)`)

func frontLoadedProof(source, decl string) string {
	if strings.Count(source, "\n") <= surroundingProofLines {
		return source
	}
	code, err := maskLean(source)
	if err != nil {
		return source
	}
	start, end, err := proofRegion(code, decl)
	if err != nil {
		return source
	}
	lines := strings.SplitAfter(source, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	first := strings.Count(code[:start], "\n")
	last := first + 1 + strings.Count(strings.TrimRight(code[start:end], " \t\r\n"), "\n")
	header := 0
	for i, line := range strings.Split(code[:start], "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if line != "module" && line != "prelude" && !leanImportLine.MatchString(line) {
			break
		}
		header = i + 1
	}

	before := min(first-header, surroundingProofLines/2)
	after := min(len(lines)-last, surroundingProofLines-before)
	lo, hi := max(header, first-(surroundingProofLines-after)), last+after
	if lo == header && hi == len(lines) {
		return source
	}
	var excerpt strings.Builder
	excerpt.WriteString(strings.Join(lines[:header], ""))
	if lo > header {
		fmt.Fprintf(&excerpt, "\n-- Lines omitted from this excerpt: %d–%d.\n", header+1, lo)
	}
	excerpt.WriteString(strings.Join(lines[lo:hi], ""))
	if hi < len(lines) {
		fmt.Fprintf(&excerpt, "-- Lines omitted from this excerpt: %d–%d.\n", hi+1, len(lines))
	}
	return excerpt.String()
}
