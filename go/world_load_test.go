package main

import (
	"path/filepath"
	"testing"
)

func BenchmarkLoadSwarmWorld(b *testing.B) {
	image := filepath.Join(b.TempDir(), "world.tar.gz")
	if err := buildImage(image, []string{"demo=testdata/swarm/world"}); err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		world, err := LoadWorld(image)
		if err != nil {
			b.Fatal(err)
		}
		if _, ok := world.files["/work/demo/welcome.txt"]; !ok {
			b.Fatal("world image is missing the welcome file")
		}
	}
}
