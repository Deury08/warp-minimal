package warp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeMembershipStore struct {
	mu    sync.Mutex
	saves []int
	fail  bool
}

func (f *fakeMembershipStore) Save(desired int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return errors.New("disk full")
	}
	f.saves = append(f.saves, desired)
	return nil
}

func (f *fakeMembershipStore) Load() (int, bool) { return 0, false }

func (f *fakeMembershipStore) saved() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int(nil), f.saves...)
}

func memberPool(t *testing.T, size int, store MembershipStore) (*Pool, *atomic.Int64) {
	t.Helper()
	var n atomic.Int64
	p := newPoolWith(PoolConfig{PoolSize: size, Membership: store}, poolOptions{
		verifyEgress: verifyByID,
		factory: func(ctx context.Context) (*Exit, error) {
			return fakeExit(fmt.Sprintf("warp-gen-%d", n.Add(1))), nil
		},
		fillRetryInitial: time.Millisecond,
		fillRetryMax:     2 * time.Millisecond,
		replaceAttempts:  3,
		replaceInitial:   time.Millisecond,
		replaceMax:       2 * time.Millisecond,
	})
	t.Cleanup(p.Close)
	return p, &n
}

// TestAddExitsGrowsDesiredAndEnrolls pins S1: a count grows desired, the new
// desired is persisted, and the new exit is enrolled asynchronously while the
// existing ones stay untouched.
func TestAddExitsGrowsDesiredAndEnrolls(t *testing.T) {
	store := &fakeMembershipStore{}
	p, _ := memberPool(t, 2, store)
	waitActive(t, p, 2)
	before := exitIDs(p)

	requested, desired, reason := p.AddExits(1)
	if requested != 1 || desired != 3 || reason != "" {
		t.Fatalf("AddExits(1) = (%d, %d, %q), want (1, 3, \"\")", requested, desired, reason)
	}
	if got := store.saved(); len(got) != 1 || got[0] != 3 {
		t.Fatalf("persisted desired = %v, want [3]", got)
	}
	waitActive(t, p, 3)
	ids := exitIDs(p)
	for _, id := range before {
		if !hasExitID(ids, id) {
			t.Fatalf("exits = %v, existing exit %q disappeared on add", ids, id)
		}
	}
	if got := p.Status()["desired"]; got != 3 {
		t.Fatalf("status desired = %v, want 3", got)
	}
	waitHealthy(t, p, 3)
}

// TestAddExitsRejectsInvalidCountAndFailedSave pins S12 and the 400 boundary:
// a failed save leaves memory untouched, and out-of-range counts are refused.
func TestAddExitsRejectsInvalidCountAndFailedSave(t *testing.T) {
	store := &fakeMembershipStore{}
	p, _ := memberPool(t, 2, store)
	waitActive(t, p, 2)

	store.fail = true
	if req, des, reason := p.AddExits(1); reason != "state_write_failed" {
		t.Fatalf("AddExits with failing store = (%d, %d, %q), want state_write_failed", req, des, reason)
	}
	if activeExits(p) != 2 || p.Status()["desired"] != 2 {
		t.Fatalf("failed save changed the pool: %v", p.Status())
	}
	store.fail = false
	if _, _, reason := p.AddExits(0); reason != "invalid_count" {
		t.Fatalf("AddExits(0) reason = %q, want invalid_count", reason)
	}
	if _, _, reason := p.AddExits(MaxPoolSize); reason != "invalid_count" {
		t.Fatalf("AddExits(%d) reason = %q, want invalid_count (over ceiling)", MaxPoolSize, reason)
	}
	if got := store.saved(); len(got) != 0 {
		t.Fatalf("rejected calls persisted desire: %v", got)
	}
}

// TestRemoveExitDrainsOnlyThatExit pins S2/S13 default: the removed exit is
// marked removing, persists the smaller desired, waits for its streams and is
// retired while the other exits keep serving untouched and no replacement is
// enrolled for it.
func TestRemoveExitDrainsOnlyThatExit(t *testing.T) {
	store := &fakeMembershipStore{}
	p, _ := memberPool(t, 2, store)
	waitActive(t, p, 2)
	first, second := exitAt(p, 0), exitAt(p, 1)
	setStreams(p, first, 1)
	setStreams(p, second, 1)

	desired, reason := p.RemoveExit(first.ID, true)
	if desired != 1 || reason != "" {
		t.Fatalf("RemoveExit = (%d, %q), want (1, \"\")", desired, reason)
	}
	if got := store.saved(); len(got) != 1 || got[0] != 1 {
		t.Fatalf("persisted desired = %v, want [1]", got)
	}
	status := p.Status()
	if status["desired"] != 1 {
		t.Fatalf("status desired = %v, want 1", status["desired"])
	}
	exits := status["exits"].([]string)
	if !strings.Contains(exits[0], "removing") {
		t.Fatalf("exits = %v, want first marked removing", exits)
	}

	// Still draining: the removing exit has not disappeared yet.
	if activeExits(p) != 2 {
		t.Fatalf("active = %d while the removed exit still drains, want 2", activeExits(p))
	}
	setStreams(p, first, 0)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && hasExitID(exitIDs(p), first.ID) {
		time.Sleep(time.Millisecond)
	}
	if hasExitID(exitIDs(p), first.ID) {
		t.Fatalf("removed exit %q is still listed: %v", first.ID, p.Status())
	}
	// No replacement: the other exit keeps its live stream untouched.
	time.Sleep(30 * time.Millisecond)
	ids := exitIDs(p)
	if len(ids) != 1 || ids[0] != second.ID {
		t.Fatalf("exits = %v, want only the untouched exit %q", ids, second.ID)
	}
	p.mu.Lock()
	streams := second.streams
	p.mu.Unlock()
	if streams != 1 {
		t.Fatalf("untouched exit streams = %d, want 1", streams)
	}
	waitHealthy(t, p, 1)
}

// TestRemoveExitDrainFalseCutsOnlyTheRemovedExit pins S13: with drain=false the
// removed exit's streams are cut immediately while the other exits keep theirs.
func TestRemoveExitDrainFalseCutsOnlyTheRemovedExit(t *testing.T) {
	store := &fakeMembershipStore{}
	p, _ := memberPool(t, 2, store)
	waitActive(t, p, 2)
	first, second := exitAt(p, 0), exitAt(p, 1)
	setStreams(p, first, 1)
	setStreams(p, second, 1)

	desired, reason := p.RemoveExit(first.ID, false)
	if desired != 1 || reason != "" {
		t.Fatalf("RemoveExit = (%d, %q), want (1, \"\")", desired, reason)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && hasExitID(exitIDs(p), first.ID) {
		time.Sleep(time.Millisecond)
	}
	ids := exitIDs(p)
	if len(ids) != 1 || ids[0] != second.ID {
		t.Fatalf("exits = %v, want only %q immediately", ids, second.ID)
	}
}

// TestRemoveExitRejections pins the refusal contract: unknown id, an exit with
// an op in flight, the last usable exit and the last desired seat.
func TestRemoveExitRejections(t *testing.T) {
	t.Run("unknown exit", func(t *testing.T) {
		p, _ := memberPool(t, 2, nil)
		waitActive(t, p, 2)
		if _, reason := p.RemoveExit("warp-nope", true); reason != "unknown_exit" {
			t.Fatalf("reason = %q, want unknown_exit", reason)
		}
	})

	t.Run("op in progress", func(t *testing.T) {
		p, _ := memberPool(t, 2, nil)
		waitActive(t, p, 2)
		first := exitAt(p, 0)
		setStreams(p, first, 1)
		if started, _, reason := p.Swap(first.ID, ""); !started || reason != "" {
			t.Fatalf("Swap = started %v reason %q", started, reason)
		}
		if _, reason := p.RemoveExit(first.ID, true); reason != "op_in_progress" {
			t.Fatalf("RemoveExit on swapping exit reason = %q, want op_in_progress", reason)
		}
	})

	t.Run("last usable exit", func(t *testing.T) {
		p, _ := memberPool(t, 2, nil)
		waitActive(t, p, 2)
		first, second := exitAt(p, 0), exitAt(p, 1)
		setStreams(p, first, 1)
		if started, _, reason := p.Swap(first.ID, ""); !started || reason != "" {
			t.Fatalf("Swap = started %v reason %q", started, reason)
		}
		// first is draining, so second is now the last usable exit.
		if _, reason := p.RemoveExit(second.ID, true); reason != "no_standby" {
			t.Fatalf("removing the last usable exit reason = %q, want no_standby", reason)
		}
	})

	t.Run("last desired seat", func(t *testing.T) {
		p, _ := memberPool(t, 2, nil)
		waitActive(t, p, 2)
		first, second := exitAt(p, 0), exitAt(p, 1)
		if _, reason := p.RemoveExit(first.ID, false); reason != "" {
			t.Fatalf("first RemoveExit reason = %q", reason)
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && activeExits(p) != 1 {
			time.Sleep(time.Millisecond)
		}
		if _, reason := p.RemoveExit(second.ID, false); reason != "no_standby" {
			t.Fatalf("removing down to zero reason = %q, want no_standby", reason)
		}
	})
}

// TestPoolStartsFromPersistedDesired pins S11's precedence: a valid persisted
// desired overrides pool_size at startup.
func TestPoolStartsFromPersistedDesired(t *testing.T) {
	p, _ := memberPool(t, 1, nil)
	// The helper above uses desired=pool_size; build one with an override.
	p2 := newPoolWith(PoolConfig{PoolSize: 1, Desired: 3}, poolOptions{
		verifyEgress: verifyByID,
		factory: func(ctx context.Context) (*Exit, error) {
			return fakeExit(fmt.Sprintf("warp-gen-%d", time.Now().UnixNano())), nil
		},
		fillRetryInitial: time.Millisecond,
		fillRetryMax:     2 * time.Millisecond,
	})
	t.Cleanup(p2.Close)
	if got := p.Status()["desired"]; got != 1 {
		t.Fatalf("base pool desired = %v, want 1", got)
	}
	waitActive(t, p2, 3)
	if got := p2.Status()["desired"]; got != 3 {
		t.Fatalf("overridden desired = %v, want 3", got)
	}
}
