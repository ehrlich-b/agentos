package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestShellWithoutHostWorkingDirectory(t *testing.T) {
	if os.Getenv("AGENTOS_TEST_MISSING_CWD") == "1" {
		parent, err := os.MkdirTemp("", "agentos-cwd-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(parent)
		dir := parent + "/child"
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(dir); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(parent, 0000); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(parent, 0700)
		os.Unsetenv("PWD")
		if _, err := os.Getwd(); err == nil {
			t.Skip("host permits Getwd with an unreadable parent directory")
		}
		got, err := testShell().Run(context.Background(), "ls /")
		if err != nil || !strings.Contains(got, "work") {
			t.Fatalf("virtual shell: %q %v", got, err)
		}
		return
	}
	cmd := exec.Command(os.Args[0], "-test.v", "-test.run=^TestShellWithoutHostWorkingDirectory$")
	cmd.Env = append(os.Environ(), "AGENTOS_TEST_MISSING_CWD=1")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child: %v: %s", err, output)
	}
	if strings.Contains(string(output), "--- SKIP:") {
		t.Skipf("child: %s", strings.TrimSpace(string(output)))
	}
}

func testShell() *Shell {
	w := &World{files: map[string]string{"/work/tauceti/a.lean": "Alpha\nbeta\nALPHA\n", "/work/tauceti/sub/b.lean": "beta\n"}, dirs: map[string][]string{}}
	w.addSystemFiles()
	w.index()
	return NewShell(NewFS(w))
}
func TestShellIsolationAndPersistence(t *testing.T) {
	s := testShell()
	cases := []struct{ cmd, want string }{{"cat /etc/passwd", "agent:x:1000"}, {"ls /", "bin\ndev\netc\nhome\ntmp\nwork\n"}, {"ls ~/", ""}, {"cd /tmp; cat > x <<'END'\nhello\nEND\ncat x | cat", "hello\n"}, {"pwd", "/tmp\n"}, {"echo /work/tauceti/*.lean", "/work/tauceti/a.lean"}, {"echo $UID $EUID $GID", "1000 1000 1000"}}
	for _, tc := range cases {
		got, e := s.Run(context.Background(), tc.cmd)
		if e != nil || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q %v", tc.cmd, got, e)
		}
	}
	got, e := s.Run(context.Background(), "doesnotexist")
	if e == nil || !strings.Contains(got, "command not found") {
		t.Fatal(got, e)
	}
}

func TestVirtualDevNull(t *testing.T) {
	s := testShell()
	for _, tc := range []struct{ cmd, want string }{
		{"echo discarded > /dev/null; echo kept", "kept\n"},
		{"cat missing 2>/dev/null; echo kept", "kept\n"},
		{"echo discarded >> /dev/null; cat < /dev/null; cat /dev/null", ""},
		{"echo discarded | tee /dev/null; cat /dev/null", "discarded\n"},
		{"echo discarded > /dev/../dev/null; cat /dev/null", ""},
		{"test -e /dev/null && echo exists", "exists\n"},
	} {
		got, err := s.Run(context.Background(), tc.cmd)
		if err != nil || got != tc.want {
			t.Errorf("%s: got %q, %v; want %q", tc.cmd, got, err, tc.want)
		}
	}
	if got := s.fs.Changed(); len(got) != 0 {
		t.Fatalf("null device changed overlay: %v", got)
	}
	if _, err := s.Run(context.Background(), "echo secret > /dev/not-null"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.fs.Read("/dev/not-null"); got != "secret\n" {
		t.Fatalf("neighboring virtual file: %q", got)
	}
}

func TestFindScanLimitReportsPartialResultsAndHowToNarrow(t *testing.T) {
	w := &World{files: map[string]string{}, dirs: map[string][]string{}}
	for i := 0; i < scanFileCap+10; i++ {
		w.files[fmt.Sprintf("/work/tauceti/large/%04d.lean", i)] = ""
	}
	w.addSystemFiles()
	w.index()
	s := NewShell(NewFS(w))
	var out, errout strings.Builder
	status := s.findCommand(context.Background(), []string{"large", "-name", "*.lean"}, &out, &errout, "/work/tauceti")
	if status != 2 || !strings.Contains(out.String(), "large/0000.lean\n") || strings.Contains(out.String(), "large/4100.lean") {
		t.Fatalf("status=%d output=%q", status, out.String())
	}
	for _, want := range []string{"4096 entries", "results are incomplete", `ls "large"`, "subdirectory", "-maxdepth"} {
		if !strings.Contains(errout.String(), want) {
			t.Errorf("missing %q in %q", want, errout.String())
		}
	}
	out.Reset()
	errout.Reset()
	if status = s.findCommand(context.Background(), []string{"large", "-maxdepth", "0"}, &out, &errout, "/work/tauceti"); status != 0 || out.String() != "large\n" || errout.Len() != 0 {
		t.Fatalf("narrowed search: status=%d output=%q error=%q", status, out.String(), errout.String())
	}
}
func TestNarrowSearchAvoidsTraversalLimit(t *testing.T) {
	w := &World{files: map[string]string{}, dirs: map[string][]string{}}
	for i := 0; i < scanFileCap; i++ {
		w.files[fmt.Sprintf("/work/tauceti/other/%04d.lean", i)] = "unrelated\n"
	}
	w.files["/work/tauceti/relevant/Target.lean"] = "theorem needle : True := trivial\n"
	w.addSystemFiles()
	w.index()
	s := NewShell(NewFS(w))
	got, err := s.Run(context.Background(), "rg -g '*.lean' needle .")
	if err == nil || !strings.Contains(got, "scan limit exceeded") {
		t.Fatalf("broad filtered search: %q, %v", got, err)
	}
	got, err = s.Run(context.Background(), "rg -g '*.lean' needle relevant")
	if err != nil || !strings.Contains(got, "relevant/Target.lean:1:theorem needle") {
		t.Fatalf("narrow search: %q, %v", got, err)
	}
}

func TestGrepScanLimitReturnsPartialResults(t *testing.T) {
	w := &World{files: map[string]string{}, dirs: map[string][]string{}}
	for i := 0; i < scanFileCap+10; i++ {
		w.files[fmt.Sprintf("/work/tauceti/large/%04d.lean", i)] = "needle\n"
	}
	w.addSystemFiles()
	w.index()
	s := NewShell(NewFS(w))
	for _, args := range [][]string{{"-n", "needle", "large"}, {"-q", "needle", "large"}} {
		var out, errout strings.Builder
		status := s.grepCommand(context.Background(), "rg", args, strings.NewReader(""), &out, &errout, "/work/tauceti")
		if status != 2 || !strings.Contains(errout.String(), "results are incomplete") {
			t.Fatalf("%v: status=%d error=%q", args, status, errout.String())
		}
		if args[0] == "-n" && (!strings.Contains(out.String(), "large/0000.lean:1:needle") || strings.Contains(out.String(), "large/4100.lean")) {
			t.Fatalf("partial output: %q", out.String())
		}
	}
}

func TestSearchAndFind(t *testing.T) {
	s := testShell()
	for _, tc := range []struct{ cmd, want string }{{"grep -in alpha a.lean", "1:Alpha\n3:ALPHA\n"}, {"rg -n beta .", "a.lean:2:beta\nsub/b.lean:1:beta"}, {"sed -n '2,3p' a.lean", "beta\nALPHA\n"}, {"sed 's/Alpha/x/g' a.lean", "x\nbeta\nALPHA\n"}, {"find . -name '*.lean'", "./a.lean\n./sub/b.lean"}} {
		got, e := s.Run(context.Background(), tc.cmd)
		if e != nil || !strings.Contains(got, tc.want) {
			t.Errorf("%s got %q: %v", tc.cmd, got, e)
		}
	}
}

func TestVirtualCommandLookup(t *testing.T) {
	s := testShell()
	for _, cmd := range []string{"command -v cat", "type cat", "hash cat"} {
		got, err := s.Run(context.Background(), cmd)
		if err != nil || strings.TrimSpace(got) != "/bin/cat" {
			t.Fatalf("%s: %q %v", cmd, got, err)
		}
	}
}

func TestXargs(t *testing.T) {
	s := testShell()
	got, err := s.Run(context.Background(), "printf '\"a b\" c' | xargs echo values:")
	if err != nil || got != "values: a b c\n" {
		t.Fatalf("%q %v", got, err)
	}
	got, err = s.Run(context.Background(), "printf 'a.lean' | xargs cat")
	if err != nil || !strings.Contains(got, "Alpha") {
		t.Fatalf("%q %v", got, err)
	}
}

func TestTelemetryShellCommands(t *testing.T) {
	s := testShell()
	tests := []struct{ cmd, want string }{
		{"seq 2 2 6", "2\n4\n6\n"},
		{"uname -srm", "Linux 0.0.0 x86_64\n"},
		{"id", "uid=1000(agent)"},
		{"env", "HOME=/home/agent\n"},
		{"sh -c 'echo yes > /tmp/nested'; cat /tmp/nested", "yes\n"},
		{"printf 'a:2\\nb:3\\n' | awk -F: '{print $1, $2+1}'", "a 3\nb 4\n"},
		{"printf 'a b\\nc d\\n' | awk 'NR == 2 {print NF, $2}'", "2 d\n"},
		{"printf 'a\\nb\\n' | awk 'END {print NR}'", "2\n"},
		{"mkdir -p /tmp/tree/sub; echo x > /tmp/tree/sub/a; rm -r /tmp/tree; ls /tmp", ""},
	}
	for _, tc := range tests {
		got, e := s.Run(context.Background(), tc.cmd)
		if e != nil || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q %v", tc.cmd, got, e)
		}
	}
	if s.fs.Exists("/tmp/tree") {
		t.Fatal("recursive remove left directory")
	}
	a, e := testShell().Run(context.Background(), "echo $$ $RANDOM $RANDOM")
	if e != nil {
		t.Fatal(e)
	}
	b, e := testShell().Run(context.Background(), "echo $$ $RANDOM $RANDOM")
	if e != nil || a != b {
		t.Fatalf("nondeterministic: %q %q %v", a, b, e)
	}
	if _, e = s.Run(context.Background(), "awk '{ system(\"id\") }' a.lean"); e == nil {
		t.Fatal("unsupported awk succeeded")
	}
}

func TestFindPrint0AndXargs(t *testing.T) {
	s := testShell()
	if err := s.fs.Write("/work/tauceti/a space\nfile", "special\n"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ command, want string }{
		{"find . -name 'a space*' -print0 | xargs -0 cat", "special\n"},
		{"printf 'a.lean\\nsub/b.lean\\n' | xargs -I{} echo 'file={}' '{}'", "file=a.lean a.lean\nfile=sub/b.lean sub/b.lean\n"},
		{"find . -name 'a space*' -print0 | xargs -0 -I{} cat '{}'", "special\n"},
		{"printf 'a\\0b\\0' | xargs -0 echo", "a b\n"},
	} {
		got, err := s.Run(context.Background(), tc.command)
		if err != nil || got != tc.want {
			t.Errorf("%s: got %q, %v", tc.command, got, err)
		}
	}
	for _, command := range []string{"python3", "python", "perl"} {
		got, err := s.Run(context.Background(), command)
		if err == nil || got != "This machine has no Python or Perl; use awk, sed, grep or the tools.\n" {
			t.Errorf("%s: %q %v", command, got, err)
		}
	}
	if got, err := s.Run(context.Background(), "lean_check"); err == nil || !strings.Contains(got, "available only during") {
		t.Fatalf("%q %v", got, err)
	}
}
