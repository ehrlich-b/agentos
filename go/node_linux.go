//go:build linux

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

func leanJailFromEnv(base, env string) (leanJailConfig, error) {
	limit := os.Getenv("AGENTOS_LEAN_TIMEOUT")
	if limit == "" {
		limit = "150s"
	}
	elan := os.Getenv("ELAN_HOME")
	if elan == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return leanJailConfig{}, fmt.Errorf("set ELAN_HOME to the Lean toolchain directory")
		}
		elan = filepath.Join(home, ".elan")
	}
	var extra []string
	if paths := os.Getenv("AGENTOS_LEAN_READONLY_PATHS"); paths != "" {
		extra = strings.Split(paths, ":")
	}
	cfg, err := newLeanJailConfig(base, env, elan, extra, limit)
	if err != nil {
		return cfg, err
	}
	// Linux returns 20 minus the inherited niceness. Keep Lean at least
	// as nice as both the node and the jail's usual niceness of 10.
	if priority, err := syscall.Getpriority(syscall.PRIO_PROCESS, 0); err == nil {
		cfg.niceAdjustment = max(0, priority-10)
	}
	return cfg, nil
}

func makeLeanRunner(base, env string) (leanRunner, error) {
	cfg, err := leanJailFromEnv(base, env)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, work, file string) (string, string, int, error) {
		args, err := cfg.args(work, file)
		if err != nil {
			return "", "", -1, err
		}
		ctx, cancel := context.WithTimeout(ctx, cfg.timeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, "bwrap", args...)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "LANG=C.UTF-8"}
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
		outputLimit := leanOutputLimit
		if limit, ok := ctx.Value(leanOutputLimitKey{}).(int); ok && limit > 0 && limit < outputLimit {
			outputLimit = limit
		}
		output := &leanOutput{limit: outputLimit, onExceeded: cancel}
		cmd.Stdout, cmd.Stderr = output, leanStderr{output}
		err = cmd.Run()
		if output.exceeded {
			return output.stdout.String(), output.stderr.String(), -1, fmt.Errorf("Lean output exceeded %d bytes", outputLimit)
		}
		if ctx.Err() != nil {
			return output.stdout.String(), output.stderr.String(), -1, fmt.Errorf("Lean check interrupted: %w", ctx.Err())
		}
		if err != nil {
			if exit, ok := err.(*exec.ExitError); ok {
				return output.stdout.String(), output.stderr.String(), exit.ExitCode(), nil
			}
			return output.stdout.String(), output.stderr.String(), -1, err
		}
		return output.stdout.String(), output.stderr.String(), 0, nil
	}, nil
}
