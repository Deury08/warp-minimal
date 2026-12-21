package warp

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

// TestExitFactsSelectHonoursOrderAndSkipsUnknown pins the selection contract:
// the consumer names the exits it wants, in its own priority order, and only
// those are observed. An id the pool does not have is ignored silently - the
// endpoint already answers absence with a smaller array rather than an error.
func TestExitFactsSelectHonoursOrderAndSkipsUnknown(t *testing.T) {
	pool := &Pool{}
	for _, id := range []string{"warp-a", "warp-b", "warp-c", "warp-d"} {
		pool.exits = append(pool.exits, &Exit{ID: id})
	}

	var mu sync.Mutex
	var observed []string
	observe := func(e *Exit, ctx context.Context) (string, string, time.Time, error) {
		mu.Lock()
		observed = append(observed, e.ID)
		mu.Unlock()
		return "2a09:bac5:3050:aa::11:21e", "v6", time.Now(), nil
	}

	facts := pool.exitFacts(context.Background(), observe, FactSelection{IDs: []string{"warp-c", "warp-nope", "warp-a"}})

	if len(facts) != 2 {
		t.Fatalf("facts = %d, want 2 (the requested exits, minus the unknown id)", len(facts))
	}
	if facts[0].ID != "warp-c" || facts[1].ID != "warp-a" {
		t.Fatalf("order = %q,%q, want warp-c,warp-a: the consumer's order, not the pool's", facts[0].ID, facts[1].ID)
	}
	if len(observed) != 2 {
		t.Fatalf("observed %d exits (%v), want only the selected 2: selecting must not trace the whole pool", len(observed), observed)
	}
	for _, id := range observed {
		if id != "warp-a" && id != "warp-c" {
			t.Fatalf("observed %q, which the consumer did not select", id)
		}
	}
}

// TestExitFactsSelectEmptyMeansEveryExit keeps the default honest: no ids is
// not "no exits".
func TestExitFactsSelectEmptyMeansEveryExit(t *testing.T) {
	pool := &Pool{}
	for i := 0; i < 3; i++ {
		pool.exits = append(pool.exits, &Exit{ID: fmt.Sprintf("warp-%d", i)})
	}
	observe := func(e *Exit, ctx context.Context) (string, string, time.Time, error) {
		return "2a09:bac5:3050:aa::11:21e", "v6", time.Now(), nil
	}
	if facts := pool.exitFacts(context.Background(), observe, FactSelection{}); len(facts) != 3 {
		t.Fatalf("facts = %d, want 3: an empty selection observes every exit", len(facts))
	}
}
