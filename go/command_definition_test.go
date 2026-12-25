package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

func TestSearchDefinitionRegressions(t *testing.T) {
	t.Run("indexed", func(t *testing.T) {
		image := filepath.Join(t.TempDir(), "world.tgz")
		if err := buildImage(image, []string{"tauceti=testdata/command-world"}); err != nil {
			t.Fatal(err)
		}
		world, err := (worldSpec{Image: image, CWD: "/work/tauceti"}).load()
		if err != nil {
			t.Fatal(err)
		}
		if len(world.search.candidates("Alpha")) != 2 {
			t.Fatal("expected two indexed candidates")
		}
		s := NewShell(NewFS(world))
		for _, tc := range []struct{ command, want string }{
			{`rg -F --exclude='sub/*.txt' --glob='*.txt' Alpha "$PWD"`, "/work/tauceti/note.txt:1:Alpha\n"},
			{`rg -F --glob='sub/*.txt' Alpha "$PWD/sub/note.txt"`, "/work/tauceti/sub/note.txt:1:Alpha\n"},
			{`rg -F --glob='sub/*.txt' Alpha "$PWD"`, "/work/tauceti/sub/note.txt:1:Alpha\n"},
		} {
			out, stderr, err := s.Run(t.Context(), tc.command)
			if out != tc.want || stderr != "" || err != nil {
				t.Errorf("%s: got %q, %q, %v; want %q", tc.command, out, stderr, err, tc.want)
			}
		}
	})

	s := testShell()
	if err := s.fs.Write(resolve(s.cwd, "sub/note.txt"), "needle\n"); err != nil {
		t.Fatal(err)
	}
	if err := s.fs.Write(resolve(s.cwd, "note.txt"), "needle\n"); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{
		"rg --files --exclude='sub/*.txt'",
		"rg --files --exclude 'sub/*.txt' . sub/note.txt",
	} {
		out, stderr, err := s.Run(context.Background(), cmd)
		if err != nil || stderr != "" || !strings.Contains(out, "a.lean\n") || !strings.Contains(out, "\nnote.txt\n") || strings.Contains(out, "sub/note.txt") {
			t.Errorf("%s: got %q, %v", cmd, out, err)
		}
	}
	out, stderr, err := s.Run(context.Background(), "rg --exclude='sub/*.txt' needle .")
	if err != nil || stderr != "" || out != "note.txt:1:needle\n" {
		t.Errorf("text search exclusion: got %q, %v", out, err)
	}
	out, stderr, err = s.Run(context.Background(), "rg --files --include='sub/*.txt' --exclude='./*.txt'")
	if err != nil || stderr != "" || out != "sub/note.txt\n" {
		t.Errorf("current directory exclusion: got %q, %v", out, err)
	}
	for _, tc := range []struct{ command, want string }{
		{"rg --files --exclude='sub/*.txt' \"$PWD\"", s.cwd + "/a.lean\n" + s.cwd + "/note.txt\n" + s.cwd + "/sub/b.lean\n"},
		{"rg --files --include='sub/*.txt' \"$PWD/sub/note.txt\"", s.cwd + "/sub/note.txt\n"},
		{"rg --files --include=\"$PWD/sub/*.txt\" sub", "sub/note.txt\n"},
		{"(cd sub; rg --files --include='../*.txt' ..)", "../note.txt\n"},
	} {
		out, stderr, err := s.Run(context.Background(), tc.command)
		if err != nil || stderr != "" || out != tc.want {
			t.Errorf("%s: got %q, %v; want %q", tc.command, out, err, tc.want)
		}
	}
	for _, tc := range []struct{ name, diagnostic string }{
		{"grep", "grep: Invalid regular expression\n"},
		{"egrep", "egrep: Invalid regular expression\n"},
		{"rg", "rg.v1.json: invalid pattern"},
	} {
		out, stderr, err := s.Run(t.Context(), tc.name+" --regexp='[' sub/note.txt")
		if shellExitStatus(err) != 2 || out != "" || !strings.HasPrefix(stderr, tc.diagnostic) {
			t.Errorf("%s invalid regexp: stdout %q, stderr %q, error %v", tc.name, out, stderr, err)
		}
	}
}

func TestSearchDefinitions(t *testing.T) {
	s := testShell()
	if err := s.fs.Write(resolve(s.cwd, "sub/.hidden"), "hidden\n"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		command, output string
		status          int
	}{
		{"grep --line-number --ignore-case --regexp=alpha a.lean", "1:Alpha\n3:ALPHA\n", 0},
		{"grep -inm1 -ealpha a.lean", "1:Alpha\n", 0},
		{"grep -r --glob='sub/*.lean' --regexp=beta .", "./sub/b.lean:beta\n", 0},
		{"rg --files --glob '*.lean' sub", "sub/b.lean\n", 0},
		{"rg --files --hidden sub", "sub/.hidden\nsub/b.lean\n", 0},
		{"rg --files sub", "sub/b.lean\n", 0},
		{"rg --no-heading --ignore-case --max-count=1 alpha a.lean", "a.lean:1:Alpha\n", 0},
		{"rg --max-count=0 beta a.lean", "", 1},
		{"rg --max-count=-1 beta a.lean", "rg.v1.json: invalid value", 2},
		{"rg --glob='[' beta a.lean", "rg.v1.json: invalid value", 2},
		{"rg --pre=cat beta .", "rg.v1.json: unsupported option", 2},
		{"rg --ignore-case=no beta a.lean", "rg.v1.json: unsupported option", 2},
		{"grep --files a.lean", "grep.v1.json: unsupported option", 2},
		{"egrep --unknown a.lean", "grep.v1.json: unsupported option", 2},
		{"grep -e", "grep.v1.json: -e requires an argument", 2},
		{"grep -n", "grep.v1.json: missing pattern", 2},
		{"grep --regexp=beta ''", "grep.v1.json: invalid world path", 2},
		{"echo -x | grep -- -x -", "-x\n", 0},
		{"echo '[' | fgrep --regexp='[' -", "[\n", 0},
	} {
		t.Run(tc.command, func(t *testing.T) {
			out, stderr, err := s.Run(context.Background(), tc.command)
			if shellExitStatus(err) != tc.status || tc.status == 2 && (out != "" || !strings.HasPrefix(stderr, tc.output)) ||
				tc.status != 2 && (out != tc.output || stderr != "") {
				t.Fatalf("got stdout %q, stderr %q, error %v; want %q, status %d", out, stderr, err, tc.output, tc.status)
			}
		})
	}
	t.Run("empty ceiling and atomic refusal", func(t *testing.T) {
		s := testShell()
		limits, err := compileCommandOptionLimits(map[string][]string{"grep": {}})
		if err != nil {
			t.Fatal(err)
		}
		s.commandOptions = limits
		out, stderr, err := s.Run(t.Context(), "fgrep Alpha a.lean")
		if out != "Alpha\n" || stderr != "" || err != nil {
			t.Fatalf("operand-only call: %q, %q, %v", out, stderr, err)
		}
		out, stderr, err = s.Run(t.Context(), "touch attempt; cd sub; ! /bin/egrep -i beta b.lean > result; echo ran")
		var refusal *shellRefusal
		if out != "" || stderr != "grep.v1.json: option \"-i\" is disabled by this run spec\n" ||
			!errors.As(err, &refusal) || shellExitStatus(err) != 2 || len(s.fs.Changed()) != 0 || s.cwd != "/work/tauceti" {
			t.Fatalf("refusal: %q, %q, %v, delta %v, cwd %s", out, stderr, err, s.fs.Changed(), s.cwd)
		}
	})
}

func TestCommandDefinitionLoader(t *testing.T) {
	const fixture = `{
		"version": 1,
		"command": "sample",
		"adapter": "native_search",
		"options": {"mode": {"flags": ["-M", "--mode"], "type": "string", "allowed_values": ["plain"]}},
		"positionals": [{"name": "path", "type": "world_path", "required": true}]
	}`
	load := func(raw string) (map[string]*commandDefinition, error) {
		return loadCommandDefinitions(fstest.MapFS{"commands/sample.v1.json": {Data: []byte(raw)}})
	}
	definitions, err := load(fixture)
	if err != nil {
		t.Fatal(err)
	}
	d := definitions["sample"]
	opts, operands, err := d.parse([]string{"-Mplain", "/world/path"}, nil)
	if err != nil || len(opts) != 1 || opts[0].value != "plain" || !slices.Equal(operands["path"], []string{"/world/path"}) {
		t.Fatalf("parsed %+v, operands %v, error %v", opts, operands, err)
	}
	if _, _, err := d.parse([]string{"--mode=other", "/world/path"}, nil); err == nil || !strings.Contains(err.Error(), "allowed values") {
		t.Fatalf("invalid mode: %v", err)
	}
	for _, tc := range []struct{ old, replacement string }{
		{`"version": 1`, `"version": 2`},
		{`"native_search"`, `"external"`},
		{`"--mode"`, `"-M"`},
		{`"world_path"`, `"host_path"`},
		{`"required": true`, `"requires": true`},
	} {
		if _, err := load(strings.Replace(fixture, tc.old, tc.replacement, 1)); err == nil || !strings.HasPrefix(err.Error(), "sample.v1.json: ") {
			t.Errorf("invalid definition %s: %v", tc.replacement, err)
		}
	}
}

func TestRunSpecCommandOptions(t *testing.T) {
	dir := t.TempDir()
	image := filepath.Join(dir, "commands.tgz")
	if err := buildImage(image, []string{"tauceti=testdata/command-world"}); err != nil {
		t.Fatal(err)
	}
	tasks := filepath.Join(dir, "tasks.jsonl")
	if err := os.WriteFile(tasks, []byte(`{"id":"read","kind":"read","prompt":"Inspect the search options.","schema":`+summarySchema+"}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	disabled := func(definition, flag string) string {
		return fmt.Sprintf("%s.v1.json: option %q is disabled by this run spec\n", definition, flag)
	}
	checks := []struct {
		command, narrowed, unrestricted string
	}{
		{`rg --files --glob='sub/*.txt' "$PWD"`, "/work/tauceti/sub/note.txt\n", "/work/tauceti/sub/note.txt\n"},
		{`rg -nm1 Alpha note.txt`, "note.txt:1:Alpha\n", "note.txt:1:Alpha\n"},
		{`rg -ni alpha note.txt`, disabled("rg", "-i"), "note.txt:1:Alpha\n"},
		{`/usr/bin/rg --ignore-case alpha note.txt`, disabled("rg", "--ignore-case"), "note.txt:1:Alpha\n"},
		{`sh -c 'rg -i alpha note.txt'`, disabled("rg", "-i"), "note.txt:1:Alpha\n"},
		{`/bin/egrep -n Alpha note.txt`, "1:Alpha\n", "1:Alpha\n"},
		{`fgrep --ignore-case alpha note.txt`, disabled("grep", "--ignore-case"), "Alpha\n"},
		{`find note.txt -exec /bin/grep --ignore-case alpha {} \;`, disabled("grep", "--ignore-case"), "Alpha\n"},
		{`! sh -c 'touch scratch; printf "%s\n" note.txt | xargs /bin/grep -i alpha >/dev/null; echo completed'`, disabled("grep", "-i"), "completed\n\nexit status 1"},
		{`if test -e scratch; then echo present; else echo rolled-back; fi`, "rolled-back\n", "present\n"},
	}
	var rules []fakeRule
	for i, check := range checks {
		args, err := json.Marshal(map[string]string{"command": check.command})
		if err != nil {
			t.Fatal(err)
		}
		rules = append(rules, fakeRule{Turn: i + 1, Tool: "bash", Arguments: args})
	}
	rules = append(rules, fakeRule{Tool: "submit", Arguments: json.RawMessage(`{"answer":{"summary":"ok"}}`)})
	for _, narrowed := range []bool{true, false} {
		name := "unrestricted"
		if narrowed {
			name = "narrowed"
		}
		t.Run(name, func(t *testing.T) {
			api := newFakeAPI(rules, fakeChaos{})
			results := make(chan []string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					body, err := io.ReadAll(r.Body)
					var request fakeRequest
					if err != nil || json.Unmarshal(body, &request) != nil {
						http.Error(w, "invalid request fixture", http.StatusBadRequest)
						return
					}
					var tools []string
					for _, message := range request.Messages {
						if message.Role == "tool" {
							tools = append(tools, message.Content)
						}
					}
					if len(tools) == len(checks) {
						select {
						case results <- tools:
						default:
						}
					}
					r.Body = io.NopCloser(bytes.NewReader(body))
				}
				serveBackendFake(api, w, r)
			}))
			defer server.Close()

			backend := testSpecBackend("fake", "flat", 1)
			backend.BaseURL = server.URL
			spec := RunSpec{
				Version: 1, Name: "command-ceilings",
				World:    worldSpec{Image: image, Access: "overlay", CWD: "/work/tauceti"},
				Tasks:    tasksSpec{File: tasks, Profile: "prompt", Attempts: 1, MaxTurns: len(checks) + 1},
				Backends: []backendSpec{backend}, Pool: poolSpec{Affinity: "attempt", Lanes: 1},
			}
			specFile := filepath.Join(t.TempDir(), "spec.json")
			raw, err := json.Marshal(spec)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(specFile, raw, 0600); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(t.TempDir(), "run")
			args := []string{"run", specFile, "--out", out, "--no-sandbox"}
			if narrowed {
				for _, override := range []string{`command_options.find=[]`, `command_options.rg=["--pre"]`, `command_options.rg=null`, `command_options.egrep=[]`} {
					output, err := commandDefinitionCLI(t, "run", specFile, "--print-spec", "--set", override)
					if err == nil || !strings.Contains(output, "command_options") {
						t.Errorf("invalid override %s: %v: %s", override, err, output)
					}
				}
				args = append(args, "--set", `command_options.rg=["--files","--line-number","--glob","--max-count"]`,
					"--set", `command_options.grep=["--line-number"]`)
			}
			output, err := commandDefinitionCLI(t, args...)
			if err != nil {
				t.Fatalf("agentos run: %v: %s", err, output)
			}
			if answers, err := readAnswers(out, false); err != nil || len(answers) != 1 {
				t.Fatalf("expected one accepted read answer: %v, %v", answers, err)
			}
			var tools []string
			select {
			case tools = <-results:
			default:
				t.Fatalf("run did not submit after %d searches: %s", len(checks), output)
			}
			for i, check := range checks {
				want := check.unrestricted
				if narrowed {
					want = check.narrowed
				}
				if tools[i] != want {
					t.Errorf("%s: got %q, want %q", check.command, tools[i], want)
				}
				t.Logf("%s => %q", check.command, tools[i])
			}
		})
	}
}

func commandDefinitionCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0],
		append([]string{"-test.run=^TestCommandsCLI$", "--"}, args...)...)
	cmd.Env = append(os.Environ(), "AGENTOS_TEST_COMMANDS_CLI=1")
	raw, err := cmd.CombinedOutput()
	return string(raw), err
}

func TestCommandsCLI(t *testing.T) {
	if os.Getenv("AGENTOS_TEST_COMMANDS_CLI") == "1" {
		os.Args = append([]string{"agentos"}, os.Args[3:]...)
		main()
		os.Exit(0)
	}
	output, err := commandDefinitionCLI(t, "commands")
	if err != nil {
		t.Fatalf("agentos commands: %v: %s", err, output)
	}
	rows := strings.Split(strings.TrimSuffix(output, "\n"), "\n")
	names := slices.Sorted(slices.Values(commandNames))
	if len(rows) != len(names) {
		t.Fatalf("got %d rows, want %d", len(rows), len(names))
	}
	versions := map[string]string{"rg": "rg.v1.json", "grep": "grep.v1.json", "egrep": "grep.v1.json", "fgrep": "grep.v1.json"}
	for i, row := range rows {
		name := names[i]
		version := versions[name]
		if version == "" {
			version = "-"
		}
		if want := name + "\t" + version; row != want {
			t.Errorf("row %q, want %q", row, want)
		}
	}
}
