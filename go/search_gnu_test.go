package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

type gnuSearchFixture struct {
	Dirs  []string
	Files map[string]struct {
		Data    string
		Seconds *int64
		Nanos   int64
	}
	Cases []struct{ ID, Command string }
}

type searchResultFixture struct {
	ID             string
	Status         int
	Stdout, Stderr string
}

func readSearchFixture(t *testing.T, name string, dst any) {
	t.Helper()
	data, err := os.ReadFile(path.Join("testdata/search-gnu", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, dst); err != nil {
		t.Fatal(err)
	}
}

func loadSearchFixture(t *testing.T, fixture gnuSearchFixture) *World {
	t.Helper()
	temp := t.TempDir()
	src := filepath.Join(temp, "fixture")
	dirs := map[string]bool{src: true}
	makeDir := func(rel string) {
		for name := rel; name != "."; name = path.Dir(name) {
			dirs[filepath.Join(src, name)] = true
		}
		if err := os.MkdirAll(filepath.Join(src, rel), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range fixture.Dirs {
		makeDir(dir)
	}
	for _, name := range slices.Sorted(maps.Keys(fixture.Files)) {
		file := fixture.Files[name]
		makeDir(path.Dir(name))
		target := filepath.Join(src, name)
		if err := os.WriteFile(target, []byte(file.Data), 0o644); err != nil {
			t.Fatal(err)
		}
		seconds := epoch.Unix()
		if file.Seconds != nil {
			seconds = *file.Seconds
		}
		modified := time.Unix(seconds, file.Nanos)
		if err := os.Chtimes(target, modified, modified); err != nil {
			t.Fatal(err)
		}
	}
	for dir := range dirs {
		if err := os.Chtimes(dir, epoch, epoch); err != nil {
			t.Fatal(err)
		}
	}
	name := filepath.Join(temp, "fixture.tar.gz")
	if err := buildImage(name, []string{"fixture=" + src}); err != nil {
		t.Fatal(err)
	}
	world, err := LoadWorld(name)
	if err != nil {
		t.Fatal(err)
	}
	return world
}

func TestSimSearchImageFilteredDirectories(t *testing.T) {
	temp := t.TempDir()
	src := filepath.Join(temp, "src")
	for _, dir := range []string{"kept", "excluded", "parent/child"} {
		if err := os.MkdirAll(filepath.Join(src, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(src, "parent/child/file.txt"), []byte("text\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	modified := epoch.Add(time.Second)
	if err := os.Chtimes(filepath.Join(src, "kept"), modified, modified); err != nil {
		t.Fatal(err)
	}
	image := filepath.Join(temp, "fixture.tar.gz")
	if err := buildImage(image, []string{"fixture=" + src + ":kept,**/*.txt"}); err != nil {
		t.Fatal(err)
	}
	world, err := LoadWorld(image)
	if err != nil {
		t.Fatal(err)
	}
	s := NewShell(NewFS(world))
	out, err := s.runForTool(t.Context(), "cd /work/fixture && find . -mindepth 1")
	if err != nil || out != "./kept\n./parent\n./parent/child\n./parent/child/file.txt\n" {
		t.Fatalf("filtered image entries = %q (%v)", out, err)
	}
	info, err := s.fs.Stat("/work/fixture/kept")
	if err != nil || !info.ModTime().Equal(modified) {
		t.Fatalf("directory metadata = %v (%v), want mtime %v", info, err, modified)
	}
}

func TestSimSearchFindExecArgumentBudget(t *testing.T) {
	s := testShell()
	name := strings.Repeat("n", 220)
	if err := s.fs.Write(path.Join(s.cwd, name), ""); err != nil {
		t.Fatal(err)
	}
	var out, errout strings.Builder
	// Choose a template that must be rejected before its replacements are allocated.
	command := fmt.Sprintf(`find %s a.lean -exec echo %s \; -o -print`, name, strings.Repeat("{}", 8192))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err := s.run(t.Context(), command, s.cwd, strings.NewReader(""), &out, &errout, false)
	runtime.ReadMemStats(&after)
	if shellExitStatus(err) != 1 || out.Len() != 0 || errout.String() != "find: command too long\n" {
		t.Fatalf("status = %v, stdout length = %d, stderr = %q", err, out.Len(), errout.String())
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 1<<20 {
		t.Fatalf("rejecting an oversized -exec argument allocated %d bytes", allocated)
	}
}

func TestSimSearchGNUParity(t *testing.T) {
	var fixture gnuSearchFixture
	var expected []searchResultFixture
	readSearchFixture(t, "fixture.json", &fixture)
	readSearchFixture(t, "expected.json", &expected)
	if len(fixture.Cases) != len(expected) {
		t.Fatalf("%d cases, %d recorded results", len(fixture.Cases), len(expected))
	}
	world := loadSearchFixture(t, fixture)
	tests := map[string]bool{}
	for i, tc := range fixture.Cases {
		want := expected[i]
		if tc.ID != want.ID || tc.ID == "" || tests[tc.ID] {
			t.Fatalf("invalid fixture case %d: %q, expected result %q", i, tc.ID, want.ID)
		}
		tests[tc.ID] = true
		t.Run(tc.ID, func(t *testing.T) {
			s := NewShell(NewFS(world))
			s.cwd = "/work/fixture"
			out, errout, err := s.Run(t.Context(), tc.Command)
			got := searchResultFixture{tc.ID, shellExitStatus(err), out, errout}
			switch tc.ID {
			case "xargs-replace-child-exit-126", "xargs-replace-child-exit-127":
				// The GNU fixture substitutes bytes directly into a shell script.
				// Keep its recorded results and assert the deliberate policy difference.
				want.Status, want.Stdout = 2, ""
				want.Stderr = "policy [tainted-shell-code]: sh: unsupported shell code from expanded data (input stream)\n"
			case "xargs-nonexecutable-path":
				want.Stderr = "policy [executable-path]: xargs: unsupported executable \"./reference\": Permission denied\n"
			}
			if got != want {
				t.Fatalf("%s\nstatus %d, want %d\nstdout %q, want %q\nstderr %q, want %q",
					tc.Command, got.Status, want.Status, got.Stdout, want.Stdout, got.Stderr, want.Stderr)
			}
		})
	}
}

func TestSimSearchXargsReplacementBudget(t *testing.T) {
	s := testShell()
	args := []string{"-I{}", "echo", strings.Repeat("{}", 4096)}
	in := strings.NewReader(strings.Repeat("x", 4096) + "\n")
	var out, errout strings.Builder
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	status := s.xargsCommand(t.Context(), args, in, &out, &errout, s.cwd)
	runtime.ReadMemStats(&after)
	if status != 1 || out.Len() != 0 || errout.String() != "xargs: argument list too long\n" {
		t.Fatalf("status = %d, stdout = %q, stderr = %q", status, out.String(), errout.String())
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 2<<20 {
		t.Fatalf("rejecting a 16 MiB replacement allocated %d bytes", allocated)
	}
}

func TestSimSearchNestedFindWithOccupiedSlot(t *testing.T) {
	release := acquireScan(t.Context())
	if release == nil {
		t.Fatal("could not reserve a scan slot")
	}
	defer release()
	s := testShell()
	command := `find a.lean -exec sh -c 'find a.lean -exec grep -i alpha \{\} \;' \;`
	out, err := s.runForTool(t.Context(), command)
	if err != nil || out != "Alpha\nALPHA\n" {
		t.Fatalf("%s: got %q (%v)", command, out, err)
	}
}

var (
	grepOptions = searchCommandDefinitions["grep"].options
	rgOptions   = searchCommandDefinitions["rg"].options
)

func TestSimSearchOptionTables(t *testing.T) {
	type example struct {
		name string
		args []string
	}
	shortArgs := func(name string, opts commandOptions, values map[string]string, tail []string) []example {
		var cases []example
		for _, flag := range opts.flags + opts.values {
			key := string(flag)
			args := []string{"-" + key}
			if strings.Contains(opts.values, key) {
				args = append(args, values[key])
			}
			cases = append(cases, example{name, append(args, tail...)})
		}
		for _, long := range slices.Sorted(maps.Keys(opts.long)) {
			key := opts.long[long]
			args := []string{long}
			if value, ok := values[key]; ok {
				args[0] += "=" + value
			}
			cases = append(cases, example{name, append(args, tail...)})
		}
		return cases
	}
	var valid []example
	grepValues := map[string]string{"A": "1", "B": "1", "C": "1", "m": "1", "e": "beta", "--include": "*.lean", "--exclude": "*.txt", "g": "*.lean"}
	valid = append(valid, shortArgs("grep", grepOptions, grepValues, []string{"a.lean"})...)
	valid = append(valid, shortArgs("rg", rgOptions, map[string]string{"e": "beta", "m": "2", "g": "*.lean", "--include": "*.lean", "--exclude": "*.txt"}, []string{"."})...)
	valid = append(valid, shortArgs("xargs", xargsOptions, map[string]string{"I": "{}", "n": "1"}, []string{"echo", "{}"})...)
	valid = append(valid, shortArgs("diff", diffOptions, nil, []string{"a.lean", "a.lean"})...)
	findValues := map[string]string{
		"-name": "*.lean", "-iname": "*.LEAN", "-path": "./a.lean", "-type": "f",
		"-maxdepth": "1", "-mindepth": "1", "-newer": "a.lean", "-size": "1b",
	}
	for _, key := range slices.Sorted(maps.Keys(findOptions)) {
		args := []string{".", key}
		switch key {
		case "-exec":
			args = append(args, "true", "{}", ";")
		case "-a", "-and", "-o", "-or":
			args = []string{".", "-type", "f", key, "-print"}
		case "-not":
			args = append(args, "-empty")
		default:
			if findOptions[key] == findValue {
				value, ok := findValues[key]
				if !ok {
					t.Fatalf("missing example argument for %s", key)
				}
				args = append(args, value)
			}
		}
		valid = append(valid, example{"find", args})
	}
	s := testShell()
	run := func(name string, args []string) (int, string) {
		var errout strings.Builder
		var out strings.Builder
		status := s.command(context.Background(), name, args, strings.NewReader(""), &out, &errout, s.cwd)
		return status, errout.String()
	}
	for _, tc := range valid {
		// Give both grep variants an explicit pattern unless this is a -e test.
		if (tc.name == "grep" || tc.name == "rg") && tc.args[0] != "--files" && tc.args[0] != "-e" && !strings.HasPrefix(tc.args[0], "--regexp=") {
			tail := len(tc.args) - 1
			tc.args = append(tc.args[:tail:tail], "beta", tc.args[tail])
		}
		status, diagnostic := run(tc.name, tc.args)
		if status > 1 || diagnostic != "" {
			t.Errorf("%s %v: expected supported option, got %d with %q", tc.name, tc.args, status, diagnostic)
		}
	}
	refusals := map[string][]string{
		"grep":  {"-P", "--color=never", "--binary-files=text", "--count=no", "-nZ"},
		"egrep": {"-P"}, "fgrep": {"--exclude-dir=tmp"},
		"rg":    {"--pre", "--color=never", "-S", "-nZ"},
		"find":  {"-delete", "-printf", "-mtime", "-L", "-execdir", "--version"},
		"xargs": {"-P", "-L", "--show-limits", "-rZ"},
		"diff":  {"-N", "-r", "-y", "--ignore-space-change", "--brief=no", "-uqZ"},
	}
	for _, row := range []struct {
		name string
		opts commandOptions
	}{{"grep", grepOptions}, {"rg", rgOptions}, {"xargs", xargsOptions}, {"diff", diffOptions}} {
		for _, flag := range "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789" {
			if !strings.ContainsRune(row.opts.flags+row.opts.values, flag) {
				refusals[row.name] = append(refusals[row.name], "-"+string(flag))
			}
		}
	}
	for name, options := range refusals {
		for _, option := range options {
			code, diagnostic := run(name, []string{option})
			label := name
			if d := searchCommandDefinitions[name]; d != nil {
				label = d.file
			}
			want := fmt.Sprintf("%s: unsupported option %s\n", label, option)
			if code == 0 || diagnostic != want {
				t.Errorf("%s %s: got %d and %q, want nonzero and %q", name, option, code, diagnostic, want)
			}
		}
	}
}

func TestSimSearchRetainsRGBehavior(t *testing.T) {
	s := testShell()
	for _, tc := range []struct {
		command, out string
		status       int
	}{
		{"rg beta", "a.lean:2:beta\nsub/b.lean:1:beta\n", 0},
		{"rg -Fn -g '*.lean' beta ./sub", "sub/b.lean:1:beta\n", 0},
		{"rg -h -i -m 1 alpha a.lean", "1:Alpha\n", 0},
		{"rg -o et a.lean", "a.lean:2:et\n", 0},
		{"rg -e alpha -e beta a.lean", "a.lean:2:beta\n", 0},
		{"rg -q no-match a.lean", "", 1},
	} {
		got, err := s.runForTool(t.Context(), tc.command)
		if got != tc.out || shellExitStatus(err) != tc.status {
			t.Errorf("%s: got %q (%v), want %q (status %d)", tc.command, got, err, tc.out, tc.status)
		}
	}
}

func TestSimSearchOverlayMetadata(t *testing.T) {
	s := testShell()
	command := "printf beta > a.lean; printf alpha > other; find a.lean other -newer a.lean"
	got, err := s.runForTool(t.Context(), command)
	if err != nil || got != "other\n" {
		t.Fatalf("%s: got %q (%v)", command, got, err)
	}
}
