//go:build !linux

package main

import "fmt"

func makeLeanRunner(base, env string) (leanRunner, error) {
	return nil, fmt.Errorf("the Lean node requires Linux")
}
