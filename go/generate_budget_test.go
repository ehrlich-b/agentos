package main

import (
	"context"
	"runtime"
	"testing"
	"time"
)

func TestGenerateBudgetWaitsForReservations(t *testing.T) {
	for _, tc := range []struct {
		name      string
		settled   float64
		cancel    bool
		wantAdmit bool
	}{
		{name: "capacity released", settled: 0.1, wantAdmit: true},
		{name: "budget spent", settled: 0.8},
		{name: "canceled", cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &runState{opts: runOptions{budget: 1}}
			if !r.reserve(0.8) {
				t.Fatal("initial reservation failed")
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			result := make(chan bool, 1)
			go func() { result <- r.reserveGenerate(ctx, 0.5) }()
			deadline := time.After(time.Second)
			for {
				r.mu.Lock()
				waiting := r.budgetChanged != nil
				r.mu.Unlock()
				if waiting {
					break
				}
				select {
				case got := <-result:
					t.Fatalf("reservation returned %v before settlement", got)
				case <-deadline:
					t.Fatal("reservation did not wait")
				default:
					runtime.Gosched()
				}
			}
			if tc.cancel {
				cancel()
			} else {
				r.settle(0.8, Usage{}, tc.settled)
			}
			select {
			case got := <-result:
				if got != tc.wantAdmit {
					t.Fatalf("admitted = %v, want %v", got, tc.wantAdmit)
				}
			case <-time.After(time.Second):
				t.Fatal("reservation did not wake")
			}
		})
	}
}
