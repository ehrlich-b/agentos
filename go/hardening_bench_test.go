package main

import (
	"context"
	"flag"
	"fmt"
	"strings"
	"testing"
)

func benchmarkWorld(files, size int) *World {
	w := &World{files: map[string]string{}, dirs: map[string][]string{}}
	contents := strings.Repeat("example Lean text\n", size/18)
	for i := 0; i < files; i++ {
		w.files[fmt.Sprintf("/work/tauceti/dir%03d/f%05d.lean", i/100, i)] = contents
	}
	w.addSystemFiles()
	w.index()
	return w
}
func BenchmarkShellCat20K(b *testing.B) {
	w := benchmarkWorld(1, 20<<10)
	s := NewShell(NewFS(w))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := s.runForTool(context.Background(), "cat dir000/f00000.lean"); err != nil {
			b.Fatal(err)
		}
	}
}
func BenchmarkSearchLiteralFixture(b *testing.B) {
	w := benchmarkWorld(1000, 20<<10)
	s := NewShell(NewFS(w))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = s.runForTool(context.Background(), "rg -F absent .")
	}
}
func BenchmarkEdit20K(b *testing.B) {
	w := benchmarkWorld(1, 20<<10)
	p := "/work/tauceti/dir000/f00000.lean"
	w.files[p] = strings.Repeat("x", 20<<10) + "first-marker"
	f := NewFS(w)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		v, _ := f.Read(p)
		old, newText := "first-marker", "other-marker"
		if i%2 != 0 {
			old, newText = newText, old
		}
		if strings.Count(v, old) != 1 {
			b.Fatal("bad fixture")
		}
		if err := f.Write(p, strings.Replace(v, old, newText, 1)); err != nil {
			b.Fatal(err)
		}
	}
}

var benchmarkFS *FS
var benchmarkCheckpoint *WorldCheckpoint
var benchmarkImage = flag.String("world-image", "", "world archive for BenchmarkWorldFork")

func BenchmarkWorldFork(b *testing.B) {
	var w *World
	if *benchmarkImage == "" {
		w = benchmarkWorld(1000, 100)
	} else {
		var err error
		w, err = LoadWorld(*benchmarkImage)
		if err != nil {
			b.Fatal(err)
		}
	}
	b.Logf("base image: %d files, %d bytes", len(w.files), w.bytes)
	for _, entries := range []int{0, 128} {
		f := NewFS(w)
		const size = 4096
		data := strings.Repeat("x", size)
		for i := 0; i < entries; i++ {
			if err := f.Write(fmt.Sprintf("/tmp/entry-%d", i), data); err != nil {
				b.Fatal(err)
			}
		}
		checkpoint := f.Checkpoint()
		b.Run(fmt.Sprintf("Checkpoint/%d", entries), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				benchmarkCheckpoint = f.Checkpoint()
			}
		})
		b.Run(fmt.Sprintf("Fork/%d", entries), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				benchmarkFS = checkpoint.Fork()
			}
		})
	}
}
