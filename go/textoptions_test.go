package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"mvdan.cc/sh/v3/syntax"
)

var recordGNUText = flag.Bool("record-gnu-text", false, "regenerate the text command golden output with GNU bash/coreutils")

const gnuTextGolden = "testdata/gnu-text-commands.json"

var gnuTextFiles = map[string]string{
	"-report":          "a dash file\n",
	".hidden":          "hidden\n",
	"a":                "alpha\n",
	"b":                "beta\nbeta\n",
	"f":                "alpha\n\nsecond\nthird without newline",
	"nums":             "3\n1\n4\n1\n5\n9\n2\n6\n",
	"precise":          "100000000000000000000.0000000000001\n-.04\n.09000000000000000001\n100000000000000000000.0000000000000\n-0.04\n.09\n",
	"table.csv":        "name,score\nada,90\nbob,72\ncy,85\n",
	"fields":           "beta zeta\nzulu alpha\nalpha zeta\ngamma beta\n",
	"columns":          "one\ttwo\tthree\nsolo\n\tx\tlast\n",
	"cases":            "zebra\nAardvark\nbear\nBear\naardvark\n",
	"repeat":           "alpha\nalpha\nbeta\nGamma\ngamma\ngamma",
	"control":          "col\tend\r\n\n\n\x01\x7f\x80\xff\nlast",
	"utf8":             "école\nabc\n",
	"sections":         "top\n\\:\\:\\:\nheader\n\\:\\:\nbody\n\nline\n\\:\nfooter",
	"empty":            "",
	"dir1/z":           "first directory",
	"dir2/a":           "second directory",
	"dir/visible":      "visible",
	"dir/.secret/deep": "hidden directory",
	"dir/sub/child":    "nested",
	"src/main.go":      "package main\n",
}

var gnuTextCases = []string{
	"sort -rn nums",
	"sort -t, -k2 -n table.csv",
	"sort -k2,2 -u fields",
	"sort -f cases",
	"tail -n +2 f",
	"tail -c 5 f",
	"head -n -1 f",
	"head -c 10 f",
	"cut -d, -f2 table.csv",
	"cut -f1,3 columns",
	"cut -c1-3 f",
	"nl f",
	"wc -l a b",
	"wc -l < f",
	"wc -c f",
	"basename src/main.go .go",
	"tr '[:lower:]' '[:upper:]' < f",
	"tr -d '\\n' < f",
	"uniq -c repeat",
	"uniq -d repeat",
	"ls -a",
	"ls -1",
	"ls dir1 dir2",
	"ls -R dir",
	"ls missing",
	"cat missing",
	"cat -n f",
	"cat -A control",
	"sort -n precise",
	"sort -nk2,2 fields",
	"sort --field-separator=, --key=2,2nr table.csv",
	"sort empty",
	"tail --bytes=+3 f",
	"head -2 a b",
	"head -n2 missing a b",
	"head -qv -n1 a",
	"tail -qn1 a b",
	"cut -c1-2 utf8",
	"cut -s -f2 columns",
	"nl sections",
	"nl a missing b",
	"wc -lwc a control",
	"cat a | wc",
	"wc -mc utf8",
	"basename -as.go src/main.go another.go .go",
	"basename -z -- / ''",
	"tr 'a-z' 'A-Z' < f",
	"tr '[:lower:]' '[:lower:]' < f",
	"tr --delete '[:space:]' < f",
	"uniq -ic repeat",
	"ls -1aA dir",
	"ls -AR dir",
	"ls -1 dir2 a dir1 missing",
	"ls -d dir2 a dir1",
	"ls -- -report",
	"cat -ns a control f",
	"cat -bET f control",
	"cat -- -report",
	"cat f - b < a",
}

type gnuTextResult struct {
	Command   string `json:"command"`
	Stdout    string `json:"stdout,omitempty"`
	StdoutHex string `json:"stdout_hex,omitempty"`
	Stderr    string `json:"stderr"`
	Status    int    `json:"status"`
}

func recordGNUTextResults(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	for name, contents := range gnuTextFiles {
		file := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(contents), 0644); err != nil {
			t.Fatal(err)
		}
	}
	var results []gnuTextResult
	for _, line := range gnuTextCases {
		result := gnuTextResult{Command: line}
		var stdout, stderr strings.Builder
		cmd := exec.Command("bash", "--noprofile", "--norc", "-c", line)
		cmd.Dir = dir
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C.UTF-8"}
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			if exit, ok := err.(*exec.ExitError); ok {
				result.Status = exit.ExitCode()
			} else {
				t.Fatal(err)
			}
		}
		result.Stdout, result.Stderr = stdout.String(), stderr.String()
		if !utf8.ValidString(result.Stdout) {
			result.StdoutHex = hex.EncodeToString([]byte(result.Stdout))
			result.Stdout = ""
		}
		results = append(results, result)
	}
	file, err := os.Create(gnuTextGolden)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	enc := json.NewEncoder(file)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(results); err != nil {
		t.Fatal(err)
	}
	t.Logf("recorded stdout, stderr and status from GNU bash and coreutils for %d cases", len(results))
}

func TestGNUTextCommands(t *testing.T) {
	if *recordGNUText {
		recordGNUTextResults(t)
		return
	}
	data, err := os.ReadFile(gnuTextGolden)
	if err != nil {
		t.Fatal(err)
	}
	var expected []gnuTextResult
	if err := json.Unmarshal(data, &expected); err != nil {
		t.Fatal(err)
	}
	if len(expected) != len(gnuTextCases) {
		t.Fatalf("got %d GNU results for %d commands", len(expected), len(gnuTextCases))
	}
	for i, line := range gnuTextCases {
		want := expected[i]
		t.Run(line, func(t *testing.T) {
			if want.Command != line {
				t.Fatalf("fixture command is %q, want %q", want.Command, line)
			}
			if want.StdoutHex != "" {
				raw, err := hex.DecodeString(want.StdoutHex)
				if err != nil {
					t.Fatal(err)
				}
				want.Stdout = string(raw)
			}
			shell := shellFixture(gnuTextFiles, "fixture")
			stdout, stderr, err := shell.Run(t.Context(), line)
			if status := shellExitStatus(err); stdout != want.Stdout || stderr != want.Stderr || status != want.Status {
				t.Errorf("got status %d, stdout %q, stderr %q; want %d, %q, %q", status, stdout, stderr, want.Status, want.Stdout, want.Stderr)
			}
		})
	}
}
func TestTextCommandOptionTables(t *testing.T) {
	assertRefusal := func(t *testing.T, command, diagnostic string) {
		t.Helper()
		sh := shellFixture(gnuTextFiles, "fixture")
		stdout, stderr, err := sh.Run(t.Context(), command)
		var refusal *shellRefusal
		if !errors.As(err, &refusal) || shellExitStatus(err) == 0 || stdout != "" || stderr != diagnostic+"\n" {
			t.Errorf("%s: got stdout %q stderr %q exit %d (%T), want typed refusal %q", command, stdout, stderr, shellExitStatus(err), err, diagnostic)
		}
	}
	for _, tc := range []struct {
		command string
		spec    commandOptions
		short   string
		long    string
	}{
		{"sort", lineOptions["sort"], "bfknrstu", "ignore-leading-blanks ignore-case key numeric-sort reverse stable field-separator unique"},
		{"head", lineOptions["head"], "cnqv", "bytes lines quiet silent verbose"},
		{"tail", lineOptions["tail"], "cnqv", "bytes lines quiet silent verbose"},
		{"cut", textOptions["cut"], "bcdfs", "bytes characters delimiter fields only-delimited"},
		{"nl", textOptions["nl"], "b", "body-numbering"},
		{"wc", lineOptions["wc"], "clmw", "bytes lines chars words"},
		{"basename", basicOptions["basename"], "asz", "multiple suffix zero"},
		{"tr", textOptions["tr"], "d", "delete"},
		{"uniq", textOptions["uniq"], "cdiu", "count repeated ignore-case unique"},
		{"ls", fileOptions["ls"], "1aAdlRr", "all almost-all directory recursive reverse"},
		{"cat", fileOptions["cat"], "AbeEnstTv", "show-all number-nonblank show-ends number squeeze-blank show-tabs show-nonprinting"},
	} {
		t.Run(tc.command, func(t *testing.T) {
			long := strings.Fields(tc.long)
			if len(tc.spec.long) != len(long) {
				t.Errorf("unexpected long options: %v", tc.spec.long)
			}
			for _, name := range long {
				if _, ok := tc.spec.long["--"+name]; !ok {
					t.Errorf("missing long option --%s", name)
				}
			}
			short := tc.spec.flags + tc.spec.values + tc.spec.attachedValues
			for ch := byte('!'); ch <= '~'; ch++ {
				if ch == '-' {
					continue
				}
				flag := "-" + string(ch)
				if allowed := strings.IndexByte(tc.short, ch) >= 0; allowed != (strings.IndexByte(short, ch) >= 0) {
					t.Errorf("option table has wrong support for %s", flag)
				} else if !allowed {
					quoted, err := syntax.Quote(flag, syntax.LangBash)
					if err != nil {
						t.Fatal(err)
					}
					assertRefusal(t, tc.command+" f "+quoted, tc.command+": unsupported option "+flag)
				}
			}
			assertRefusal(t, tc.command+" f --unsupported-option", tc.command+": unsupported option --unsupported-option")
		})
	}
	assertRefusal(t, "sort -rnM nums", "sort: unsupported option -rnM")
	assertRefusal(t, "cat f -é", "cat: unsupported option -é")
}
