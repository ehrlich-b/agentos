package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadWorldPreservesFileContents(t *testing.T) {
	source := t.TempDir()
	files := map[string]string{
		"a":            strings.Repeat("aβ", 1000),
		"empty":        "",
		"large":        strings.Repeat("λ", (2<<20)+1),
		"nested/after": "last line\n\n",
		"nested/mid":   strings.Repeat("middle", 500000),
		"nested/tail":  strings.Repeat("tail", 600000),
	}
	for name, contents := range files {
		target := filepath.Join(source, name)
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	image := filepath.Join(t.TempDir(), "world.tar.gz")
	if err := buildImage(image, []string{"project=" + source}); err != nil {
		t.Fatal(err)
	}
	w, err := LoadWorld(image)
	if err != nil {
		t.Fatal(err)
	}
	fs := NewFS(w)
	for name, want := range files {
		got, ok := fs.Read("/work/project/" + name)
		if !ok || got != want {
			t.Errorf("%s: present=%t, got %d bytes, want %d", name, ok, len(got), len(want))
		}
	}
	entries, err := fs.List("/work/project/nested")
	if err != nil || len(entries) != 3 || entries[0].name != "after" || entries[1].name != "mid" || entries[2].name != "tail" {
		t.Fatalf("nested entries: %v, %v", entries, err)
	}
	if err := fs.Write("/work/project/nested/after", "changed"); err != nil {
		t.Fatal(err)
	}
	if got, ok := NewFS(w).Read("/work/project/nested/after"); !ok || got != files["nested/after"] {
		t.Fatalf("base changed: %q, %t", got, ok)
	}
}

func TestOverlaySizeAndDelta(t *testing.T) {
	w := &World{files: map[string]string{}, dirs: map[string][]string{}}
	w.addSystemFiles()
	w.index()
	f := NewFS(w)
	data := strings.Repeat("x", 8<<20)
	for i := 0; i < 10; i++ {
		if e := f.Write("/tmp/a", data); e != nil {
			t.Fatal(e)
		}
	}
	if f.overSize != int64(len(data)) {
		t.Fatal(f.overSize)
	}
	if !f.Remove("/tmp/a") || f.overSize != 0 || len(f.Delta()) != 0 {
		t.Fatal(f.overSize, f.Delta())
	}
	if !f.Remove("/etc/hostname") {
		t.Fatal("remove")
	}
	if v, ok := f.Delta()["/etc/hostname"]; !ok || v != nil {
		t.Fatal(f.Delta())
	}
}

func TestWorldCheckpointIsolation(t *testing.T) {
	w := benchmarkWorld(1, 20)
	f := NewFS(w)
	if err := f.Mkdir("/tmp/checkpoint"); err != nil {
		t.Fatal(err)
	}
	const file = "/tmp/checkpoint/value"
	if err := f.Write(file, "shared"); err != nil {
		t.Fatal(err)
	}
	if !f.Remove("/etc/hostname") {
		t.Fatal("expected to hide a base file")
	}
	f.RemoveTreeEntry("/work/tauceti/dir000")
	checkpoint := f.Checkpoint()
	if err := f.Write(file, "source"); err != nil {
		t.Fatal(err)
	}
	left, right := checkpoint.Fork(), checkpoint.Fork()
	if err := left.Write(file, "left"); err != nil {
		t.Fatal(err)
	}
	if err := left.Mkdir("/work/tauceti/dir000"); err != nil {
		t.Fatal(err)
	}
	if err := left.Write("/etc/hostname", "restored"); err != nil {
		t.Fatal(err)
	}
	for view, want := range map[*FS]string{f: "source", left: "left", right: "shared", checkpoint.Fork(): "shared"} {
		if got, _ := view.Read(file); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
		if view.w != w || !view.IsDir("/tmp/checkpoint") {
			t.Fatal("fork lost the base or a created directory")
		}
		if view != left && (view.Exists("/etc/hostname") || view.IsDir("/work/tauceti/dir000")) {
			t.Fatal("fork lost a deletion marker")
		}
	}
	readOnly := NewFS(w)
	readOnly.readOnly = true
	if err := readOnly.Checkpoint().Fork().Write("/tmp/file", "value"); err == nil {
		t.Fatal("fork of a read-only world accepted a write")
	}
}

func TestWorldForkAtOverlayCap(t *testing.T) {
	w := benchmarkWorld(0, 0)
	t.Run("bytes", func(t *testing.T) {
		f := NewFS(w)
		full := strings.Repeat("x", overlayCap)
		if err := f.Write("/tmp/full", full); err != nil {
			t.Fatal(err)
		}
		fork := f.Checkpoint().Fork()
		if got, ok := fork.Read("/tmp/full"); !ok || len(got) != overlayCap {
			t.Fatal("fork did not inherit the full overlay")
		}
		if err := fork.Write("/tmp/extra", "x"); err == nil {
			t.Fatal("fork exceeded the byte cap")
		}
		if err := fork.Write("/tmp/full", full[1:]); err != nil {
			t.Fatal(err)
		}
		if err := fork.Write("/tmp/extra", "x"); err != nil {
			t.Fatal(err)
		}
		if err := f.Write("/tmp/extra", "x"); err == nil {
			t.Fatal("reclaiming fork space freed space in the source")
		}
	})
	t.Run("entries", func(t *testing.T) {
		f := NewFS(w)
		for i := range overlayEntryCap {
			if err := f.Mkdir(fmt.Sprintf("/tmp/d%d", i)); err != nil {
				t.Fatal(err)
			}
		}
		fork := f.Checkpoint().Fork()
		if !fork.IsDir(fmt.Sprintf("/tmp/d%d", overlayEntryCap-1)) {
			t.Fatal("fork lost an overlay directory")
		}
		if err := fork.Mkdir("/tmp/new"); err == nil {
			t.Fatal("fork exceeded the entry cap with a directory")
		}
		if err := fork.Write("/tmp/new", ""); err == nil {
			t.Fatal("fork exceeded the entry cap with a file")
		}
	})
}
