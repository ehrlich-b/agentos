//go:build !darwin

package main

import (
	"context"
	"fmt"
)

const processSandboxImplemented = false

func sandboxRun(context.Context, runOptions, []string) error {
	return fmt.Errorf("sandbox unavailable: process isolation is not implemented on this platform; use --no-sandbox only for trusted input")
}
func sandboxClients(*runOptions) error { return nil }
