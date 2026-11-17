package main

import (
	"strings"
	"testing"
)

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
