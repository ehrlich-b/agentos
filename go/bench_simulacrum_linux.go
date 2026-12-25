package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"time"
)

const benchWorldCWD = "/work/tauceti"

type benchProbe struct {
	Files map[string]string
	Cases []struct {
		Command   string
		Directory string
	}
}

type benchCase struct {
	Command string `json:"command"`
	Source  string `json:"source"`
	SHA256  string `json:"sha256,omitempty"`
	Line    int    `json:"line"`
	Call    int    `json:"call,omitempty"`
}

type benchStream struct {
	SHA256 string `json:"sha256"`
	Bytes  int    `json:"bytes"`
	Head   string `json:"head,omitempty"`
}

type benchResult struct {
	Status int         `json:"status"`
	Stdout benchStream `json:"stdout"`
	Stderr benchStream `json:"stderr"`
}

func benchSimulacrum(args []string) error {
	host, err := os.Hostname()
	if err != nil {
		return err
	}
	if host == "forge" || os.Getuid() == 0 || os.Geteuid() == 0 {
		return fmt.Errorf("bench-simulacrum requires a non-root Linux host with namespace tests allowed")
	}
	if len(args) == 1 && args[0] == "--density-worker" {
		return runBenchDensityWorker(os.Stdin, os.Stdout)
	}
	flags := flag.NewFlagSet("bench-simulacrum", flag.ContinueOnError)
	probe := flags.String("probe", "go/testdata/shell-gnu/probe.json", "November 22 probe and fixture")
	transcripts := flags.String("transcripts", "go/testdata/bench-simulacrum/transcripts.jsonl", "transcript command manifest")
	pins := flags.String("tools", "go/testdata/bench-simulacrum/tools.sha256", "SHA-256 pins for the GNU reference tools")
	image := flags.String("world", "", "Tau Ceti world archive")
	imageSHA := flags.String("world-sha256", "", "expected SHA-256 of the world archive")
	out := flags.String("out", "evidence", "directory for BENCH.md and run logs")
	dockerImage := flags.String("docker-image", "", "optional preloaded rootless Docker image ID (sha256:...)")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *image == "" || *imageSHA == "" || flags.NArg() != 0 {
		return fmt.Errorf("bench-simulacrum requires --world and --world-sha256")
	}
	worldSHA, err := benchFileSHA(*image)
	if err != nil {
		return err
	}
	if worldSHA != *imageSHA {
		return fmt.Errorf("world archive SHA-256 is %s, expected %s", worldSHA, *imageSHA)
	}
	var fixture benchProbe
	if err := readBenchJSON(*probe, &fixture); err != nil {
		return err
	}
	cases, err := readBenchCases(*transcripts)
	if err != nil {
		return err
	}
	if len(fixture.Cases) != 94 || len(cases) < 300 {
		return fmt.Errorf("expected 94 probe and at least 300 distinct transcript commands, got %d and %d", len(fixture.Cases), len(cases))
	}
	if err := os.MkdirAll(*out, 0755); err != nil {
		return err
	}
	output, err := filepath.Abs(*out)
	if err != nil {
		return err
	}
	run, err := os.MkdirTemp(output, "bench-run-")
	if err != nil {
		return err
	}
	scratch, err := os.MkdirTemp(output, ".bench-work-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	sandbox, err := newBenchSandbox(*pins, scratch)
	if err != nil {
		return err
	}
	world, err := (worldSpec{Image: *image, CWD: benchWorldCWD}).load()
	if err != nil {
		return err
	}
	sandbox.World = filepath.Join(scratch, "world")
	if err := benchMaterialize(sandbox.World, world, "/work/"); err != nil {
		return err
	}
	digest := map[string]string{"world": worldSHA}
	for label, file := range map[string]string{"probe": *probe, "transcripts": *transcripts, "tool_pins": *pins} {
		digest[label], err = benchFileSHA(file)
		if err != nil {
			return err
		}
	}
	availability, backends, err := probeBenchBackends(ctx, sandbox, *dockerImage)
	if err != nil {
		return err
	}
	cgroup, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return err
	}
	build, _ := debug.ReadBuildInfo()
	metadata := map[string]any{
		"host": host, "uid": os.Getuid(), "inputs_sha256": digest, "world_files": benchWorldFileCount(world),
		"world_bytes": world.bytes, "argv": os.Args, "backends": availability,
		"cgroup": strings.TrimSpace(string(cgroup)), "started_utc": time.Now().UTC(), "build": build,
	}
	if err := writeBenchJSON(filepath.Join(run, "environment.json"), metadata); err != nil {
		return err
	}
	counts, err := runBenchConformance(ctx, run, scratch, fixture, cases, world, backends)
	if err != nil {
		return err
	}
	// Density workers are separate processes, so their RSS excludes the
	// conformance runner and its copy of the world.
	var density []benchDensityRun
	for _, backend := range append([]benchSandbox{{Name: "AgentOS"}}, backends...) {
		for _, n := range []int{64, 256} {
			config := benchDensityConfig{Sandbox: backend, Image: *image, Sessions: n}
			result, err := measureBenchDensity(ctx, run, config)
			if err != nil {
				return fmt.Errorf("%s density (%d sessions): %w", backend.Name, n, err)
			}
			if len(density) != 0 && !slices.Equal(result.Samples[0].OutputHashes, density[0].Samples[0].OutputHashes) {
				return fmt.Errorf("%s density (%d sessions): query output differs from the first run", backend.Name, n)
			}
			density = append(density, result)
		}
	}
	if err := writeBenchReport(output, run, counts, density, availability); err != nil {
		return err
	}
	fmt.Println(filepath.Join(output, "BENCH.md"))
	return nil
}

func readBenchJSON(name string, target any) error {
	data, err := os.ReadFile(name)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, target); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func readBenchCases(name string) ([]benchCase, error) {
	file, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	seen := make(map[string]bool)
	var cases []benchCase
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var entry benchCase
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			return nil, err
		}
		hash, err := hex.DecodeString(entry.SHA256)
		if entry.Command == "" || seen[entry.Command] || entry.Source == "" || entry.Line < 1 || entry.Call < 1 ||
			err != nil || len(hash) != sha256.Size {
			return nil, fmt.Errorf("invalid or duplicate transcript command at manifest row %d", len(cases)+1)
		}
		seen[entry.Command] = true
		cases = append(cases, entry)
	}
	return cases, scanner.Err()
}

func benchFileSHA(name string) (string, error) {
	file, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}

func writeBenchJSON(name string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(name, append(data, '\n'), 0644)
}

func benchWorldFileCount(world *World) int {
	count := 0
	for filename := range world.files {
		if strings.HasPrefix(filename, "/work/") {
			count++
		}
	}
	return count
}

func benchMaterialize(root string, world *World, prefix string) error {
	if err := os.MkdirAll(root, 0755); err != nil {
		return err
	}
	for dir := range world.dirs {
		if rel, ok := strings.CutPrefix(dir, prefix); ok {
			if err := os.MkdirAll(filepath.Join(root, rel), 0755); err != nil {
				return err
			}
		}
	}
	for name, body := range world.files {
		rel, ok := strings.CutPrefix(name, prefix)
		if !ok {
			continue
		}
		dst := filepath.Join(root, rel)
		if err := os.WriteFile(dst, []byte(body), 0644); err != nil {
			return err
		}
		modified := world.modTimes[name]
		if modified.IsZero() {
			modified = epoch
		}
		if err := os.Chtimes(dst, modified, modified); err != nil {
			return err
		}
	}
	return nil
}

func makeBenchProbeWorld(files map[string]string, cwd string) (*World, error) {
	world := &World{cwd: cwd, files: make(map[string]string), modTimes: make(map[string]time.Time)}
	for name, body := range files {
		if !filepath.IsLocal(name) || path.Clean(name) != name || name == "." {
			return nil, fmt.Errorf("unsafe probe fixture path %q", name)
		}
		p := path.Join(cwd, name)
		world.files[p], world.modTimes[p] = body, epoch
	}
	world.addSystemFiles()
	world.index()
	return world, nil
}

type benchScore struct {
	Exact         int
	HonestRefusal int
	SilentWrong   int
}

func (s *benchScore) add(got, reference benchResult) string {
	same := func(a, b benchStream) bool { return a.SHA256 == b.SHA256 && a.Bytes == b.Bytes }
	switch {
	case got.Status == reference.Status && same(got.Stdout, reference.Stdout) && same(got.Stderr, reference.Stderr):
		s.Exact++
		return "exact"
	case got.Status != 0:
		s.HonestRefusal++
		return "honest-refusal"
	default:
		s.SilentWrong++
		return "silent-wrong"
	}
}

func summarizeBenchOutput(output string) benchStream {
	return benchStream{
		SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(output))),
		Bytes:  len(output),
		Head:   output[:min(len(output), 160)],
	}
}

type benchConformanceRow struct {
	Corpus  string                 `json:"corpus"`
	Case    benchCase              `json:"case"`
	Results map[string]benchResult `json:"results"`
	Scores  map[string]string      `json:"scores"`
}

func runBenchConformance(ctx context.Context, run, scratch string, probe benchProbe, cases []benchCase, world *World, backends []benchSandbox) (map[string]map[string]*benchScore, error) {
	file, err := os.Create(filepath.Join(run, "conformance.jsonl"))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	encoder := json.NewEncoder(file)
	scores := make(map[string]map[string]*benchScore)
	for _, corpus := range []string{"Nov 22 probe", "Agent transcripts"} {
		scores[corpus] = map[string]*benchScore{"AgentOS": {}}
		for _, backend := range backends {
			scores[corpus][backend.Name] = &benchScore{}
		}
	}
	replay := func(corpus string, entry benchCase, base *World, fixture string) error {
		timeout, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		stdout, stderr, shellErr := NewShell(NewFS(base)).Run(timeout, entry.Command)
		if timeout.Err() != nil {
			return fmt.Errorf("%s row %d: %w", corpus, entry.Line, timeout.Err())
		}
		row := benchConformanceRow{
			Corpus: corpus, Case: entry, Results: map[string]benchResult{
				"AgentOS": {shellExitStatus(shellErr), summarizeBenchOutput(stdout), summarizeBenchOutput(stderr)},
			},
			Scores: make(map[string]string),
		}
		for _, backend := range backends {
			result, err := backend.conformance(timeout, base.cwd, fixture, entry.Command)
			if err != nil {
				return fmt.Errorf("%s row %d (%s): %w", corpus, entry.Line, backend.Name, err)
			}
			row.Results[backend.Name] = result
		}
		reference := row.Results["bwrap"]
		for name, result := range row.Results {
			row.Scores[name] = scores[corpus][name].add(result, reference)
		}
		return encoder.Encode(row)
	}
	for i, entry := range probe.Cases {
		directory := entry.Directory
		if directory == "" {
			directory = "fx"
		}
		if !filepath.IsLocal(directory) || directory == "." || path.Clean(directory) != directory {
			return nil, fmt.Errorf("unsafe probe directory %q", directory)
		}
		base, err := makeBenchProbeWorld(probe.Files, "/work/"+directory)
		if err != nil {
			return nil, err
		}
		fixture := filepath.Join(scratch, "fixture")
		if i == 0 {
			if err := benchMaterialize(fixture, base, base.cwd+"/"); err != nil {
				return nil, err
			}
		}
		if err := replay("Nov 22 probe", benchCase{Command: entry.Command, Source: "probe.json", Line: i + 1}, base, fixture); err != nil {
			return nil, err
		}
	}
	for _, entry := range cases {
		if err := replay("Agent transcripts", entry, world, ""); err != nil {
			return nil, err
		}
	}
	return scores, file.Close()
}

func writeBenchReport(output, run string, scores map[string]map[string]*benchScore, density []benchDensityRun, availability map[string]string) error {
	logLink := func(name string) string {
		return fmt.Sprintf("[%s](%s/%s)", name, filepath.Base(run), name)
	}
	var md strings.Builder
	fmt.Fprint(&md, "# AgentOS Simulacrum benchmark\n\n")
	fmt.Fprintf(&md, "Host, input hashes, world size, and invocation are in %s.\n\n", logLink("environment.json"))
	fmt.Fprint(&md, "## Conformance\n\n")
	fmt.Fprintf(&md, "The oracle is pinned GNU Bash and coreutils in Bubblewrap. Exact means identical stdout, stderr, and status. A nonzero mismatch is an honest refusal or visible error. A zero-status mismatch is silent wrong. The target is zero silent wrong answers. Each command starts with a fresh session. %s\n\n", logLink("conformance.jsonl"))
	fmt.Fprintln(&md, "| Corpus | Backend | Exact | Honest refusal | Silent wrong |")
	fmt.Fprintln(&md, "| --- | --- | ---: | ---: | ---: |")
	for _, corpus := range []string{"Nov 22 probe", "Agent transcripts"} {
		for _, backend := range slices.Sorted(maps.Keys(scores[corpus])) {
			score := scores[corpus][backend]
			fmt.Fprintf(&md, "| %s | %s | %d | %d | %d |\n", corpus, backend, score.Exact, score.HonestRefusal, score.SilentWrong)
		}
	}
	fmt.Fprint(&md, "\nBubblewrap supplies the GNU oracle, so its conformance row matches by construction. The transcript sample contains unique read-only calls replayed on the pinned base archive without their original session mutations. The probe starts from its own fixture in a fresh tmpfs. Privilege escalation, package installers, and networking are unavailable inside the reference.\n\n")
	fmt.Fprint(&md, "## Density and fork plus query cost\n\n")
	fmt.Fprint(&md, "Sessions open together and reach a barrier before timed queries. They reuse their session for the same ordered commands. Fork plus query adds startup and first-query elapsed time and excludes the barrier wait. RSS is the peak sampled sum of the worker and sandbox process trees, including shared mappings in each process and excluding filesystem cache. CPU time includes the worker and reaped descendants. For Docker-backed runs this excludes the detached container runtime. No price assumptions are applied.\n\n")
	fmt.Fprintln(&md, "| Backend | Sessions | Peak RSS MiB | Command p50 / p99 ms | Fork + first query p50 / p99 ms | Worker wall s | Worker CPU s | Log |")
	fmt.Fprintln(&md, "| --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |")
	for _, result := range density {
		fmt.Fprintf(&md, "| %s | %d | %.2f | %.3f / %.3f | %.3f / %.3f | %.3f | %.3f | %s |\n",
			result.Backend, result.Sessions, float64(result.PeakRSS)/(1<<20), benchMS(result.CommandP50), benchMS(result.CommandP99),
			benchMS(result.ForkQueryP50), benchMS(result.ForkQueryP99), result.Wall.Seconds(), result.CPU.Seconds(), logLink(result.Log))
	}
	fmt.Fprint(&md, "\n## Baselines\n\n")
	for _, name := range []string{"bwrap", "Docker", "gVisor", "Firecracker"} {
		fmt.Fprintf(&md, "- **%s** %s\n", name, strings.ReplaceAll(availability[name], "\n", " "))
	}
	temp, err := os.CreateTemp(output, ".BENCH-")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, writeErr := io.WriteString(temp, md.String())
	if err := errors.Join(writeErr, temp.Close()); err != nil {
		return err
	}
	return os.Rename(temp.Name(), filepath.Join(output, "BENCH.md"))
}

func benchMS(duration time.Duration) float64 { return float64(duration) / float64(time.Millisecond) }

func benchExecStatus(err error) (int, error) {
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0, nil
	case errors.As(err, &exit) && exit.ExitCode() >= 0:
		return exit.ExitCode(), nil
	default:
		return 0, err
	}
}
