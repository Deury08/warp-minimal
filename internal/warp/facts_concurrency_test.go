package warp

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

// TestExitFactsObservesExitsConcurrently pins the fan-out of /exits.
//
// Each observation is a trace with its own timeout, and the handler that reads
// /exits has one deadline for all of them. Observed in series, a pool of four
// costs four trace timeouts, so the deadline has to grow with pool_size and
// /exits starts timing out exactly when exits are sick and their traces are
// slow. Observed concurrently, the worst case is one trace timeout whatever the
// pool size, which is what this test holds.
//
// The observer is injected so the fan-out is provable without a live netstack:
// each exit's own trace is still serialized by obsMu, and this test never
// touches the network.
func TestExitFactsObservesExitsConcurrently(t *testing.T) {
	const exits = 4
	const perTrace = 250 * time.Millisecond

	pool := &Pool{}
	for i := 0; i < exits; i++ {
		pool.exits = append(pool.exits, &Exit{ID: fmt.Sprintf("warp-%d", i)})
	}

	var calls atomic.Int64
	observe := func(e *Exit, ctx context.Context) (string, string, time.Time, error) {
		calls.Add(1)
		time.Sleep(perTrace)
		return "2a09:bac5:3050:aa::11:21e", "v6", time.Now(), nil
	}

	start := time.Now()
	facts := pool.exitFacts(context.Background(), observe, FactSelection{})
	elapsed := time.Since(start)

	if got := calls.Load(); got != exits {
		t.Fatalf("observations = %d, want %d (one per exit)", got, exits)
	}
	if len(facts) != exits {
		t.Fatalf("facts = %d, want %d", len(facts), exits)
	}
	// In series this takes exits*perTrace = 1s. Concurrently it takes one
	// perTrace. The bound sits between the two with room for a loaded machine.
	if limit := exits * perTrace / 2; elapsed >= limit {
		t.Fatalf("observing %d exits took %v, want under %v: the fan-out is serial and /exits costs one trace timeout per exit", exits, elapsed, limit)
	}
	for i, f := range facts {
		if f.IP != "2a09:bac5:3050:aa::11:21e" || f.Family != "v6" {
			t.Fatalf("fact[%d] = ip %q family %q, want the observed address on every exit", i, f.IP, f.Family)
		}
	}
}

// TestExitFactsSerialObservesExitsInSeries pins the FIFO mode the consumer can
// request with ?observe=fifo: same facts, observed one exit at a time in pool
// order. It exists so the mode is a real choice and not a label on the same
// behaviour - if someone ever drops the serial branch, this fails.
func TestExitFactsSerialObservesExitsInSeries(t *testing.T) {
	const exits = 4
	const perTrace = 100 * time.Millisecond

	pool := &Pool{}
	for i := 0; i < exits; i++ {
		pool.exits = append(pool.exits, &Exit{ID: fmt.Sprintf("warp-%d", i)})
	}

	var inFlight, peak atomic.Int64
	observe := func(e *Exit, ctx context.Context) (string, string, time.Time, error) {
		now := inFlight.Add(1)
		for {
			old := peak.Load()
			if now <= old || peak.CompareAndSwap(old, now) {
				break
			}
		}
		time.Sleep(perTrace)
		inFlight.Add(-1)
		return "2a09:bac5:3050:aa::11:21e", "v6", time.Now(), nil
	}

	start := time.Now()
	facts := pool.exitFacts(context.Background(), observe, FactSelection{Serial: true})
	elapsed := time.Since(start)

	if len(facts) != exits {
		t.Fatalf("facts = %d, want %d", len(facts), exits)
	}
	if got := peak.Load(); got != 1 {
		t.Fatalf("peak concurrent observations = %d, want 1: FIFO must not observe two exits at once", got)
	}
	if min := exits * perTrace; elapsed < min {
		t.Fatalf("serial observation of %d exits took %v, want at least %v", exits, elapsed, min)
	}
	for i, f := range facts {
		if f.IP == "" {
			t.Fatalf("fact[%d] has no ip: every exit must still be observed in FIFO mode", i)
		}
	}
}
