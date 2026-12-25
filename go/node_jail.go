package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const leanOutputLimit = 1 << 20
const defaultLeanASBytes uint64 = 34359738368

// A search has a smaller independent output budget than a proof check.
type leanOutputLimitKey struct{}

type leanJailConfig struct {
	base, env, elan string
	extra           []string
	timeout         time.Duration
	asBytes         uint64
	niceAdjustment  int
}

func jailPath(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("path must be absolute: %q", path)
	}
	p, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	p, err = filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}
	if p == "/" {
		return "", fmt.Errorf("refusing to mount host root")
	}
	return p, nil
}

func newLeanJailConfig(base, env, elan string, extra []string, timeout string) (leanJailConfig, error) {
	var c leanJailConfig
	var err error
	c.asBytes = defaultLeanASBytes
	c.niceAdjustment = 10
	if value := os.Getenv("AGENTOS_LEAN_AS_BYTES"); value != "" {
		c.asBytes, err = strconv.ParseUint(value, 10, 64)
		if err != nil {
			return c, fmt.Errorf("invalid AGENTOS_LEAN_AS_BYTES %q: %w", value, err)
		}
	}
	if c.base, err = jailPath(base); err != nil {
		return c, fmt.Errorf("project base: %w", err)
	}
	if c.env, err = jailPath(env); err != nil {
		return c, fmt.Errorf("environment file: %w", err)
	}
	if c.elan, err = jailPath(elan); err != nil {
		return c, fmt.Errorf("ELAN_HOME: %w", err)
	}
	for _, path := range extra {
		p, err := jailPath(path)
		if err != nil {
			return c, fmt.Errorf("extra read-only path: %w", err)
		}
		c.extra = append(c.extra, p)
	}
	c.timeout, err = time.ParseDuration(timeout)
	if err != nil || c.timeout <= 0 {
		return c, fmt.Errorf("invalid Lean timeout %q", timeout)
	}
	return c, nil
}

func insidePath(parent, child string) bool {
	r, err := filepath.Rel(parent, child)
	return err == nil && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator))
}

func leanCommand(file string) []string {
	if file == "" {
		return []string{"lake", "env", "lean", "--version"}
	}
	return []string{"lake", "env", "lean", "-DwarningAsError=false", file}
}

func (c leanJailConfig) args(work, file string) ([]string, error) {
	return c.commandArgs(work, file, false)
}

func (c leanJailConfig) commandArgs(work, file string, warm bool) ([]string, error) {
	work, err := jailPath(work)
	if err != nil {
		return nil, fmt.Errorf("check directory: %w", err)
	}
	if file != "" {
		file, err = filepath.EvalSymlinks(file)
		if err == nil {
			file, err = filepath.Abs(file)
		}
		if err != nil || !insidePath(work, file) {
			return nil, fmt.Errorf("check file must be inside check directory")
		}
	}
	for _, p := range append([]string{c.base, c.env, c.elan, "/usr", "/bin", "/lib", "/lib64", "/etc", "/dev", "/proc"}, c.extra...) {
		if insidePath(p, work) || insidePath(work, p) {
			return nil, fmt.Errorf("check directory overlaps read-only path %s", p)
		}
	}
	a := []string{"--die-with-parent", "--unshare-all", "--new-session", "--cap-drop", "ALL", "--clearenv", "--dev", "/dev", "--proc", "/proc", "--tmpfs", "/tmp"}
	for _, p := range []string{"/usr", "/bin", "/lib", "/lib64", "/etc/ld.so.cache"} {
		a = append(a, "--ro-bind-try", p, p)
	}
	for _, p := range append([]string{c.base, c.env, c.elan}, c.extra...) {
		a = append(a, "--ro-bind", p, p)
	}
	bind := "--bind"
	if warm {
		bind = "--ro-bind"
	}
	a = append(a, bind, work, work,
		"--setenv", "HOME", "/tmp", "--setenv", "ELAN_HOME", c.elan,
		"--setenv", "PATH", c.elan+"/bin:/usr/bin:/bin", "--setenv", "LEAN_NUM_THREADS", "2",
		"--setenv", "LANG", "C.UTF-8")
	argv := leanCommand(file)
	if warm {
		argv = []string{"lake", "env", "lean", "-DwarningAsError=false", "--run", file}
	}
	for i, arg := range argv {
		argv[i] = quoteJailShell(arg)
	}
	script := fmt.Sprintf("source %s && cd %s && exec %s", quoteJailShell(c.env), quoteJailShell(c.base), strings.Join(argv, " "))
	if c.asBytes != 0 {
		a = append(a, "/usr/bin/prlimit", "--as="+strconv.FormatUint(c.asBytes, 10), "--")
	}
	return append(a, "/usr/bin/nice", "-n", strconv.Itoa(c.niceAdjustment), "/bin/bash", "-c", script), nil
}

func quoteJailShell(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }

type leanOutput struct {
	mu         sync.Mutex
	stdout     bytes.Buffer
	stderr     bytes.Buffer
	limit      int
	exceeded   bool
	onExceeded func()
}

func (w *leanOutput) Write(p []byte) (int, error) {
	return w.write(p, false)
}

type leanStderr struct{ output *leanOutput }

func (w leanStderr) Write(p []byte) (int, error) { return w.output.write(p, true) }

func (w *leanOutput) write(p []byte, stderr bool) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := len(p)
	remaining := w.limit - w.stdout.Len() - w.stderr.Len()
	if remaining < n {
		if !w.exceeded && w.onExceeded != nil {
			w.onExceeded()
		}
		w.exceeded = true
		if remaining < 0 {
			remaining = 0
		}
		p = p[:remaining]
	}
	if stderr {
		_, _ = w.stderr.Write(p)
	} else {
		_, _ = w.stdout.Write(p)
	}
	return n, nil
}
