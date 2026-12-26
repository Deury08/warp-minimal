package warp

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

// newWGTestPool builds a wgPool with a fake enrollment factory so tests never
// touch the Cloudflare registration API.
func newWGTestPool(t *testing.T, size int, store MembershipStore) (*wgPool, *atomic.Int64) {
	t.Helper()
	var n atomic.Int64
	p := &wgPool{
		config:         PoolConfig{PoolSize: size},
		exits:          make(map[string]*exitWG),
		blockCooldowns: make(map[string]time.Time),
		desired:        size,
		membership:     store,
		ops:            make(map[string]bool),
		removing:       make(map[string]bool),
		factory: func(ctx context.Context) (*exitWG, error) {
			id := fmt.Sprintf("wg-exit-%d", n.Add(1))
			return &exitWG{cfg: WireGuardConfig{DeviceID: id}, createdAt: time.Now()}, nil
		},
	}
	t.Cleanup(p.Close)
	for i := 0; i < size; i++ {
		go p.addExit(context.Background())
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && p.wgMapLen() < size {
		time.Sleep(time.Millisecond)
	}
	if got := p.wgMapLen(); got != size {
		t.Fatalf("wg pool exits = %d, want %d", got, size)
	}
	return p, &n
}

func (p *wgPool) wgMapLen() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.exits)
}

func wgOrder(p *wgPool) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, len(p.order))
	copy(out, p.order)
	return out
}

func mustWG(t *testing.T, p *wgPool, id string) *exitWG {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.exits[id]
	if e == nil {
		t.Fatalf("wg exit %q not found (order=%v)", id, p.order)
	}
	return e
}

func waitWGCond(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// TestWGPoolTracksStreamsOnAcquireAndRelease pins S10's stream accounting: the
// WG exit counts streams handed out by Acquire and decremented by Release.
func TestWGPoolTracksStreamsOnAcquireAndRelease(t *testing.T) {
	p, _ := newWGTestPool(t, 1, nil)
	e, err := p.Acquire(context.Background())
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if got := e.Streams(); got != 1 {
		t.Fatalf("streams = %d after Acquire, want 1", got)
	}
	p.Release(e)
	if got := e.Streams(); got != 0 {
		t.Fatalf("streams = %d after Release, want 0", got)
	}
}

// TestWGPoolSwapMakeBeforeBreakReplacesOnlyTarget pins S10: the replacement is
// enrolled before the old exit is drained and retired, and other exits are
// untouched.
func TestWGPoolSwapMakeBeforeBreakReplacesOnlyTarget(t *testing.T) {
	p, n := newWGTestPool(t, 2, nil)
	ids := wgOrder(p)
	oldID, otherID := ids[0], ids[1]
	old := mustWG(t, p, oldID)
	old.acquireStream() // live stream on the target
	before := n.Load()

	started, _, reason := p.Swap(oldID, "")
	if !started || reason != "" {
		t.Fatalf("Swap = started %v reason %q; want started", started, reason)
	}

	// Replacement enrolled and placed in order while the old stream lives.
	waitWGCond(t, "replacement enrolled before drain", func() bool {
		return p.wgMapLen() == 3 && n.Load() == before+1
	})
	replacementID := wgOrder(p)[0]
	if replacementID == oldID || replacementID == otherID {
		t.Fatalf("order = %v, want target %q replaced by a new id", wgOrder(p), oldID)
	}
	if mustWG(t, p, otherID).IsClosed() {
		t.Fatalf("untouched exit %q must stay open", otherID)
	}
	// Old exit is no longer handed out for new traffic.
	got, err := p.Acquire(context.Background())
	if err != nil {
		t.Fatalf("Acquire during drain: %v", err)
	}
	if got.ID() == oldID {
		t.Fatalf("Acquire returned the draining exit %q", oldID)
	}
	p.Release(got)

	// New traffic goes to live exits only: never to the draining old exit.
	got, err = p.Acquire(context.Background())
	if err != nil || got.ID() == oldID {
		t.Fatalf("Acquire = %v/%v, must never hand out the draining exit %q", got, err, oldID)
	}
	p.Release(got)

	old.releaseStream()
	waitWGCond(t, "old exit retired after drain", func() bool {
		return p.wgMapLen() == 2 && old.IsClosed()
	})
	if got := wgOrder(p); len(got) != 2 || !containsWG(got, replacementID) || !containsWG(got, otherID) {
		t.Fatalf("order = %v, want %q and %q", got, replacementID, otherID)
	}
	if n.Load() != before+1 {
		t.Fatalf("enrollments = %d, want %d (one replacement only)", n.Load(), before+1)
	}
}

func containsWG(ids []string, id string) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}

// TestWGPoolSwapAbortsOnEnrollFailure pins S4's abort rule on the WG pool: a
// failed replacement enrollment leaves the old exit serving and clears the op.
func TestWGPoolSwapAbortsOnEnrollFailure(t *testing.T) {
	var fail atomic.Bool
	var n atomic.Int64
	p := &wgPool{
		config:         PoolConfig{PoolSize: 1},
		exits:          map[string]*exitWG{},
		blockCooldowns: map[string]time.Time{},
		desired:        1,
		ops:            map[string]bool{},
		removing:       map[string]bool{},
		factory: func(ctx context.Context) (*exitWG, error) {
			if fail.Load() {
				return nil, errors.New("registration unavailable")
			}
			id := fmt.Sprintf("wg-exit-%d", n.Add(1))
			return &exitWG{cfg: WireGuardConfig{DeviceID: id}, createdAt: time.Now()}, nil
		},
	}
	t.Cleanup(p.Close)
	go p.addExit(context.Background())
	waitWGCond(t, "initial exit", func() bool { return p.wgMapLen() == 1 })
	oldID := wgOrder(p)[0]
	old := mustWG(t, p, oldID)
	old.acquireStream()
	fail.Store(true)

	started, _, reason := p.Swap(oldID, SwapModeMakeBeforeBreak)
	if !started || reason != "" {
		t.Fatalf("Swap = started %v reason %q; want started", started, reason)
	}
	waitWGCond(t, "aborted swap clears op", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return !p.ops[oldID]
	})
	if p.wgMapLen() != 1 || old.IsClosed() {
		t.Fatalf("after aborted swap: map=%d oldClosed=%v, want 1/false", p.wgMapLen(), old.IsClosed())
	}
	if got := wgOrder(p); len(got) != 1 || got[0] != oldID {
		t.Fatalf("order = %v, want untouched %q", got, oldID)
	}
	old.releaseStream()
	got, err := p.Acquire(context.Background())
	if err != nil || got.ID() != oldID {
		t.Fatalf("Acquire after aborted swap = %v/%v, want %q", got, err, oldID)
	}
	p.Release(got)

	// Invalid mode and unknown target keep the same contract as the MASQUE pool.
	if started, _, reason := p.Swap(oldID, "bogus"); started || reason != "invalid_mode" {
		t.Fatalf("Swap(bogus) = %v/%q, want false/invalid_mode", started, reason)
	}
	if started, _, reason := p.Swap("nope", ""); started || reason != "unknown_exit" {
		t.Fatalf("Swap(nope) = %v/%q, want false/unknown_exit", started, reason)
	}
}

// TestWGPoolSwapReportsSwapInProgress pins the per-exit serialization: a second
// swap on the same exit is refused while the first one drains its old stream.
func TestWGPoolSwapReportsSwapInProgress(t *testing.T) {
	p, _ := newWGTestPool(t, 1, nil)
	oldID := wgOrder(p)[0]
	old := mustWG(t, p, oldID)
	old.acquireStream()
	if started, _, reason := p.Swap(oldID, ""); !started || reason != "" {
		t.Fatalf("first Swap = %v/%q, want started", started, reason)
	}
	waitWGCond(t, "replacement enrolled", func() bool { return p.wgMapLen() == 2 })
	if started, _, reason := p.Swap(oldID, ""); started || reason != "swap_in_progress" {
		t.Fatalf("second Swap = %v/%q, want false/swap_in_progress", started, reason)
	}
	old.releaseStream()
	waitWGCond(t, "old exit retired", func() bool { return p.wgMapLen() == 1 && old.IsClosed() })
}

// TestWGPoolAddAndRemoveExits pins S10/S11/S12 on the WG pool: same reasons,
// persistence before mutation, drain by default and immediate cut with
// drain=false.
func TestWGPoolAddAndRemoveExits(t *testing.T) {
	store := &fakeMembershipStore{}
	p, n := newWGTestPool(t, 1, store)
	firstID := wgOrder(p)[0]

	if req, desired, reason := p.AddExits(1); req != 1 || desired != 2 || reason != "" {
		t.Fatalf("AddExits(1) = %d/%d/%q, want 1/2/\"\"", req, desired, reason)
	}
	waitWGCond(t, "added exit enrolled", func() bool { return p.wgMapLen() == 2 })
	if got := store.saves; len(got) != 1 || got[0] != 2 {
		t.Fatalf("saved desired = %v, want [2]", got)
	}
	if n.Load() != 2 {
		t.Fatalf("enrollments = %d, want 2", n.Load())
	}
	for _, bad := range []int{0, 65, -1} {
		if _, _, reason := p.AddExits(bad); reason != "invalid_count" {
			t.Fatalf("AddExits(%d) reason = %q, want invalid_count", bad, reason)
		}
	}

	if _, reason := p.RemoveExit("missing", true); reason != "unknown_exit" {
		t.Fatalf("RemoveExit(missing) reason = %q, want unknown_exit", reason)
	}
	store.fail = true
	if _, reason := p.RemoveExit(firstID, true); reason != "state_write_failed" {
		t.Fatalf("RemoveExit under save failure reason = %q, want state_write_failed", reason)
	}
	if p.wgMapLen() != 2 || p.desiredNow() != 2 {
		t.Fatalf("after failed save: map=%d desired=%d, want 2/2 unchanged", p.wgMapLen(), p.desiredNow())
	}
	store.fail = false

	// Remove with drain=true keeps the exit until its live stream ends.
	target := mustWG(t, p, firstID)
	target.acquireStream()
	if desired, reason := p.RemoveExit(firstID, true); desired != 1 || reason != "" {
		t.Fatalf("RemoveExit = %d/%q, want 1/\"\"", desired, reason)
	}
	waitWGCond(t, "removing state published", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.removing[firstID]
	})
	time.Sleep(20 * time.Millisecond)
	if p.wgMapLen() != 2 {
		t.Fatalf("exit with live stream was retired despite drain=true")
	}
	target.releaseStream()
	waitWGCond(t, "removed exit retired", func() bool {
		return p.wgMapLen() == 1 && target.IsClosed()
	})
	if got := store.saves; got[len(got)-1] != 1 {
		t.Fatalf("saved desired = %v, want last save 1", got)
	}

	// The last exit is never removed.
	lastID := wgOrder(p)[0]
	if _, reason := p.RemoveExit(lastID, true); reason != "no_standby" {
		t.Fatalf("RemoveExit(last) reason = %q, want no_standby", reason)
	}
}

// TestWGPoolRemoveRejectsOpInProgress pins op_in_progress while a swap runs, and
// drain=false cuts immediately without waiting for streams.
func TestWGPoolRemoveRejectsOpInProgress(t *testing.T) {
	p, _ := newWGTestPool(t, 2, nil)
	ids := wgOrder(p)
	held := mustWG(t, p, ids[0])
	held.acquireStream()
	if started, _, reason := p.Swap(ids[0], ""); !started || reason != "" {
		t.Fatalf("Swap = %v/%q, want started", started, reason)
	}
	if _, reason := p.RemoveExit(ids[0], true); reason != "op_in_progress" {
		t.Fatalf("RemoveExit during swap reason = %q, want op_in_progress", reason)
	}
	held.releaseStream()

	if desired, reason := p.RemoveExit(ids[1], false); desired != 1 || reason != "" {
		t.Fatalf("RemoveExit(drain=false) = %d/%q, want 1/\"\"", desired, reason)
	}
	victim := mustWG(t, p, ids[1])
	waitWGCond(t, "drain=false removes immediately", func() bool {
		return victim.IsClosed() && p.wgMapLen() == 1
	})
}

func (p *wgPool) desiredNow() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.desired
}
