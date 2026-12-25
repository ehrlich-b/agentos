package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func writeWorldFile(t testing.TB, f *FS, p, text string) {
	t.Helper()
	if err := f.Write(p, text); err != nil {
		t.Fatal(err)
	}
}

func expectWorldFile(t *testing.T, f *FS, p, want string) {
	t.Helper()
	if got, ok := f.Read(p); !ok || got != want {
		t.Fatalf("%s = %q, exists %t, want %q", p, got, ok, want)
	}
}

func TestWorldForkDirtyOverlay(t *testing.T) {
	parent := testShell().fs
	const notes = "/work/tauceti/notes"
	if err := parent.Mkdir(notes); err != nil {
		t.Fatal(err)
	}
	writeWorldFile(t, parent, notes+"/draft", "parent draft")
	const gone = "/work/tauceti/a.lean"
	if !parent.Remove(gone) {
		t.Fatal("failed to prepare a deletion")
	}

	child, sibling := parent.Fork(), parent.Fork()
	if child.w != parent.w || child.overlay != parent.overlay || sibling.overlay != child.overlay {
		t.Fatal("forks did not share the dirty snapshot")
	}
	expectWorldFile(t, child, notes+"/draft", "parent draft")
	if child.Exists(gone) || len(child.Delta()) != 0 {
		t.Fatalf("inherited deletion or clean delta missing: %v", child.Delta())
	}
	before, err := parent.Stat(notes + "/draft")
	if err != nil {
		t.Fatal(err)
	}
	inherited, err := child.Stat(notes + "/draft")
	if err != nil || !inherited.ModTime().Equal(before.ModTime()) {
		t.Fatalf("fork did not inherit file metadata: %v, %v", inherited, err)
	}

	writeWorldFile(t, parent, notes+"/draft", "parent continued")
	sh := NewShell(child)
	stdout, stderr, err := sh.Run(t.Context(), "echo child draft > notes/draft; mkdir notes/new; ls notes")
	if err != nil || stdout != "draft\nnew\n" {
		t.Fatalf("fork shell output = %q, stderr = %q, error = %v", stdout, stderr, err)
	}
	expectWorldFile(t, parent, notes+"/draft", "parent continued")
	expectWorldFile(t, sibling, notes+"/draft", "parent draft")
	expectWorldFile(t, child, notes+"/draft", "child draft\n")
	delta := child.Delta()
	if len(delta) != 1 || delta[notes+"/draft"] == nil || *delta[notes+"/draft"] != "child draft\n" {
		t.Fatalf("child delta: %v", delta)
	}
	*delta[notes+"/draft"] = "mutated export"
	expectWorldFile(t, child, notes+"/draft", "child draft\n")
	if parent.Exists(notes+"/new") || sibling.Exists(notes+"/new") {
		t.Fatal("fork directory escaped its overlay")
	}
	grandchild := child.Fork()
	if len(grandchild.Changed()) != 0 {
		t.Fatal("nested fork started with changes")
	}
	if !child.Remove(notes + "/draft") {
		t.Fatal("child removal failed")
	}
	expectWorldFile(t, grandchild, notes+"/draft", "child draft\n")
}

func TestQueryWorldsSharedSlab(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"base", "removed", "hidden/nested"} {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("shared NEEDLE file\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	archive := filepath.Join(t.TempDir(), "world.tar.gz")
	if err := buildImage(archive, []string{"fixture=" + root}); err != nil {
		t.Fatal(err)
	}
	image, err := LoadWorld(archive)
	if err != nil {
		t.Fatal(err)
	}
	parent := NewFS(image)
	const dir = "/work/fixture/"
	writeWorldFile(t, parent, dir+"dirty", "dirty NEEDLE")
	if !parent.Remove(dir + "removed") {
		t.Fatal("parent deletion failed")
	}
	left, right := parent.Fork(), parent.Fork()
	if !left.Remove(dir + "base") {
		t.Fatal("child deletion failed")
	}
	left.RemoveTreeEntry(dir + "hidden")
	writeWorldFile(t, left, dir+"left", "NEEDLE")
	writeWorldFile(t, right, dir+"dirty", "different")
	writeWorldFile(t, right, dir+"right", "NEEDLE")
	other := testShell().fs
	writeWorldFile(t, other, "/work/tauceti/other", "NEEDLE")

	want := [][]string{
		{dir + "dirty", dir + "left"},
		{dir + "base", dir + "hidden/nested", dir + "right"},
		{dir + "base", dir + "dirty", dir + "hidden/nested"},
		{"/work/tauceti/other"},
		{dir + "dirty", dir + "left"},
	}
	if got := QueryWorlds([]*FS{left, right, parent, other, left}, "NEEDLE"); !reflect.DeepEqual(got, want) {
		t.Fatalf("query = %q, want %q", got, want)
	}
	if got := QueryWorlds([]*FS{left, right}, "needle"); len(got) != 2 || len(got[0])+len(got[1]) != 0 {
		t.Fatalf("literal query = %q", got)
	}
}

func TestWorldAdoptGrantBoundary(t *testing.T) {
	parent := testShell().fs
	const draft = "/work/tauceti/draft"
	const gone = "/work/tauceti/a.lean"
	const output = "/work/tauceti/result"
	writeWorldFile(t, parent, draft, "draft")
	digest := parent.Digest()
	child, sibling := parent.Fork(), parent.Fork()

	if !child.Remove(gone) {
		t.Fatal("child deletion failed")
	}
	if err := child.Mkdir(output); err != nil {
		t.Fatal(err)
	}
	writeWorldFile(t, child, output+"/file", "result")
	grant, err := parent.GrantAdoption(child, digest)
	if err != nil || grant == "" {
		t.Fatalf("grant issuance: %v", err)
	}
	for _, tc := range []struct {
		name, expected, grant string
		child                 *FS
	}{
		{"missing", digest, "", child},
		{"forged", digest, child.Digest(), child},
		{"wrong parent digest", sibling.Digest(), grant, child},
		{"sibling", digest, grant, sibling},
		{"descendant", digest, grant, child.Fork()},
		{"unrelated", digest, grant, NewFS(parent.w)},
		{"self", digest, grant, parent},
		{"nil", digest, grant, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := parent.Adopt(tc.child, tc.expected, tc.grant); err == nil {
				t.Fatal("unapproved adoption")
			}
			if parent.Digest() != digest || parent.Exists(output) || !parent.Exists(gone) {
				t.Fatal("refusal changed the parent")
			}
		})
	}
	if err := child.touch(output + "/file"); err != nil {
		t.Fatal(err)
	}
	if err := parent.Adopt(child, digest, grant); err == nil {
		t.Fatal("grant allowed a changed child")
	}
	grant, err = parent.GrantAdoption(child, digest)
	if err != nil {
		t.Fatal(err)
	}
	if err := parent.Adopt(child, digest, grant); err != nil {
		t.Fatal(err)
	}
	if parent.Exists(gone) || !parent.IsDir(output) || parent.overlay != child.overlay {
		t.Fatal("approved snapshot was not published")
	}
	expectWorldFile(t, parent, output+"/file", "result")
	expectWorldFile(t, parent, draft, "draft")
	if child.Exists(gone) || !sibling.Exists(gone) || sibling.Exists(output) {
		t.Fatal("adoption affected another world")
	}
	if err := parent.Adopt(child, digest, grant); err == nil {
		t.Fatal("grant replay succeeded")
	}
	writeWorldFile(t, child, output+"/file", "child continued")
	expectWorldFile(t, parent, output+"/file", "result")

	digest = parent.Digest()
	stale := parent.Fork()
	grant, err = parent.GrantAdoption(stale, digest)
	if err != nil {
		t.Fatal(err)
	}
	writeWorldFile(t, parent, draft, "moved")
	writeWorldFile(t, parent, draft, "draft")
	for _, expected := range []string{digest, parent.Digest()} {
		if err := parent.Adopt(stale, expected, grant); err == nil {
			t.Fatal("adoption allowed a moved parent")
		}
	}
	if _, err := parent.GrantAdoption(stale, parent.Digest()); err == nil {
		t.Fatal("issuance allowed a moved parent")
	}
}

func TestWorldAdoptConcurrent(t *testing.T) {
	parent := testShell().fs
	const candidate = "/work/tauceti/candidate"
	expected := parent.Digest()
	results := make(chan error, 2)
	start := make(chan struct{})
	for _, text := range []string{"one", "two"} {
		child := parent.Fork()
		writeWorldFile(t, child, candidate, text)
		grant, err := parent.GrantAdoption(child, expected)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			<-start
			results <- parent.Adopt(child, expected, grant)
		}()
	}
	close(start)
	if first, second := <-results, <-results; (first == nil) == (second == nil) {
		t.Fatalf("expected one publisher, got %v and %v", first, second)
	}
	if got, ok := parent.Read(candidate); !ok || got != "one" && got != "two" {
		t.Fatalf("published candidate: %q, %t", got, ok)
	}
}

func TestWorldForkNoAuthority(t *testing.T) {
	const secret = "synthetic-world-fork-secret"
	auth := &planAuth{dir: t.TempDir()}
	if err := auth.save(planCredential{AccessToken: secret}); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(auth.dir, "synthetic.key")
	if err := os.WriteFile(keyPath, []byte(secret), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENTOS_FORK_TEST_KEY", secret)

	sh := testShell()
	sh.leanCheck = func(context.Context, string, string) (string, bool) { return secret, true }
	parent := sh.fs
	digest := parent.Digest()
	grant, err := parent.GrantAdoption(parent.Fork(), digest)
	if err != nil || grant == "" {
		t.Fatalf("parent adoption key fixture: %v", err)
	}
	child := parent.Fork()
	if child.adoptionKey != nil {
		t.Fatal("child inherited adoption key")
	}
	childShell := NewShell(child)
	stdout, stderr, err := childShell.Run(t.Context(), "env; lean_check")
	if err == nil || strings.Contains(stdout+stderr, secret) || strings.Contains(stdout, "AGENTOS_FORK_TEST_KEY") {
		t.Fatalf("fork exposed a host key or a parent tool: %q, %q, %v", stdout, stderr, err)
	}
	for _, p := range []string{keyPath, filepath.Join(auth.dir, "openai-plan.json")} {
		if _, ok := child.Read(p); ok {
			t.Fatal("provider credential path appeared in fork")
		}
	}
	if got := QueryWorlds([]*FS{child}, secret); len(got[0]) != 0 {
		t.Fatalf("credential visible in query: %q", got)
	}
}

func BenchmarkWorldForkQuery200(b *testing.B) {
	const siblings = 200
	parent := testShell().fs
	for i := 0; i < 128; i++ {
		data := strings.Repeat("a", 32<<10)
		if i == 127 {
			data += "needle"
		}
		writeWorldFile(b, parent, fmt.Sprintf("/work/tauceti/dirty-%03d", i), data)
	}
	want := []string{"/work/tauceti/dirty-127"}
	worlds := make([]*FS, siblings)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := range worlds {
			worlds[j] = parent.Fork()
		}
		results := QueryWorlds(worlds, "needle")
		if !slices.Equal(results[0], want) || !slices.Equal(results[siblings-1], want) {
			b.Fatal("bad shared query results")
		}
	}
}
