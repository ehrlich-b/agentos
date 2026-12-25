package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const benchRSSInterval = 20 * time.Millisecond

var benchQueries = []string{
	"head -n 3 README.md",
	"sed -n '1,4p' TauCeti.lean",
	"grep -n '^import ' TauCeti.lean | head -n 3",
	"printf '%s\\n' agentos > /tmp/session-marker; cat /tmp/session-marker",
}

type benchDensityConfig struct {
	Sandbox  benchSandbox
	Image    string
	Sessions int
	PIDFile  string
}

type benchSessionSample struct {
	Fork         time.Duration   `json:"fork_ns"`
	Query        []time.Duration `json:"query_ns"`
	OutputHashes []string        `json:"output_sha256"`
}

type benchDensityRun struct {
	Backend      string               `json:"backend"`
	Sessions     int                  `json:"sessions"`
	Commands     []string             `json:"commands"`
	Samples      []benchSessionSample `json:"samples"`
	PeakRSS      uint64               `json:"peak_rss_bytes"`
	RSSInterval  time.Duration        `json:"rss_interval_ns"`
	RSSSamples   []uint64             `json:"rss_samples_bytes"`
	CommandP50   time.Duration        `json:"command_p50_ns"`
	CommandP99   time.Duration        `json:"command_p99_ns"`
	ForkQueryP50 time.Duration        `json:"fork_query_p50_ns"`
	ForkQueryP99 time.Duration        `json:"fork_query_p99_ns"`
	Wall         time.Duration        `json:"wall_ns"`
	CPU          time.Duration        `json:"cpu_ns"`
	CPUIncludes  string               `json:"cpu_includes"`
	Log          string               `json:"-"`
}

func measureBenchDensity(ctx context.Context, run string, config benchDensityConfig) (benchDensityRun, error) {
	self, err := os.Executable()
	if err != nil {
		return benchDensityRun{}, err
	}
	backend := config.Sandbox.Name
	log := fmt.Sprintf("density-%s-%d.json", strings.ToLower(backend), config.Sessions)
	// The container launcher is outside the worker's process tree. The worker
	// publishes session root PIDs once all containers are ready.
	if config.Sandbox.Docker != "" {
		config.PIDFile = filepath.Join(filepath.Dir(config.Sandbox.Bin), log+".pids")
	}
	input, err := json.Marshal(config)
	if err != nil {
		return benchDensityRun{}, err
	}
	cmd := exec.CommandContext(ctx, self, "bench-simulacrum", "--density-worker")
	cmd.Stdin = bytes.NewReader(input)
	var output, diagnostics bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &diagnostics
	start := time.Now()
	if err := cmd.Start(); err != nil {
		return benchDensityRun{}, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	ticker := time.NewTicker(benchRSSInterval)
	defer ticker.Stop()
	var rss []uint64
	for {
		select {
		case <-ticker.C:
			rss = append(rss, benchProcessTreeRSS(cmd.Process.Pid, config.PIDFile))
		case err := <-done:
			wall := time.Since(start)
			if err != nil || diagnostics.Len() != 0 {
				return benchDensityRun{}, fmt.Errorf("worker result %v: %s", err, diagnostics.String())
			}
			if len(rss) == 0 {
				return benchDensityRun{}, fmt.Errorf("missing RSS samples")
			}
			peak := slices.Max(rss)
			result := benchDensityRun{Backend: backend, Sessions: config.Sessions, Commands: benchQueries, PeakRSS: peak,
				RSSInterval: benchRSSInterval, RSSSamples: rss, Wall: wall, Log: log, CPUIncludes: "worker and reaped descendants"}
			if config.Sandbox.Docker != "" {
				result.CPUIncludes = "worker and Docker CLI descendants; excludes the detached container runtime"
			}
			if err := json.Unmarshal(output.Bytes(), &result.Samples); err != nil {
				return benchDensityRun{}, err
			}
			if peak == 0 || len(result.Samples) != config.Sessions {
				return benchDensityRun{}, fmt.Errorf("missing RSS or session samples")
			}
			result.CPU = cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()
			var commands, forkQueries []time.Duration
			for _, session := range result.Samples {
				if len(session.Query) != len(benchQueries) {
					return benchDensityRun{}, fmt.Errorf("incomplete command samples")
				}
				if !slices.Equal(session.OutputHashes, result.Samples[0].OutputHashes) {
					return benchDensityRun{}, fmt.Errorf("sessions returned different outputs")
				}
				commands = append(commands, session.Query...)
				forkQueries = append(forkQueries, session.Fork+session.Query[0])
			}
			slices.Sort(commands)
			slices.Sort(forkQueries)
			result.CommandP50, result.CommandP99 = benchPercentile(commands, 50), benchPercentile(commands, 99)
			result.ForkQueryP50, result.ForkQueryP99 = benchPercentile(forkQueries, 50), benchPercentile(forkQueries, 99)
			return result, writeBenchJSON(filepath.Join(run, log), result)
		}
	}
}

func benchPercentile(sorted []time.Duration, percentile int) time.Duration {
	return sorted[(len(sorted)*percentile+99)/100-1]
}

func benchProcessTreeRSS(pid int, pidFile string) uint64 {
	roots := []int{pid}
	if pidFile != "" {
		if raw, err := os.ReadFile(pidFile); err == nil {
			for _, field := range strings.Fields(string(raw)) {
				if extra, err := strconv.Atoi(field); err == nil {
					roots = append(roots, extra)
				}
			}
		}
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	type process struct {
		children []int
		pages    uint64
	}
	processes := make(map[int]*process)
	for _, entry := range entries {
		id, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		data, err := os.ReadFile("/proc/" + entry.Name() + "/stat")
		if err != nil {
			continue
		}
		fields := strings.Fields(string(data[strings.LastIndexByte(string(data), ')')+1:]))
		if len(fields) <= 21 {
			continue
		}
		parent, err := strconv.Atoi(fields[1])
		if err != nil {
			continue
		}
		pages, _ := strconv.ParseUint(fields[21], 10, 64)
		if processes[id] == nil {
			processes[id] = new(process)
		}
		if processes[parent] == nil {
			processes[parent] = new(process)
		}
		processes[id].pages = pages
		processes[parent].children = append(processes[parent].children, id)
	}
	var pages uint64
	for len(roots) != 0 {
		id := roots[len(roots)-1]
		roots = roots[:len(roots)-1]
		if process := processes[id]; process != nil {
			roots = append(roots, process.children...)
			pages += process.pages
			delete(processes, id)
		}
	}
	return pages * uint64(os.Getpagesize())
}

type benchQuerySession interface {
	run(context.Context, string) (string, error)
	close() error
}

type benchAgentSession struct{ *Shell }

func (s benchAgentSession) run(ctx context.Context, query string) (string, error) {
	stdout, stderr, err := s.Run(ctx, query)
	if err != nil || stderr != "" {
		return "", fmt.Errorf("query failed (status %d): %s", shellExitStatus(err), stderr)
	}
	return stdout, nil
}

func (benchAgentSession) close() error { return nil }

type benchBashSession struct {
	cmd    *exec.Cmd
	input  io.WriteCloser
	output *bufio.Reader
}

const benchStatusMarker = "AGENTOS_BENCH_STATUS="

func openBenchBash(ctx context.Context, sandbox benchSandbox, label string) (*benchBashSession, error) {
	script := `printf 'ready\n'
while IFS= read -r query; do
	eval "$query"
	printf 'AGENTOS_BENCH_STATUS=%d\n' "$?"
done`
	cmd := sandbox.command(ctx, benchWorldCWD, "", label, "-c", script)
	input, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		input.Close()
		return nil, err
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	session := &benchBashSession{cmd, input, bufio.NewReader(output)}
	ready, err := session.output.ReadString('\n')
	if err != nil || ready != "ready\n" {
		return nil, errors.Join(fmt.Errorf("sandbox handshake: %q: %v", ready, err), session.close())
	}
	return session, nil
}

func (s *benchBashSession) run(_ context.Context, query string) (string, error) {
	if _, err := fmt.Fprintln(s.input, query); err != nil {
		return "", err
	}
	var output strings.Builder
	for {
		line, err := s.output.ReadString('\n')
		if err != nil {
			return "", err
		}
		if status, ok := strings.CutPrefix(line, benchStatusMarker); ok {
			if status != "0\n" {
				return "", fmt.Errorf("query exited %s", strings.TrimSpace(status))
			}
			return output.String(), nil
		}
		output.WriteString(line)
	}
}

func (s *benchBashSession) close() error {
	return errors.Join(s.input.Close(), s.cmd.Wait())
}

func runBenchDensityWorker(input io.Reader, output io.Writer) error {
	var config benchDensityConfig
	if err := json.NewDecoder(input).Decode(&config); err != nil {
		return err
	}
	if config.Sessions != 64 && config.Sessions != 256 {
		return fmt.Errorf("unsupported session count %d", config.Sessions)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	startSession := func() (benchQuerySession, error) {
		return openBenchBash(ctx, config.Sandbox, fmt.Sprintf("density-%d", os.Getpid()))
	}
	if config.Sandbox.Name == "AgentOS" {
		world, err := (worldSpec{Image: config.Image, CWD: benchWorldCWD}).load()
		if err != nil {
			return err
		}
		startSession = func() (benchQuerySession, error) {
			return benchAgentSession{NewShell(NewFS(world))}, nil
		}
	}
	start := make(chan struct{})
	release := make(chan struct{})
	var ready, done sync.WaitGroup
	ready.Add(config.Sessions)
	done.Add(config.Sessions)
	samples := make([]benchSessionSample, config.Sessions)
	failures := make([]error, config.Sessions)
	for i := range samples {
		go func() {
			defer done.Done()
			<-start
			forkStart := time.Now()
			session, err := startSession()
			samples[i].Fork = time.Since(forkStart)
			ready.Done()
			if err != nil {
				failures[i] = err
				return
			}
			defer func() { failures[i] = errors.Join(failures[i], session.close()) }()
			<-release
			for _, command := range benchQueries {
				queryStart := time.Now()
				output, err := session.run(ctx, command)
				samples[i].Query = append(samples[i].Query, time.Since(queryStart))
				if err != nil {
					failures[i] = fmt.Errorf("%q: %w", command, err)
					return
				}
				samples[i].OutputHashes = append(samples[i].OutputHashes, summarizeBenchOutput(output).SHA256)
			}
		}()
	}
	close(start)
	ready.Wait()
	var pidErr error
	if config.Sandbox.Docker != "" {
		pidErr = writeBenchContainerPIDs(ctx, config)
	}
	// Give the external RSS sampler time to see the fully resident sessions.
	time.Sleep(3 * benchRSSInterval)
	close(release)
	done.Wait()
	if err := errors.Join(errors.Join(failures...), pidErr); err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(samples)
}

func writeBenchContainerPIDs(ctx context.Context, config benchDensityConfig) error {
	s := config.Sandbox
	label := fmt.Sprintf("label=agentos.bench=density-%d", os.Getpid())
	output, err := dockerBenchOutput(ctx, s.Docker, s.Socket, "ps", "--quiet", "--filter", label)
	if err != nil {
		return fmt.Errorf("list benchmark containers: %w: %s", err, output)
	}
	ids := strings.Fields(output)
	if len(ids) != config.Sessions {
		return fmt.Errorf("found %d benchmark containers, want %d", len(ids), config.Sessions)
	}
	output, err = dockerBenchOutput(ctx, s.Docker, s.Socket, append([]string{"inspect", "--format", "{{.State.Pid}}"}, ids...)...)
	if err != nil || len(strings.Fields(output)) != config.Sessions {
		return fmt.Errorf("inspect benchmark container PIDs: %v: %s", err, output)
	}
	for _, field := range strings.Fields(output) {
		pid, err := strconv.Atoi(field)
		if err != nil || pid < 1 {
			return fmt.Errorf("invalid container PID %q", field)
		}
		if _, err := os.Stat(fmt.Sprintf("/proc/%d/stat", pid)); err != nil {
			return fmt.Errorf("container PID %d is not visible to the RSS sampler: %w", pid, err)
		}
	}
	return os.WriteFile(config.PIDFile, []byte(output), 0600)
}
