package warp

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

// countingTunnel builds a fake tunnel whose Close increments closes, so a test
// can prove the old tunnel was actually torn down after the rekey swap.
func countingTunnel(closes *atomic.Int64) *Tunnel {
	tun := &Tunnel{}
	tun.masqueClose = func() {
		if closes != nil {
			closes.Add(1)
		}
	}
	return tun
}

// TestRekeyInFlightAndDone pins S1: an accepted rekey marks the exit rekeying
// while the op owns it, a duplicate in-flight answers accepted without starting
// a second rotation, and success swaps the tunnel on the same exit id.
func TestRekeyInFlightAndDone(t *testing.T) {
	var n atomic.Int64
	var rekeyCalls atomic.Int64
	var oldCloses, newCloses atomic.Int64
	release := make(chan struct{})
	started := make(chan struct{}, 1)

	newTunnel := countingTunnel(&newCloses)
	p := newPoolWith(PoolConfig{PoolSize: 2}, poolOptions{
		verifyEgress: verifyByID,
		factory: func(context.Context) (*Exit, error) {
			id := n.Add(1)
			e := &Exit{ID: fmt.Sprintf("warp-rk-%d", id)}
			if id == 1 {
				e.SetTunnel(countingTunnel(&oldCloses))
			} else {
				e.SetTunnel(countingTunnel(nil))
			}
			return e, nil
		},
		fillRetryInitial: time.Millisecond,
		fillRetryMax:     2 * time.Millisecond,
		rekeyTunnel: func(ctx context.Context, e *Exit) (*Tunnel, error) {
			rekeyCalls.Add(1)
			started <- struct{}{}
			select {
			case <-release:
				return newTunnel, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	})
	t.Cleanup(p.Close)
	waitActive(t, p, 2)
	target := poolExit(p, 0)

	ok, desired, reason := p.Rekey(target.ID)
	if !ok || desired != 2 || reason != "" {
		t.Fatalf("Rekey = (%v, %d, %q), want (true, 2, \"\")", ok, desired, reason)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("rekey seam was never invoked")
	}

	state, at := p.RekeyStatus()
	if state != "rekeying" {
		t.Fatalf("RekeyStatus state = %q while in flight, want rekeying", state)
	}
	if at == 0 {
		t.Fatalf("RekeyStatus at = %d, want epoch seconds", at)
	}
	p.mu.Lock()
	fact := target.factLocked()
	p.mu.Unlock()
	if !fact.Rekeying {
		t.Fatal("/exits entry must carry rekeying:true while the rekey owns the exit")
	}

	// Duplicate in flight: accepted (no reason) and no second rotation.
	ok2, desired2, reason2 := p.Rekey(target.ID)
	if ok2 || desired2 != 2 || reason2 != "" {
		t.Fatalf("duplicate Rekey = (%v, %d, %q), want (false, 2, \"\")", ok2, desired2, reason2)
	}
	if got := rekeyCalls.Load(); got != 1 {
		t.Fatalf("rekey seam called %d times for a duplicate request, want 1", got)
	}

	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if s, _ := p.RekeyStatus(); s == "done" {
			break
		}
		time.Sleep(time.Millisecond)
	}
	state, at = p.RekeyStatus()
	if state != "done" || at == 0 {
		t.Fatalf("RekeyStatus = (%q, %d), want done with a timestamp", state, at)
	}
	if target.Tunnel() != newTunnel {
		t.Fatal("tunnel was not swapped: the exit must keep its id and use the rekeyed tunnel")
	}
	if oldCloses.Load() == 0 {
		t.Fatal("old tunnel was never closed after the rekey swap")
	}
	if got := poolExit(p, 0); got != target {
		t.Fatalf("poolExit(0) = %s, want the same exit %s (rekey never changes the exit id)", got.ID, target.ID)
	}
	if activeExits(p) != 2 || p.Status()["healthy"].(int) != 2 {
		t.Fatalf("pool state after rekey = %v, want 2 active healthy exits", p.Status())
	}
	p.mu.Lock()
	fact = target.factLocked()
	p.mu.Unlock()
	if fact.Rekeying {
		t.Fatal("/exits entry still carries rekeying:true after the rekey finished")
	}
}

// TestRekeyFailureKeepsOldTunnel pins that a failed rotation leaves the exit
// serving through its untouched old tunnel and publishes rekey_state=failed.
func TestRekeyFailureKeepsOldTunnel(t *testing.T) {
	var closes atomic.Int64
	var n atomic.Int64
	p := newPoolWith(PoolConfig{PoolSize: 2}, poolOptions{
		verifyEgress: verifyByID,
		factory: func(context.Context) (*Exit, error) {
			id := n.Add(1)
			e := &Exit{ID: fmt.Sprintf("warp-rkf-%d", id)}
			if id == 1 {
				e.SetTunnel(countingTunnel(&closes))
			} else {
				e.SetTunnel(countingTunnel(nil))
			}
			return e, nil
		},
		fillRetryInitial: time.Millisecond,
		fillRetryMax:     2 * time.Millisecond,
		rekeyTunnel: func(context.Context, *Exit) (*Tunnel, error) {
			return nil, errors.New("patch failed")
		},
	})
	t.Cleanup(p.Close)
	waitActive(t, p, 2)
	target := poolExit(p, 0)
	oldTunnel := target.Tunnel()

	ok, _, reason := p.Rekey(target.ID)
	if !ok || reason != "" {
		t.Fatalf("Rekey = (%v, %q), want accepted", ok, reason)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if s, _ := p.RekeyStatus(); s == "failed" {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if state, at := p.RekeyStatus(); state != "failed" || at == 0 {
		t.Fatalf("RekeyStatus = (%q, %d), want failed with timestamp", state, at)
	}
	if target.Tunnel() != oldTunnel {
		t.Fatal("a failed rekey replaced the tunnel anyway")
	}
	if closes.Load() != 0 {
		t.Fatalf("old tunnel closed %d times on a failed rekey, want 0", closes.Load())
	}
	if p.Status()["healthy"].(int) != 2 {
		t.Fatalf("healthy = %v after a failed rekey, want 2", p.Status()["healthy"])
	}
	p.mu.Lock()
	draining := target.draining
	rekeying := target.rekeying
	p.mu.Unlock()
	if draining || rekeying {
		t.Fatalf("target left draining=%v rekeying=%v after failed rekey, want false/false", draining, rekeying)
	}
}

// TestRekeyUnknownAndConflict pins the rejection reasons: unknown ids and exits
// already owned by another operation never start a rotation.
func TestRekeyUnknownAndConflict(t *testing.T) {
	p := swapPool(t, 2)
	target := poolExit(p, 0)

	if ok, _, reason := p.Rekey("warp-does-not-exist"); ok || reason != "unknown_exit" {
		t.Fatalf("Rekey(unknown) = (%v, %q), want (false, unknown_exit)", ok, reason)
	}

	p.mu.Lock()
	p.ops[target] = &exitOp{kind: opSwap, target: target}
	p.mu.Unlock()
	if ok, _, reason := p.Rekey(target.ID); ok || reason != "op_in_progress" {
		t.Fatalf("Rekey(swap-owned) = (%v, %q), want (false, op_in_progress)", ok, reason)
	}
}
