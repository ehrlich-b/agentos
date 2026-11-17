//go:build linux

package main

import (
	"os"
	"strconv"
	"strings"
)

func residentBytes() (uint64, bool) {
	b, e := os.ReadFile("/proc/self/statm")
	if e != nil {
		return 0, false
	}
	f := strings.Fields(string(b))
	if len(f) < 2 {
		return 0, false
	}
	n, e := strconv.ParseUint(f[1], 10, 64)
	return n * uint64(os.Getpagesize()), e == nil
}
