//go:build !linux

package main

func residentBytes() (uint64, bool) { return 0, false }
