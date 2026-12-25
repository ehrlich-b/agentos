//go:build !linux

package main

import "fmt"

func makeLeanRunner(base, env string) (leanRunner, error) {
	return nil, fmt.Errorf("the Lean node requires Linux")
}

func makeWarmLeanSlots(base, env, work string, slots int, maxRSSKiB int64) ([]warmLeanSlot, error) {
	return nil, fmt.Errorf("the Lean node requires Linux")
}
