//go:build !darwin

package main

import (
	"strings"
	"testing"
)

func TestUnavailableSandboxStillRefuses(t *testing.T) {
	if err := parseRun(nil); err == nil || !strings.Contains(err.Error(), "sandbox unavailable") {
		t.Fatalf("default sandbox should refuse: %v", err)
	}
}
