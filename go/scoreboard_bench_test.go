package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

func BenchmarkScoreboardFullImageRG(b *testing.B) {
	const files, size, lanes = 10_000, 510 << 20, 16
	const needle = "scoreboard.literal[match]"
	world := &World{files: make(map[string]string, files), dirs: make(map[string][]string)}
	line := "-- deterministic Lean source padding\n"
	padding := strings.Repeat(line, (size/files+1)/len(line)+1)
	var match string
	for i := 0; i < files; i++ {
		name := fmt.Sprintf("dir%03d/file%05d.lean", i/100, i)
		head := "-- " + name + "\n"
		if i == files-1 {
			match = name
			head += "-- " + needle + "\n"
		}
		length := size / files
		if i < size%files {
			length++
		}
		contents := head + padding[:length-len(head)-1] + "\n"
		world.files["/work/tauceti/"+name] = contents
		world.bytes += int64(len(contents))
	}
	if world.bytes != size || len(world.files) != files {
		b.Fatal("invalid full-image fixture")
	}
	world.addSystemFiles()
	world.index()

	type sample struct {
		elapsed time.Duration
		failure string
	}
	var elapsed []time.Duration
	failures := map[string]int{}
	for b.Loop() {
		var ready sync.WaitGroup
		ready.Add(lanes)
		start := make(chan struct{})
		samples := make(chan sample, lanes)
		for range lanes {
			go func() {
				shell := NewShell(NewFS(world))
				ready.Done()
				<-start
				before := time.Now()
				output, err := shell.runForTool(context.Background(), "rg -F -l -- '"+needle+"' .")
				result := sample{elapsed: time.Since(before)}
				switch {
				case err == nil && strings.TrimSpace(output) == match:
				case err != nil && strings.Contains(output, "scan limit exceeded"):
					result.failure = "cap"
				case err != nil && strings.Contains(output, "search busy"):
					result.failure = "busy"
				default:
					result.failure = "unexpected"
				}
				samples <- result
			}()
		}
		ready.Wait()
		close(start)
		for range lanes {
			result := <-samples
			elapsed = append(elapsed, result.elapsed)
			if result.failure != "" {
				failures[result.failure]++
			}
		}
	}
	sort.Slice(elapsed, func(i, j int) bool { return elapsed[i] < elapsed[j] })
	p95 := float64(elapsed[(95*len(elapsed)+99)/100-1]) / float64(time.Millisecond)
	result := struct {
		Bytes    int            `json:"bytes"`
		Files    int            `json:"files"`
		Lanes    int            `json:"lanes"`
		Samples  int            `json:"samples"`
		P95MS    float64        `json:"p95_ms"`
		Failures map[string]int `json:"failures"`
	}{size, files, lanes, len(elapsed), p95, failures}
	data, err := json.Marshal(result)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportMetric(p95, "p95-ms")
	b.Logf("scoreboard search %s", data)
}
