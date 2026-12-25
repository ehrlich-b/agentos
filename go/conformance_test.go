package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"mvdan.cc/sh/v3/interp"
)

const conformanceData = "testdata/conformance"

type conformanceCase struct {
	ID      string
	Command string
}

type conformanceResult struct {
	Status int
	Output string
}

func classifyConformance(gnu conformanceResult, stdout, stderr string, err error) (kind, form string) {
	// The retained GNU recording has one output field. Keep stderr separate
	// for the refusal check, even though the comparison joins the streams.
	output := stdout + stderr
	if gnu.Status == shellExitStatus(err) {
		if gnu.Output == output {
			return "match", ""
		}
		if slices.Equal(strings.Fields(gnu.Output), strings.Fields(output)) {
			return "whitespace", ""
		}
	}
	// Shell.Run emits the terminal refusal on stderr after the script stops.
	var refusal *shellRefusal
	if errors.As(err, &refusal) && refusal.message != "" && strings.HasSuffix(stderr, refusal.message+"\n") {
		return "refused", refusal.message
	}
	return "wrong", ""
}

func TestConformanceRefusalDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, diagnostic string
		status           int
		commands         []string
	}{
		{"unsupported option", "sort: unsupported option --parallel=2", 1,
			[]string{`sort --parallel=2`, `printf x | sort --parallel=2 | cat > nested`}},
		{"unknown command", `bash: unsupported "missing-tool": command not found`, 127,
			[]string{`missing-tool`, `missing-tool || true; exit 127`, `missing-tool | false`,
				`set -o pipefail; missing-tool | true`, `missing-tool && true`, `missing-tool 2>/dev/null`}},
		{"historical handled refusal", `bash: unsupported "rev": command not found`, 127,
			[]string{`rev </dev/null || true; ! git status >/dev/null 2>&1`}},
		{"direct shell option", "bash: unsupported option -ec", 2, []string{`bash -ec true`}},
		{"direct shell source", "policy [script-source]: sh: unsupported invocation (expected -c COMMAND)", 2,
			[]string{`sh`}},
		{"direct shell construct", "policy [shell-construct]: unsupported construct: loops and functions unavailable", 1,
			[]string{`while false; do true; done`}},
		{"interpreter stub", "python3: unsupported command; use awk, sed, grep or the tools", 127,
			[]string{`python3 -c 'print(1)'`, `python3 -c 'print(1)' || false`}},
		{"printf format", `printf: unsupported format "%05.1f\\n": "invalid format char: ."`, 1,
			[]string{`printf '%05.1f\n' 3.14159`, `printf '%05.1f\n' 3.14159 || false`}},
		{"nested xargs", `xargs: unsupported option --show-limits`, 1,
			[]string{`printf 'record\n' | xargs -I '{}' xargs --show-limits`,
				`printf 'record\n' | xargs -I '{}' sh -c 'xargs --show-limits || true; false'`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			diagnostic := tc.diagnostic + "\n"
			// GNU can report the same status with a different diagnostic.
			gnu := conformanceResult{Status: tc.status, Output: "GNU output\n"}
			for _, command := range tc.commands {
				t.Run(command, func(t *testing.T) {
					sh := shellFixture(map[string]string{"base": "keep\n"}, "fx")
					if _, stderr, err := sh.Run(t.Context(), `mkdir sub; printf original > overlay`); err != nil {
						t.Fatalf("setup: %v, stderr %q", err, stderr)
					}
					before, clock := sh.fs.Delta(), sh.fs.clock
					stdout, stderr, err := sh.Run(t.Context(), `printf changed > overlay; rm base; touch prior; cd sub; `+command)
					kind, form := classifyConformance(gnu, stdout, stderr, err)
					if kind != "refused" || form != tc.diagnostic || stdout != "" || stderr != diagnostic || shellExitStatus(err) != tc.status {
						t.Fatalf("expected visible typed refusal %q with exit %d, got %s %q: stdout %q stderr %q exit %d",
							tc.diagnostic, tc.status, kind, form, stdout, stderr, shellExitStatus(err))
					}
					if !reflect.DeepEqual(sh.fs.Delta(), before) || sh.fs.clock != clock || sh.cwd != "/work/fx" {
						t.Fatalf("refusal changed virtual state: cwd=%s delta=%v", sh.cwd, sh.fs.Changed())
					}
				})
			}
			t.Run("ordinary failure with the same diagnostic", func(t *testing.T) {
				sh := shellFixture(map[string]string{"diagnostic": diagnostic}, "fx")
				command := fmt.Sprintf(`printf kept > prior; cat diagnostic >&2; exit %d`, tc.status)
				stdout, stderr, err := sh.Run(t.Context(), command)
				kind, form := classifyConformance(gnu, stdout, stderr, err)
				if kind != "wrong" || form != "" || stdout != "" || stderr != diagnostic || shellExitStatus(err) != tc.status {
					t.Fatalf("expected ordinary failure, got %s %q: stdout %q stderr %q exit %d", kind, form, stdout, stderr, shellExitStatus(err))
				}
				var refusal *shellRefusal
				if errors.As(err, &refusal) {
					t.Fatalf("ordinary failure returned a typed refusal: %v", err)
				}
				if got, ok := sh.fs.Read("/work/fx/prior"); !ok || got != "kept" {
					t.Fatalf("ordinary failure lost its preceding write: %q, exists=%t", got, ok)
				}
			})
		})
	}

	for _, tc := range []struct {
		name, command, stdout, stderr string
		status                        int
	}{
		{"plain failure", `false`, "", "", 1},
		{"refusal-looking filename", `cat 'unsupported option --parallel=2'`, "", "cat: unsupported option --parallel=2: No such file or directory\n", 1},
		{"forged stdout", `printf 'sort: unsupported option --parallel=2\n'; false`, "sort: unsupported option --parallel=2\n", "", 1},
		{"forged stderr from nested shell", `sh -c "printf 'sort: unsupported option --parallel=2\n' >&2; false"`,
			"", "sort: unsupported option --parallel=2\n", 1},
		{"handled ordinary failure", `false || printf recovered`, "recovered", "", 0},
		{"nested xargs ordinary failure", `printf 'record\n' | xargs -I '{}' sh -c 'xargs -n1 || true; false'`, "\n", "", 123},
		{"xargs missing target", `printf 'record\n' | xargs -I '{}' missing-tool`, "", "xargs: missing-tool: No such file or directory\n", 127},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sh := shellFixture(nil, "fx")
			stdout, stderr, err := sh.Run(t.Context(), tc.command)
			// Hold output constant and change only the exit code.
			gnu := conformanceResult{Status: tc.status + 1, Output: tc.stdout + tc.stderr}
			kind, form := classifyConformance(gnu, stdout, stderr, err)
			var refusal *shellRefusal
			if kind != "wrong" || form != "" || errors.As(err, &refusal) || stdout != tc.stdout || stderr != tc.stderr || shellExitStatus(err) != tc.status {
				t.Fatalf("expected ordinary result, got %s %q: stdout %q stderr %q exit %d (%v)", kind, form, stdout, stderr, shellExitStatus(err), err)
			}
		})
	}

	refusal := fmt.Errorf("wrapped: %w", &shellRefusal{message: "unsupported", status: 1})
	for _, tc := range []struct {
		name, kind, stdout, stderr string
		gnu                        conformanceResult
		err                        error
	}{
		{"typed diagnostic on stderr", "refused", "", "unsupported\n", conformanceResult{}, refusal},
		{"typed diagnostic missing", "wrong", "", "", conformanceResult{}, refusal},
		{"typed diagnostic only in stdout", "wrong", "unsupported\n", "", conformanceResult{}, refusal},
		{"typed diagnostic differs", "wrong", "", "unsupported command\n", conformanceResult{}, refusal},
		{"exact failed result", "match", "", "unsupported\n", conformanceResult{1, "unsupported\n"}, refusal},
		{"whitespace-only failed result", "whitespace", "", "with spaces\n", conformanceResult{2, "with  spaces\n"}, interp.ExitStatus(2)},
		{"whitespace and different exit", "wrong", "", "with spaces\n", conformanceResult{3, "with  spaces\n"}, interp.ExitStatus(2)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if kind, _ := classifyConformance(tc.gnu, tc.stdout, tc.stderr, tc.err); kind != tc.kind {
				t.Fatalf("got %s, want %s", kind, tc.kind)
			}
		})
	}
}

func TestGrepInvalidPatternGNU(t *testing.T) {
	readme, err := os.ReadFile(filepath.Join(conformanceData, "fixture", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	sh := shellFixture(map[string]string{"README.md": string(readme)}, "fx")
	stdout, stderr, err := sh.Run(t.Context(), `grep '[' README.md`)
	if stdout != "" {
		t.Errorf("stdout: got %q, want empty", stdout)
	}
	// The GNU recording combines both streams. This diagnostic belongs on stderr.
	if want := "grep: Invalid regular expression\n"; stderr != want {
		t.Errorf("stderr: got %q, want %q", stderr, want)
	}
	if got := shellExitStatus(err); got != 2 {
		t.Errorf("status: got %d, want 2", got)
	}
}

func TestAwkBeginPrintOnce(t *testing.T) {
	for _, tc := range []struct {
		name, command, want string
	}{
		{"empty input", `awk 'BEGIN { print 2+3 }'`, "5\n"},
		{"multiple records", `printf 'first\nsecond\n' | awk 'BEGIN { print 4*7, NR }'`, "28 0\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sh := shellFixture(nil, "fx")
			stdout, stderr, err := sh.Run(t.Context(), tc.command)
			if stdout != tc.want || stderr != "" || shellExitStatus(err) != 0 {
				t.Fatalf("got stdout %q, stderr %q, exit %d; want stdout %q, empty stderr, exit 0",
					stdout, stderr, shellExitStatus(err), tc.want)
			}
		})
	}

	t.Run("unsupported block", func(t *testing.T) {
		sh := shellFixture(nil, "fx")
		stdout, stderr, err := sh.Run(t.Context(), `awk 'BEGIN { print 2+3; print 4 }'`)
		var refusal *shellRefusal
		if !errors.As(err, &refusal) || shellExitStatus(err) != 1 ||
			stdout != "" || !strings.HasPrefix(stderr, "awk: unsupported or invalid program:") {
			t.Fatalf("want typed awk refusal, got stdout %q, stderr %q, error %v", stdout, stderr, err)
		}
	})
}

func TestConformance(t *testing.T) {
	read := func(name string) []byte {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(conformanceData, name))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	var cases []conformanceCase
	if err := strictJSON(read("cases.json"), &cases); err != nil {
		t.Fatal(err)
	}
	var gnu map[string]conformanceResult
	if err := strictJSON(read("gnu.json"), &gnu); err != nil {
		t.Fatal(err)
	}
	if len(cases) != 160 || len(gnu) != len(cases) {
		t.Fatalf("want 160 cases and one GNU recording per case, got %d cases and %d recordings", len(cases), len(gnu))
	}
	knownWrong := map[string]bool{}
	for line := range strings.Lines(string(read("known-wrong.txt"))) {
		id := strings.TrimSpace(line)
		if id == "" || strings.HasPrefix(id, "#") {
			continue
		}
		if _, ok := gnu[id]; !ok || knownWrong[id] {
			t.Fatalf("unknown or duplicate known-wrong ID %q", id)
		}
		knownWrong[id] = true
	}

	var probe shellProbe
	readShellFixture(t, "probe.json", &probe)
	if len(probe.Cases) != 94 {
		t.Fatalf("want 94 original probe commands, got %d", len(probe.Cases))
	}
	commands := map[string]bool{}
	for _, tc := range cases {
		commands[tc.Command] = true
	}
	for _, entry := range probe.Cases {
		if !commands[entry.Command] {
			t.Errorf("original probe command missing from corpus: %q", entry.Command)
		}
	}

	image := filepath.Join(t.TempDir(), "fixture.tar.gz")
	if err := buildImage(image, []string{"fx=" + filepath.Join(conformanceData, "fixture")}); err != nil {
		t.Fatal(err)
	}
	world, err := LoadWorld(image)
	if err != nil {
		t.Fatal(err)
	}
	// The recorder fixes fixture mtimes, while Git restores only file contents.
	for name := range world.modTimes {
		world.modTimes[name] = epoch
	}
	world.latestModTime = epoch
	world.cwd = "/work/fx"
	seen := map[string]bool{}
	counts := map[string]int{}
	for _, tc := range cases {
		want, ok := gnu[tc.ID]
		if !ok || seen[tc.ID] || tc.ID == "" || tc.Command == "" {
			t.Fatalf("invalid case, duplicate ID, or missing GNU recording: %+v", tc)
		}
		seen[tc.ID] = true
		sh := NewShell(NewFS(world))
		stdout, stderr, err := sh.Run(t.Context(), tc.Command)
		kind, form := classifyConformance(want, stdout, stderr, err)
		counts[kind]++
		switch kind {
		case "wrong":
			t.Logf("WRONG %s %q (GNU %d, simulated %d)\nGNU: %q\nstdout: %q\nstderr: %q",
				tc.ID, tc.Command, want.Status, shellExitStatus(err), want.Output, stdout, stderr)
			if !knownWrong[tc.ID] {
				t.Errorf("%s: unlisted wrong result", tc.ID)
			}
		case "refused":
			t.Logf("REFUSED %s %q (GNU %d, simulated %d) %q", tc.ID, tc.Command, want.Status, shellExitStatus(err), form)
		}
		if kind != "wrong" && knownWrong[tc.ID] {
			t.Errorf("%s: now %s, remove from known-wrong.txt", tc.ID, kind)
		}
	}
	fmt.Printf("CONFORMANCE match %d whitespace %d refused %d wrong %d of %d\n",
		counts["match"], counts["whitespace"], counts["refused"], counts["wrong"], len(cases))
}
