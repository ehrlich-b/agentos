package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

const replayContextTokens = 128 * 1024
const replayCharsPerToken = 3.5

type replayRecord struct {
	Type    string  `json:"type"`
	Turn    int     `json:"turn"`
	Message Message `json:"message"`
	Error   string  `json:"error"`
}

func TestProofContextReplay(t *testing.T) {
	dir := os.Getenv("AGENTOS_CONTEXT_REPLAY_DIR")
	if dir == "" {
		t.Skip("set AGENTOS_CONTEXT_REPLAY_DIR to the staged transcript directory")
	}
	fixtures := []struct{ name, sha string }{
		{"AsymptoticExpansions-overflow-1.jsonl.gz", "30f0fb35d22f5d776020e54125ed3c9df2bb1a6c227bb1d150eab58034294c71"},
		{"SpecialFunctionsTheta-overflow-1.jsonl.gz", "ed9f99dd63316f60a382da0ae895b4a7d874d3676cf119dd9827edc87b6244a0"},
	}
	modes := []struct {
		name   string
		config contextOptions
	}{
		{"off", contextOptions{}},
		{"latest", contextOptions{ReplayReasoning: "latest"}},
		{"compact", contextOptions{CompactToolOutput: true}},
		{"front-load", contextOptions{FrontLoadContext: true}},
		{"all-on", contextOptions{ReplayReasoning: "latest", CompactToolOutput: true, FrontLoadContext: true}},
	}
	fmt.Printf("Serialized request Unicode characters. %d tokens at %.1f chars/token = %.0f chars.\n",
		replayContextTokens, replayCharsPerToken, replayContextTokens*replayCharsPerToken)
	fmt.Println("Recorded history is fixed across variants. No shell commands, model calls or network requests are executed.")
	fmt.Println("The recorded system prompt and task fields are preserved. The request envelope uses the current tool schema, model=flash-next, effort=xhigh and max_tokens=65536 for every variant.")
	for _, fixture := range fixtures {
		t.Run(fixture.name, func(t *testing.T) {
			name := filepath.Join(dir, fixture.name)
			sha, err := fileHash(name)
			if err != nil || sha != fixture.sha {
				t.Fatalf("transcript %s SHA-256 = %s (%v), want %s", name, sha, err, fixture.sha)
			}
			file, err := os.Open(name)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			gz, err := gzip.NewReader(file)
			if err != nil {
				t.Fatal(err)
			}
			defer gz.Close()

			dec := json.NewDecoder(gz)
			var history []Message
			calls := map[string]ToolCall{}
			var excerpt string
			sizes := make([]struct{ total, peak, firstCross, last int }, len(modes))
			var measuredTurns int
			var terminal string
			fmt.Printf("%s SHA-256 %s\nturn", fixture.name, sha)
			for _, mode := range modes {
				fmt.Printf("\t%s", mode.name)
			}
			fmt.Println()
			for {
				var row replayRecord
				if err := dec.Decode(&row); err != nil {
					if err != io.EOF {
						t.Fatal(err)
					}
					break
				}
				m := row.Message
				switch row.Type {
				case "message":
					if m.Role == "user" && row.Turn == 0 {
						excerpt = replayProofExcerpt(t, m.Content)
					}
					if m.Role == "tool" {
						call, ok := calls[m.ToolCallID]
						if !ok {
							t.Fatalf("unmatched tool result %q", m.ToolCallID)
						}
						m.contextResult = replayToolResult(t, call, m.Content)
						delete(calls, m.ToolCallID)
					}
					history = append(history, m)
				case "completion":
					if len(calls) != 0 || excerpt == "" || row.Turn != measuredTurns+1 {
						t.Fatalf("incomplete history before turn %d", row.Turn)
					}
					measuredTurns++
					fmt.Printf("%d", row.Turn)
					for i, mode := range modes {
						messages := history
						if mode.config.FrontLoadContext {
							messages = slices.Clone(history)
							messages[1].Content = excerpt
						}
						o := runOptions{provider: "deepseek", baseURL: "http://local", model: "flash-next", effort: "xhigh", contextEconomy: mode.config}
						body := o.proofRequest(messages, toolSpecs, 65536)
						if err := validFakeMessages(body["messages"].([]Message)); err != nil {
							t.Fatalf("turn %d mode %s: %v", row.Turn, mode.name, err)
						}
						raw, err := json.Marshal(body)
						if err != nil {
							t.Fatal(err)
						}
						size := utf8.RuneCount(raw)
						stats := &sizes[i]
						stats.last = size
						stats.total += size
						stats.peak = max(stats.peak, size)
						if stats.firstCross == 0 && float64(size)/replayCharsPerToken > replayContextTokens {
							stats.firstCross = row.Turn
						}
						fmt.Printf("\t%d", size)
					}
					fmt.Println()
					if row.Error != "" {
						terminal = row.Error
						continue
					}
					for _, call := range m.ToolCalls {
						calls[call.ID] = call
					}
					history = append(history, m)
				default:
					t.Fatalf("unexpected transcript record %q", row.Type)
				}
			}
			if measuredTurns == 0 || terminal == "" || sizes[len(modes)-1].total >= sizes[0].total {
				t.Fatal("missing recorded overflow or savings")
			}
			fmt.Printf("Original turn %d error: %s\n", measuredTurns, terminal)
			for i, mode := range modes {
				cross := "none through recorded turns"
				stats, baseline := sizes[i], sizes[0]
				if stats.firstCross != 0 {
					cross = fmt.Sprint(stats.firstCross)
				}
				fmt.Printf("%s: first >128K %s, peak %d, final %d (reduction %d), total %d (reduction %d, %.2f%%).\n",
					mode.name, cross, stats.peak, stats.last, baseline.last-stats.last, stats.total, baseline.total-stats.total,
					100*float64(baseline.total-stats.total)/float64(baseline.total))
			}
		})
	}
}

func replayProofExcerpt(t *testing.T, content string) string {
	t.Helper()
	raw, ok := strings.CutPrefix(content, proofTaskPrefix)
	var task proofTaskInput
	if !ok || json.Unmarshal([]byte(raw), &task) != nil {
		t.Fatal("expected recorded proof task JSON")
	}
	excerpt := frontLoadedProof(task.File, task.Decl)
	if excerpt == task.File {
		t.Fatal("expected the recorded target to fit in an excerpt")
	}
	oldJSON, err := json.Marshal(task.File)
	if err != nil {
		t.Fatal(err)
	}
	newJSON, err := json.Marshal(excerpt)
	if err != nil {
		t.Fatal(err)
	}
	oldField := append([]byte(`"file":`), oldJSON...)
	if bytes.Count([]byte(raw), oldField) != 1 {
		t.Fatal("expected an unambiguous recorded file field")
	}
	return proofExcerptPrefix + string(bytes.Replace([]byte(raw), oldField, append([]byte(`"file":`), newJSON...), 1))
}

func replayToolResult(t *testing.T, call ToolCall, result string) contextToolResult {
	t.Helper()
	var args struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal([]byte(call.Function.Arguments), &args); err != nil {
		t.Fatal(err)
	}
	switch call.Function.Name {
	case "bash":
		// These transcripts' attributable reads use absolute paths or explicit
		// cd. They predate recorded tool status, and failures append exit status
		// to their output. Neither transcript contains a Lean check or edit.
		succeeded := !strings.Contains(result, "\nexit status ")
		return shellContextResult("/work", args.Command, succeeded, false)
	default:
		t.Fatalf("unexpected tool in fixture: %s", call.Function.Name)
		return contextToolResult{}
	}
}
