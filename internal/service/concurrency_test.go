package service

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestForEachConcurrentlyUsesAtMostTheGivenWorkers(t *testing.T) {
	var running, peak atomic.Int32
	var mu sync.Mutex
	seen := map[int]bool{}
	errs := forEachConcurrently([]int{1, 2, 3, 4, 5, 6, 7}, 3, func(n int) error {
		now := running.Add(1)
		for {
			p := peak.Load()
			if now <= p || peak.CompareAndSwap(p, now) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		running.Add(-1)
		mu.Lock()
		seen[n] = true
		mu.Unlock()
		return nil
	})
	if len(errs) != 0 {
		t.Fatalf("errors: %v", errs)
	}
	if len(seen) != 7 {
		t.Fatalf("processed %d items, want 7", len(seen))
	}
	if p := peak.Load(); p > 3 || p < 2 {
		t.Fatalf("peak concurrency %d, want at most 3 and some overlap", p)
	}
}

func TestForEachConcurrentlyKeepsGoingAfterAnError(t *testing.T) {
	var done atomic.Int32
	errs := forEachConcurrently([]int{1, 2, 3}, 2, func(n int) error {
		done.Add(1)
		if n == 2 {
			return errors.New("boom")
		}
		return nil
	})
	if done.Load() != 3 || len(errs) != 1 {
		t.Fatalf("done %d, errors %v; want all 3 run and 1 error", done.Load(), errs)
	}
}

func TestForEachConcurrentlyWithZeroWorkersStillRunsEverything(t *testing.T) {
	n := 0
	done := make(chan struct{})
	go func() {
		forEachConcurrently([]int{1, 2}, 0, func(int) error { n++; return nil })
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("zero workers blocked instead of running one at a time")
	}
	if n != 2 {
		t.Fatalf("processed %d, want 2", n)
	}
}

func TestARoundWithProgressDoesNotBackOff(t *testing.T) {
	// One document that always fails must not slow down the rest of the queue.
	sleep, next := backoffAfterRound(2, errors.New("one document failed"), 40*time.Second)
	if sleep != 0 || next != minBackoff {
		t.Fatalf("sleep %v, next %v; want no sleep and a reset backoff", sleep, next)
	}
}

func TestARoundWithOnlyErrorsBacksOff(t *testing.T) {
	sleep, next := backoffAfterRound(0, errors.New("paperless down"), 40*time.Second)
	if sleep != 40*time.Second || next != 80*time.Second {
		t.Fatalf("sleep %v, next %v; want 40s then 80s", sleep, next)
	}
	if _, next := backoffAfterRound(0, errors.New("x"), maxBackoff); next != maxBackoff {
		t.Fatalf("backoff grew past the maximum: %v", next)
	}
}

func TestAnEmptyQueueWaitsForThePollingInterval(t *testing.T) {
	sleep, next := backoffAfterRound(0, nil, 40*time.Second)
	if sleep != pollingInterval || next != minBackoff {
		t.Fatalf("sleep %v, next %v; want the polling interval", sleep, next)
	}
}
