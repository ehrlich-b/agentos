//go:build !linux

package main

import "fmt"

func benchSimulacrum([]string) error {
	return fmt.Errorf("bench-simulacrum requires Linux")
}
