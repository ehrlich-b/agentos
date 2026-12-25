package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func densityImage(t testing.TB) string {
	t.Helper()
	image := os.Getenv("AGENTOS_DENSITY_IMAGE")
	if image == "" {
		t.Skip("set AGENTOS_DENSITY_IMAGE to the world archive")
	}
	return image
}

func BenchmarkDensityBaseLoad(b *testing.B) {
	image := densityImage(b)
	var resident, liveHeap uint64
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		runtime.GC()
		b.StartTimer()
		w, err := LoadWorld(image)
		b.StopTimer()
		if err != nil {
			b.Fatal(err)
		}
		resident += densityResidentBytes()
		runtime.GC()
		var memory runtime.MemStats
		runtime.ReadMemStats(&memory)
		liveHeap += memory.HeapAlloc
		b.ReportMetric(float64(w.bytes), "image-B")
		runtime.KeepAlive(w)
	}
	b.ReportAllocs()
	if resident != 0 {
		b.ReportMetric(float64(resident)/float64(b.N), "resident-B")
	}
	b.ReportMetric(float64(liveHeap)/float64(b.N), "live-heap-B")
}

var densityShell *Shell

func BenchmarkDensityWorldFork(b *testing.B) {
	w, err := LoadWorld(densityImage(b))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		densityShell = NewShell(NewFS(w))
	}
}

func BenchmarkDensityFullImageGrep(b *testing.B) {
	w, err := LoadWorld(densityImage(b))
	if err != nil {
		b.Fatal(err)
	}
	sh := NewShell(NewFS(w))
	args := []string{"-rFc", "theorem", "/work"}
	hash := sha256.New()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		hash.Reset()
		// The trusted benchmark scans the entire archive. Interactive grep
		// still uses its normal file, byte, and concurrency limits.
		if status := sh.grep(context.Background(), "grep", args, strings.NewReader(""), hash, io.Discard, "/", math.MaxInt, math.MaxInt); status != 0 {
			b.Fatalf("full-image grep returned %d", status)
		}
	}
	b.StopTimer()
	b.Logf("grep output sha256=%x", hash.Sum(nil))
}

func TestDensitySoak(t *testing.T) {
	image := densityImage(t)
	const worlds = 1000
	dir := t.TempDir()
	tasks := filepath.Join(dir, "tasks.jsonl")
	var rows strings.Builder
	encoder := json.NewEncoder(&rows)
	for i := 0; i < worlds; i++ {
		if err := encoder.Encode(task{
			taskInput: taskInput{proofTaskInput: proofTaskInput{ID: fmt.Sprintf("read-%04d", i)}, Prompt: "Read the project introduction and return a summary.",
				Inline: []string{"tauceti/README.md"}, Schema: json.RawMessage(summarySchema)},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(tasks, []byte(rows.String()), 0600); err != nil {
		t.Fatal(err)
	}
	spec := RunSpec{
		Version: 1, Name: "density", World: worldSpec{Image: image, Access: "read_only"},
		Tasks:     tasksSpec{File: tasks, Profile: "prompt", Attempts: 1, MaxTurns: 1},
		Prompt:    &promptSpec{InlineMax: 256, InlineOverflow: "truncate_tail"},
		Pool:      poolSpec{Affinity: "attempt", Lanes: worlds},
		Backends:  []backendSpec{testSpecBackend("fake", "flat", worlds)},
		Verifiers: []verifierSpec{{Name: "schema", Type: "schema", SchemaSource: "task", When: "inline", OnReject: "fail"}},
	}
	options := spec.options()
	options.specRun = &specRun{spec: spec}
	options.out = filepath.Join(dir, "out")
	api := specReadAPI()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	var started time.Time
	var first time.Duration
	var concurrentRSS uint64
	var arrivals atomic.Int32
	release := make(chan struct{})
	options.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch arrivals.Add(1) {
		case 1:
			first = time.Since(started)
		case worlds:
			concurrentRSS = densityResidentBytes()
			close(release)
		}
		// All worlds have to reach their first model call before one can finish.
		select {
		case <-release:
			serveBackendFake(api, w, r)
		case <-r.Context().Done():
			http.Error(w, r.Context().Err().Error(), http.StatusGatewayTimeout)
		}
	})}}
	started = time.Now()
	if err := runCommand(ctx, options); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(started)
	answers, err := readAnswers(options.out, false)
	if err != nil {
		t.Fatal(err)
	}
	requests := api.snapshot().Requests
	if len(answers) != worlds || arrivals.Load() != worlds || requests != worlds {
		t.Fatalf("answers=%d arrivals=%d fake_requests=%d, want %d each", len(answers), arrivals.Load(), requests, worlds)
	}
	t.Logf("worlds=%d accepted=%d fake_requests=%d first_request_ms=%.3f elapsed_ms=%.3f concurrent_resident_B=%d peak_resident_B=%d",
		worlds, len(answers), requests, float64(first)/float64(time.Millisecond), float64(elapsed)/float64(time.Millisecond), concurrentRSS, densityPeakRSS())
}

func densityResidentBytes() uint64 {
	// statm uses approximate RSS counters on Linux. Read the page-table
	// total for the benchmark's before-and-after comparison.
	if rss := densityProcBytes("/proc/self/smaps_rollup", "Rss:"); rss != 0 {
		return rss
	}
	rss, _ := residentBytes()
	return rss
}

func densityPeakRSS() uint64 {
	return densityProcBytes("/proc/self/status", "VmHWM:")
}

func densityProcBytes(file, field string) uint64 {
	data, err := os.ReadFile(file)
	if err != nil {
		return 0
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if strings.HasPrefix(line, field) {
			fields := strings.Fields(line)
			if len(fields) == 3 && fields[2] == "kB" {
				n, _ := strconv.ParseUint(fields[1], 10, 64)
				return n * 1024
			}
		}
	}
	return 0
}
