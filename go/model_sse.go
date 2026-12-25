package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"math"
)

// Allow multiple large frames while keeping a ceiling on the decoded SSE body.
const defaultModelResponseBudget int64 = 128 << 20
const modelResponseTooLarge = "response_too_large"

var errModelResponseTooLarge = errors.New("model response exceeds size limit")

type modelResponseBudgetKey struct{}

func modelResponseBudget(ctx context.Context) int64 {
	limit, _ := ctx.Value(modelResponseBudgetKey{}).(int64)
	return limit
}

func resolveModelResponseBudget(budget int64) int64 {
	if budget <= 0 {
		return defaultModelResponseBudget
	}
	return budget
}

func modelSSEScanner(r io.Reader, lineLimit int, budget int64) *bufio.Scanner {
	budget = resolveModelResponseBudget(budget)
	// Read at most one byte past the budget to distinguish a full body from
	// an oversized one, including when the next line has no delimiter.
	if budget < math.MaxInt64 {
		r = io.LimitReader(r, budget+1)
	}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 4096), lineLimit)
	scanner.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		advance, token, err := bufio.ScanLines(data, atEOF)
		// ScanLines strips CRLF from the token. Charge the actual wire bytes,
		// including prefixes, comments and blank lines, before handing it on.
		if int64(advance) > budget || advance == 0 && int64(len(data)) > budget {
			return 0, nil, errModelResponseTooLarge
		}
		budget -= int64(advance)
		return advance, token, err
	})
	return scanner
}
