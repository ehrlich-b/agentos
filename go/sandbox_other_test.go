//go:build !darwin

package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestUnavailableSandboxStillRefuses(t *testing.T) {
	image, key, tasks := integrationFixtures(t, 1)
	args := []string{"--tasks", tasks, "--image", image, "--key-file", key,
		"--out", filepath.Join(t.TempDir(), "out"), "--budget-usd", "1"}
	if err := parseRun(args); err == nil || !strings.Contains(err.Error(), "sandbox unavailable") {
		t.Fatalf("default sandbox should refuse: %v", err)
	}
}
