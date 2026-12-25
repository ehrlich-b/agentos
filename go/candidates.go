package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

func (r *runState) writeUnchecked(t task, attempt, turn int, file, region, summary string) error {
	dir := filepath.Join(r.opts.out, "unchecked", t.ID, digest(file))
	if e := os.MkdirAll(dir, 0700); e != nil {
		return e
	}
	meta, _ := json.MarshalIndent(map[string]any{"attempt": attempt, "turns": turn, "status": "unchecked", "sha": digest(file), "summary": summary}, "", "  ")
	for n, b := range map[string][]byte{"file.lean": []byte(file), "decl.lean": []byte(region), "meta.json": append(meta, '\n')} {
		if e := writeAtomic(filepath.Join(dir, n), b); e != nil {
			return e
		}
	}
	return nil
}

type candidate struct {
	meta     candidateMeta
	file     string
	priority int
	verdict  string
}

func candidateList(dir string) ([]candidate, error) {
	names, e := filepath.Glob(filepath.Join(dir, "candidates", "*", "*.json"))
	if e != nil {
		return nil, e
	}
	var list []candidate
	for _, name := range names {
		b, e := os.ReadFile(name)
		if e != nil {
			return nil, e
		}
		var m candidateMeta
		if e = json.Unmarshal(b, &m); e != nil {
			return nil, e
		}
		if filepath.Base(filepath.Dir(name)) != m.Task.ID || m.SHA != strings.TrimSuffix(filepath.Base(name), ".json") || len(m.SHA) != 64 {
			return nil, fmt.Errorf("invalid candidate metadata %s", name)
		}
		file, e := os.ReadFile(strings.TrimSuffix(name, ".json") + ".lean")
		if e != nil {
			return nil, e
		}
		if digest(string(file)) != m.SHA {
			return nil, fmt.Errorf("candidate hash mismatch %s", name)
		}
		if _, _, e = validateProof(m.Task.File, string(file), m.Task.Decl); e != nil {
			return nil, fmt.Errorf("invalid candidate %s: %w", name, e)
		}
		_, region, _ := validateProof(m.Task.File, string(file), m.Task.Decl)
		start, end, _ := proofRegion(m.Task.File, m.Task.Decl)
		if string(file) != m.Task.File[:start]+region+m.Task.File[end:] {
			return nil, fmt.Errorf("candidate changes file outside target declaration: %s", name)
		}
		c := candidate{meta: m, file: string(file), priority: 2, verdict: "unknown"}
		for _, occurrence := range m.Occurrences {
			if occurrence.Final {
				if c.priority != 0 {
					c.verdict = "unknown"
				}
				c.priority = 0
				if occurrence.Verdict == "likely-ok" || occurrence.Verdict == "likely-error" {
					c.verdict = occurrence.Verdict
				}
			} else if c.priority != 0 {
				if occurrence.Verdict == "likely-ok" {
					c.priority, c.verdict = 1, "likely-ok"
				} else if occurrence.Verdict == "likely-error" && c.priority == 2 {
					c.verdict = "likely-error"
				}
			}
		}
		list = append(list, c)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].priority != list[j].priority {
			return list[i].priority < list[j].priority
		}
		if list[i].meta.Task.ID != list[j].meta.Task.ID {
			return list[i].meta.Task.ID < list[j].meta.Task.ID
		}
		return list[i].meta.SHA < list[j].meta.SHA
	})
	return list, nil
}
func checkCandidates(ctx context.Context, dir, leanURL, secret string, slots int, client *http.Client, w io.Writer, registries ...*metricsRegistry) error {
	list, err := candidateList(dir)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		return fmt.Errorf("no candidates")
	}
	if slots < 1 {
		return fmt.Errorf("slots must be positive")
	}
	resultDir := filepath.Join(dir, "candidate-checks")
	if err = os.MkdirAll(resultDir, 0700); err != nil {
		return err
	}
	r := &runState{opts: runOptions{leanURL: leanURL, nodeHTTP: client}, nodeSecret: secret, checks: map[string]*checkWait{}}
	if len(registries) > 0 {
		r.metrics = registries[0]
	}
	type group struct {
		items []candidate
		key   string
	}
	var groups []group
	indices := map[string]int{}
	for _, c := range list {
		key := digest(verdictVersion + "\x00" + c.file + "\x00" + c.meta.Task.Decl)
		if i, ok := indices[key]; ok {
			groups[i].items = append(groups[i].items, c)
		} else {
			indices[key] = len(groups)
			groups = append(groups, group{[]candidate{c}, key})
		}
	}
	type result struct {
		check checkResult
		err   error
	}
	results := make([]result, len(groups))
	jobs := make(chan int)
	var wg sync.WaitGroup
	for n := 0; n < slots; n++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				g := groups[i]
				file := filepath.Join(resultDir, g.key+".json")
				b, e := os.ReadFile(file)
				if e == nil {
					e = json.Unmarshal(b, &results[i].check)
					if e == nil && cacheableVerdict(results[i].check) {
						continue
					}
				} else if !os.IsNotExist(e) {
					results[i].err = e
					continue
				}
				c := g.items[0]
				text, _, e := validateProof(c.meta.Task.File, c.file, c.meta.Task.Decl)
				if e == nil {
					started := time.Now()
					results[i].check, e = r.check(ctx, text, c.meta.Task.Decl)
					outcome := results[i].check.Outcome
					if e != nil {
						outcome = "error"
					}
					r.metrics.add("agentos_lean_checks_total", 1, "outcome", outcome)
					r.metrics.observe("agentos_check_seconds", time.Since(started).Seconds(), "endpoint", "check")
				}
				if e == nil && cacheableVerdict(results[i].check) {
					b, e = json.MarshalIndent(results[i].check, "", "  ")
					if e == nil {
						e = writeAtomic(file, append(b, '\n'))
					}
				}
				if e == nil && !cacheableVerdict(results[i].check) {
					e = fmt.Errorf("non-final node outcome %q", results[i].check.Outcome)
				}
				results[i].err = e
			}
		}()
	}
	for i := range groups {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	table := map[string]map[string]int{}
	var failures []string
	won := map[string]bool{}
	for i, g := range groups {
		res := results[i]
		if res.err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", g.key, res.err))
		}
		v := "pending"
		if res.err == nil {
			v = "rejected"
			if res.check.Accepted {
				v = "accepted"
			}
		}
		// A shared candidate is checked and counted once, using its highest-priority occurrence.
		verdict := g.items[0].verdict
		if table[verdict] == nil {
			table[verdict] = map[string]int{}
		}
		table[verdict][v]++
		for _, c := range g.items {
			if v == "accepted" && !won[c.meta.Task.ID] {
				t := c.meta.Task
				_, region, e := validateProof(t.File, c.file, t.Decl)
				if e == nil {
					d := filepath.Join(dir, "packets", t.ID)
					metaBytes, readErr := os.ReadFile(filepath.Join(d, "meta.json"))
					var existing struct {
						Verdict string `json:"verdict"`
					}
					if readErr == nil && json.Unmarshal(metaBytes, &existing) == nil && existing.Verdict == "kernel_checked" {
						failures = append(failures, fmt.Sprintf("%s: packet already kernel_checked", t.ID))
						won[t.ID] = true
						continue
					}
					e = os.MkdirAll(d, 0700)
					if e == nil {
						summary := ""
						for _, occurrence := range c.meta.Occurrences {
							if occurrence.Final {
								summary = occurrence.Summary
							}
						}
						meta, _ := json.MarshalIndent(map[string]any{"candidate_sha": c.meta.SHA, "source": "check-candidates", "summary": summary}, "", "  ")
						check, _ := json.MarshalIndent(res.check, "", "  ")
						for n, b := range map[string][]byte{"file.lean": []byte(c.file), "decl.lean": []byte(region), "check.json": append(check, '\n'), "meta.json": append(meta, '\n')} {
							if e = writeAtomic(filepath.Join(d, n), b); e != nil {
								break
							}
						}
					}
				}
				if e != nil {
					failures = append(failures, e.Error())
				} else {
					won[t.ID] = true
				}
			}
		}
	}
	fmt.Fprintln(w, "Reviewer verdict  Lean accepted  Lean rejected  Pending")
	for _, v := range []string{"likely-ok", "likely-error", "unknown"} {
		fmt.Fprintf(w, "%-17s %13d %14d %8d\n", v, table[v]["accepted"], table[v]["rejected"], table[v]["pending"])
	}
	if len(failures) > 0 {
		return fmt.Errorf("candidate checks incomplete: %s", strings.Join(failures, "; "))
	}
	return nil
}
func checkCandidatesCommand(args []string, w io.Writer) error {
	f := flag.NewFlagSet("check-candidates", flag.ContinueOnError)
	dir := f.String("run", "", "run directory")
	endpoint := f.String("lean-url", "http://127.0.0.1:18471", "Lean node URL")
	secretFile := f.String("node-secret-file", "", "node secret file")
	slots := f.Int("slots", 1, "maximum concurrent node checks (set to node slots)")
	metricsAddr := f.String("metrics-addr", "", "loopback metrics HOST:PORT (default off)")
	if e := f.Parse(args); e != nil {
		return e
	}
	if *dir == "" || *secretFile == "" || f.NArg() != 0 {
		return fmt.Errorf("check-candidates requires --run and --node-secret-file")
	}
	u, e := url.Parse(*endpoint)
	if e != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.User != nil {
		return fmt.Errorf("Lean node URL must be http://127.0.0.1 on a trusted tunnel")
	}
	b, e := os.ReadFile(*secretFile)
	if e != nil {
		return e
	}
	secret := strings.TrimSpace(string(b))
	if len(secret) < 32 {
		return fmt.Errorf("node secret must be at least 32 bytes")
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	client := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	m := initMetrics()
	m.collect = m.process
	closeMetrics, err := startMetrics(*metricsAddr, m)
	if err != nil {
		return err
	}
	defer closeMetrics()
	return checkCandidates(context.Background(), *dir, *endpoint, secret, *slots, client, w, m)
}
