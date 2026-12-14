package warp

import (
	"context"
	"net/http/httptest"
	"sync"
	"testing"
)

// TestConcurrentRequestsEachLeaveThroughTheirDesignatedExit pins the routing
// contract the consumer depends on: many requests in flight at once, each one
// naming its own exit, each one served by the exit it named - and one exit
// carrying several concurrent flows, because exits are shared by design
// (pool.go:138-145: a tunnel is a netstack host, not a socket).
//
// What this proves: designation is per request and survives concurrency.
// What it does NOT prove: the wire form (Proxy-Authorization) and the
// attribution header (X-Warp-Exit) - covered by TestRequestedExitID and the
// CONNECT reply respectively.
func TestConcurrentRequestsEachLeaveThroughTheirDesignatedExit(t *testing.T) {
	p := swapPool(t, 4)
	ids := exitIDs(p)

	const perExit = 8
	total := perExit * len(ids)

	acquired := make([]*Exit, total)
	var wg sync.WaitGroup

	for i := 0; i < total; i++ {
		want := ids[i%len(ids)]
		wg.Add(1)
		go func(i int, want string) {
			defer wg.Done()
			req := httptest.NewRequest("GET", "http://example.com/", nil)
			req.Header.Set("Proxy-Authorization", basicAuth(want, "ignored"))
			// The same two steps acquireExit performs for a real request: read the
			// designation off the wire, then ask the pool for that exit.
			if id := requestedExitID(req); id != want {
				t.Errorf("request %d parsed designation %q, want %q", i, id, want)
				return
			}
			got, err := p.AcquirePrefer(context.Background(), want)
			if err != nil {
				t.Errorf("request %d designated to %q could not acquire: %v", i, want, err)
				return
			}
			if id := egressExitID(got); id != want {
				t.Errorf("request %d went out through %q, but designated %q", i, id, want)
			}
			acquired[i] = got
		}(i, want)
	}
	wg.Wait()

	// Every exit must carry exactly the flows named for it: shared, not
	// exclusive. Read after the join, so there is no race.
	for _, e := range p.exits {
		carried := 0
		for _, a := range acquired {
			if a == e {
				carried++
			}
		}
		if carried != perExit {
			t.Errorf("exit %q carried %d concurrent flows, want %d", e.ID, carried, perExit)
		}
		if e.streams != perExit {
			t.Errorf("exit %q streams = %d, want %d", e.ID, e.streams, perExit)
		}
	}

	for _, a := range acquired {
		p.Release(a)
	}
}
