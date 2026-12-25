package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestShellRunSpecCWD(t *testing.T) {
	if os.Getenv("AGENTOS_TEST_SHELL_SPEC") == "1" {
		if err := parseShell(os.Args[3:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	fixture := "testdata/fixture-project"
	image := filepath.Join(t.TempDir(), "image.tar.gz")
	if err := buildImage(image, []string{"workspace=" + filepath.Join(fixture, "world")}); err != nil {
		t.Fatal(err)
	}
	run := func(image, command string, flags ...string) (string, error) {
		args := []string{"-test.run=^TestShellRunSpecCWD$", "--"}
		if image != "" {
			args = append(args, "--image", image)
		}
		cmd := exec.Command(os.Args[0], append(append(args, flags...), command)...)
		cmd.Env = append(os.Environ(), "AGENTOS_TEST_SHELL_SPEC=1")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if got, err := run(image, "pwd && ls"); got != "/work\nworkspace\n" || err != nil {
		t.Fatalf("default shell cwd: %q, %v", got, err)
	}
	raw, err := os.ReadFile(filepath.Join(fixture, "run-spec.json"))
	if err != nil {
		t.Fatal(err)
	}
	spec := filepath.Join(filepath.Dir(image), "run-spec.json")
	if err := os.WriteFile(spec, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := run("", "pwd && cat welcome.txt", "--spec", spec); got != "/work/workspace/start\nNorthstar workspace\n" || err != nil {
		t.Fatalf("configured shell cwd: %q, %v", got, err)
	}
	empty := filepath.Join(t.TempDir(), "empty.tar.gz")
	if err := buildImage(empty, []string{"workspace=" + t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if got, err := run(empty, "pwd && ls"); got != "/work\nworkspace\n" || err != nil {
		t.Fatalf("empty image shell cwd: %q, %v", got, err)
	}
	if got, err := run(empty, "pwd", "--spec", spec); err == nil || !strings.Contains(got, "is not a directory in the image") {
		t.Fatalf("missing shell cwd: %q, %v", got, err)
	}
}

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
		got, err := testShell().runForTool(context.Background(), "ls /")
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
	w := &World{files: map[string]string{"/work/tauceti/a.lean": "Alpha\nbeta\nALPHA\n", "/work/tauceti/sub/b.lean": "beta\n"}, dirs: map[string][]string{}, cwd: "/work/tauceti"}
	w.addSystemFiles()
	w.index()
	return NewShell(NewFS(w))
}
func TestShellIsolationAndPersistence(t *testing.T) {
	s := testShell()
	cases := []struct{ cmd, want string }{{"cat /etc/passwd", "agent:x:1000"}, {"ls /", "bin\ndev\netc\nhome\ntmp\nusr\nwork\n"}, {"ls ~/", ""}, {"cd /tmp; cat > x <<'END'\nhello\nEND\ncat x | cat", "hello\n"}, {"pwd", "/tmp\n"}, {"echo /work/tauceti/*.lean", "/work/tauceti/a.lean"}, {"echo $UID $EUID $GID", "1000 1000 1000"}}
	for _, tc := range cases {
		got, e := s.runForTool(context.Background(), tc.cmd)
		if e != nil || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q %v", tc.cmd, got, e)
		}
	}
	got, e := s.runForTool(context.Background(), "doesnotexist")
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
		got, err := s.runForTool(context.Background(), tc.cmd)
		if err != nil || got != tc.want {
			t.Errorf("%s: got %q, %v; want %q", tc.cmd, got, err, tc.want)
		}
	}
	if got := s.fs.Changed(); len(got) != 0 {
		t.Fatalf("null device changed overlay: %v", got)
	}
	if _, err := s.runForTool(context.Background(), "echo secret > /dev/not-null"); err != nil {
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
	got, err := s.runForTool(context.Background(), "cd tauceti; rg -g '*.lean' needle .")
	if err == nil || !strings.Contains(got, "scan limit exceeded") {
		t.Fatalf("broad filtered search: %q, %v", got, err)
	}
	got, err = s.runForTool(context.Background(), "rg -g '*.lean' needle relevant")
	if err != nil || !strings.Contains(got, "relevant/Target.lean:1:theorem needle") {
		t.Fatalf("narrow search: %q, %v", got, err)
	}
	for _, cmd := range []string{
		"find . -name Target.lean",
		"find . -name Target.lean -type f",
		"find . -type f -name Target.lean",
		"find . -iname target.lean",
		"find . -iname target.lean -type f",
		"find . -type f -iname target.lean",
	} {
		got, err := s.runForTool(context.Background(), cmd)
		if err != nil || got != "./relevant/Target.lean\n" {
			t.Errorf("%s: %q, %v", cmd, got, err)
		}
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
		got, e := s.runForTool(context.Background(), tc.cmd)
		if e != nil || !strings.Contains(got, tc.want) {
			t.Errorf("%s got %q: %v", tc.cmd, got, e)
		}
	}
	got, err := s.runForTool(context.Background(), `printf 'text\n\n' | grep -n '^$'`)
	if err != nil || got != "2:\n" {
		t.Fatalf("grep blank lines: %q, %v", got, err)
	}
}

// Holding the output pipe open keeps a real multi-file search in each slot
// until every single-file and stdin pipeline has completed.
func TestSearchConcurrentPipelines(t *testing.T) {
	w := testShell().fs.w
	const callers = 64
	start := make(chan struct{})
	type result struct {
		out, want string
		err       error
	}
	light := make(chan result, callers/2)
	heavy := make(chan result, callers/2)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	readers := make([]*io.PipeReader, cap(scanSlots))
	for i := range readers {
		r, writer := io.Pipe()
		t.Cleanup(func() { r.Close() })
		readers[i] = r
		go func() {
			s := NewShell(NewFS(w))
			status := s.grepCommand(ctx, "rg", []string{"-Fl", "beta", "."}, nil, writer, writer, s.cwd)
			writer.Close()
			var err error
			if status != 0 {
				err = fmt.Errorf("rg exited %d", status)
			}
			heavy <- result{err: err}
		}()
		// A first line confirms the slot is held. The next waits for a read.
		first := make([]byte, len("a.lean\n"))
		if _, err := io.ReadFull(r, first); err != nil || string(first) != "a.lean\n" {
			t.Fatalf("multi-file search failed to start: %q %v", first, err)
		}
	}
	for i := len(readers); i < callers; i++ {
		go func() {
			s := NewShell(NewFS(w))
			<-start
			cmd, want, results := "rg -Fl beta .", "a.lean\nsub/b.lean\n", heavy
			if i >= callers/2 {
				cmd, want, results = "grep -F beta a.lean | cat", "beta\n", light
				if i%2 == 0 {
					cmd = "cat a.lean | grep -F beta"
				}
			}
			out, err := s.runForTool(ctx, cmd)
			results <- result{out, want, err}
		}()
	}
	close(start)
	for range callers / 2 {
		select {
		case r := <-light:
			if r.err != nil || r.out != r.want {
				t.Errorf("pipeline returned %q, %v; want %q", r.out, r.err, r.want)
			}
		case <-ctx.Done():
			t.Fatal("pipelines did not finish while the search slots were occupied")
		}
	}
	for _, r := range readers {
		rest, err := io.ReadAll(r)
		if err != nil || string(rest) != "sub/b.lean\n" {
			t.Errorf("in-flight search returned %q, %v", rest, err)
		}
	}
	for range callers / 2 {
		r := <-heavy
		if r.err != nil || r.out != r.want {
			t.Errorf("multi-file search returned %q, %v; want %q", r.out, r.err, r.want)
		}
	}
	t.Logf("%d callers completed, including %d single-file and stdin pipelines with every slot occupied", callers, callers/2)
}

func TestIndexedSearchOverlays(t *testing.T) {
	source := t.TempDir()
	if err := os.Mkdir(filepath.Join(source, "a"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(source, "removed"), 0700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		".keep": "", "a/file": "unchanged\nneedle\n", "a-more": "needle\n", "delete": "needle\n",
		"edit": "needle\n", "quiet": "quiet\n", "removed/file": "needle\n",
	} {
		if err := os.WriteFile(filepath.Join(source, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	archive := filepath.Join(t.TempDir(), "world.tar.gz")
	if err := buildImage(archive, []string{"tauceti=" + source}); err != nil {
		t.Fatal(err)
	}
	w, err := LoadWorld(archive)
	if err != nil {
		t.Fatal(err)
	}
	w.cwd = "/work/tauceti"
	base := NewShell(NewFS(w))
	lane := NewShell(NewFS(w))
	if out, err := lane.runForTool(context.Background(), "rm delete; rm -r removed; echo different > edit; echo needle > quiet; echo needle > added"); err != nil || out != "" {
		t.Fatalf("overlay setup: %q %v", out, err)
	}
	for _, tc := range []struct {
		shell     *Shell
		cmd, want string
	}{
		{base, "rg -F needle .", "a/file:2:needle\na-more:1:needle\ndelete:1:needle\nedit:1:needle\nremoved/file:1:needle\n"},
		{lane, "rg -F needle .", "a/file:2:needle\na-more:1:needle\nadded:1:needle\nquiet:1:needle\n"},
		{lane, "grep -rF needle .", "./a/file:needle\n./a-more:needle\n./added:needle\n./quiet:needle\n"},
		{lane, "grep -rF unchanged .", "./a/file:unchanged\n"},
		{lane, "rg -Fc needle .", ".keep:0\na/file:1\na-more:1\nadded:1\nedit:0\nquiet:1\n"},
		{lane, "rg -FL needle .", ".keep\nedit\n"},
		{lane, "rg -F -g 'quiet' needle .", "quiet:1:needle\n"},
		{lane, "find . -type f", "./.keep\n./a/file\n./a-more\n./added\n./edit\n./quiet\n"},
		{lane, "find . -maxdepth 0", ".\n"},
	} {
		if out, err := tc.shell.runForTool(context.Background(), tc.cmd); err != nil || out != tc.want {
			t.Errorf("%s returned %q, %v; want %q", tc.cmd, out, err, tc.want)
		}
	}
}

func TestVirtualCommandLookup(t *testing.T) {
	s := testShell()
	for _, item := range []struct{ cmd, want string }{
		{"command -v cat", "/usr/bin/cat"},
		{"type cat", "cat is /usr/bin/cat"},
		{"hash cat", ""},
		{"command -v printf", "printf"},
		{"type printf", "printf is a shell builtin"},
	} {
		got, err := s.runForTool(context.Background(), item.cmd)
		if err != nil || strings.TrimSpace(got) != item.want {
			t.Fatalf("%s: %q %v", item.cmd, got, err)
		}
	}
}

func TestXargs(t *testing.T) {
	s := testShell()
	got, err := s.runForTool(context.Background(), "printf '\"a b\" c' | xargs echo values:")
	if err != nil || got != "values: a b c\n" {
		t.Fatalf("%q %v", got, err)
	}
	got, err = s.runForTool(context.Background(), "printf 'a.lean' | xargs cat")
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
		got, e := s.runForTool(context.Background(), tc.cmd)
		if e != nil || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q %v", tc.cmd, got, e)
		}
	}
	if s.fs.Exists("/tmp/tree") {
		t.Fatal("recursive remove left directory")
	}
	a, e := testShell().runForTool(context.Background(), "echo $$ $RANDOM $RANDOM")
	if e != nil {
		t.Fatal(e)
	}
	b, e := testShell().runForTool(context.Background(), "echo $$ $RANDOM $RANDOM")
	if e != nil || a != b {
		t.Fatalf("nondeterministic: %q %q %v", a, b, e)
	}
	if _, e = s.runForTool(context.Background(), "awk '{ system(\"id\") }' a.lean"); e == nil {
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
		got, err := s.runForTool(context.Background(), tc.command)
		if err != nil || got != tc.want {
			t.Errorf("%s: got %q, %v", tc.command, got, err)
		}
	}
	for _, command := range []string{"python3", "python", "perl"} {
		got, err := s.runForTool(context.Background(), command)
		if err == nil || !strings.Contains(got, "unsupported command; use awk, sed, grep or the tools") {
			t.Errorf("%s: %q %v", command, got, err)
		}
	}
	if got, err := s.runForTool(context.Background(), "lean_check"); err == nil || !strings.Contains(got, "available only during") {
		t.Fatalf("%q %v", got, err)
	}
}

func TestFindFilteredFilesBeyondScanLimit(t *testing.T) {
	w := &World{files: map[string]string{}, dirs: map[string][]string{}, cwd: "/work/tauceti"}
	for i := range scanFileCap + 10 {
		w.files[fmt.Sprintf("/work/tauceti/a%04d.txt", i)] = ""
	}
	w.files["/work/tauceti/z-last.lean"] = ""
	w.index()
	s := NewShell(NewFS(w))
	for _, command := range []string{
		"find . -type f -path './z-last.lean'",
		"find . -type f -name 'z-*.lean'",
		"find . -name z-last.lean -type f",
		"find . -iname Z-LAST.LEAN -type f",
	} {
		t.Run(command, func(t *testing.T) {
			got, err := s.runForTool(context.Background(), command)
			if err != nil || got != "./z-last.lean\n" {
				t.Fatalf("got %q (%v), want the late file", got, err)
			}
		})
	}
	var out, errout strings.Builder
	code := s.findCommand(context.Background(), []string{"."}, &out, &errout, "/work/tauceti")
	if code != 2 || strings.Count(out.String(), "\n") != scanFileCap ||
		strings.Contains(out.String(), "./z-last.lean") ||
		!strings.Contains(errout.String(), "4096 entries); results are incomplete") {
		t.Fatalf("unfiltered find status=%d, lines=%d, stderr=%q", code, strings.Count(out.String(), "\n"), errout.String())
	}
}
