package warp

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func standbyPool(t *testing.T, size, standby int, store MembershipStore) (*Pool, *atomic.Int64) {
	t.Helper()
	var n atomic.Int64
	p := newPoolWith(PoolConfig{PoolSize: size, Standby: standby, Membership: store}, poolOptions{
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

func standbyIDs(p *Pool) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	ids := make([]string, len(p.standby))
	for i, e := range p.standby {
		ids[i] = e.ID
	}
	return ids
}

func waitStandby(t *testing.T, p *Pool, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(standbyIDs(p)) == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("standby count = %d, want %d; status %v", len(standbyIDs(p)), want, p.Status())
}

// TestStandbyReservesStayOutOfTrafficAndDesired pins S5: reserves are enrolled
// and healthy, published in standby[] (not exits[]), never handed to Acquire and
// never counted in desired.
func TestStandbyReservesStayOutOfTrafficAndDesired(t *testing.T) {
	p, n := standbyPool(t, 2, 1, nil)
	waitActive(t, p, 2)
	waitStandby(t, p, 1)
	if n.Load() != 3 {
		t.Fatalf("enrollments = %d, want 3 (2 members + 1 reserve)", n.Load())
	}
	status := p.Status()
	if status["desired"] != 2 {
		t.Fatalf("desired = %v, want 2 (reserves never count in desired)", status["desired"])
	}
	entries := status["standby"].([]string)
	if len(entries) != 1 || !strings.Contains(entries[0], "(healthy,") {
		t.Fatalf("standby = %v, want one healthy reserve", entries)
	}
	reserveIDs := standbyIDs(p)
	if hasExitID(exitIDs(p), reserveIDs[0]) {
		t.Fatalf("reserve %q also appears in exits[]; it must not", reserveIDs[0])
	}
	for i := 0; i < 5; i++ {
		got, err := p.Acquire(context.Background())
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		if got.ID == reserveIDs[0] {
			t.Fatalf("Acquire handed out the standby reserve %q", got.ID)
		}
		p.Release(got)
	}
}

// TestSwapPromotesStandbyWithoutEnrollment pins S5's promotion rule: a swap with
// a reserve promotes it immediately (no enrollment on the critical path) and the
// reconciler replenishes exactly one reserve in the background.
func TestSwapPromotesStandbyWithoutEnrollment(t *testing.T) {
	p, n := standbyPool(t, 2, 1, nil)
	waitActive(t, p, 2)
	waitStandby(t, p, 1)
	reserveID := standbyIDs(p)[0]
	first, untouched := exitAt(p, 0), exitAt(p, 1)
	setStreams(p, first, 1)
	before := n.Load()

	started, _, reason := p.Swap(first.ID, "")
	if !started || reason != "" {
		t.Fatalf("Swap = started %v reason %q; want started", started, reason)
	}

	// The reserve is promoted while the old stream still lives: it is in exits
	// and capacity (untouched + promoted = desired=2 usable) never dropped.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if hasExitID(exitIDs(p), reserveID) && activeExits(p) == 3 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if !hasExitID(exitIDs(p), reserveID) {
		t.Fatalf("exits = %v, reserve %q was not promoted while the old stream lives", exitIDs(p), reserveID)
	}
	if activeExits(p) != 3 {
		t.Fatalf("active = %d while draining, want 3 (2 + promoted, old still listed)", activeExits(p))
	}
	// Exactly one background enrollment (the replenished reserve): the swap
	// itself enrolled nothing.
	for time.Now().Before(deadline) && n.Load() < before+1 {
		time.Sleep(time.Millisecond)
	}
	if got := n.Load(); got != before+1 {
		t.Fatalf("enrollments = %d, want %d (promotion + one reserve replenish)", got, before+1)
	}
	waitStandby(t, p, 1)
	if standbyIDs(p)[0] == reserveID {
		t.Fatalf("standby = %v, promoted reserve %q is still listed as a reserve", standbyIDs(p), reserveID)
	}

	setStreams(p, first, 0)
	for time.Now().Before(deadline) && activeExits(p) != 2 {
		time.Sleep(time.Millisecond)
	}
	if activeExits(p) != 2 {
		t.Fatalf("active = %d after the swap finished, want 2: %v", activeExits(p), p.Status())
	}
	ids := exitIDs(p)
	if !hasExitID(ids, reserveID) || !hasExitID(ids, untouched.ID) {
		t.Fatalf("exits = %v, want promoted %q and untouched %q", ids, reserveID, untouched.ID)
	}
	waitHealthy(t, p, 2)
}

// TestAddExitsPromotesStandbyFirst pins the §4.2 rule: growing desired uses an
// available reserve before enrolling, so the new seat opens without waiting on a
// registration.
func TestAddExitsPromotesStandbyFirst(t *testing.T) {
	p, n := standbyPool(t, 2, 1, nil)
	waitActive(t, p, 2)
	waitStandby(t, p, 1)
	reserveID := standbyIDs(p)[0]
	before := n.Load()

	if _, desired, reason := p.AddExits(1); desired != 3 || reason != "" {
		t.Fatalf("AddExits(1) = desired %d reason %q, want 3/\"\"", desired, reason)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && activeExits(p) != 3 {
		time.Sleep(time.Millisecond)
	}
	ids := exitIDs(p)
	if activeExits(p) != 3 || !hasExitID(ids, reserveID) {
		t.Fatalf("exits = %v, want the reserve %q promoted to member", ids, reserveID)
	}
	// Only the replenished reserve enrolled.
	for time.Now().Before(deadline) && n.Load() < before+1 {
		time.Sleep(time.Millisecond)
	}
	if got := n.Load(); got != before+1 {
		t.Fatalf("enrollments = %d, want %d (promotion + one reserve replenish)", got, before+1)
	}
	waitStandby(t, p, 1)
}

// TestFailedStandbyIsDroppedAndReplenished pins §4.4: a dead reserve is removed
// from the reserve set (never converted into a member replacement) and a fresh
// reserve is enrolled, leaving the membership untouched.
func TestFailedStandbyIsDroppedAndReplenished(t *testing.T) {
	p, n := standbyPool(t, 2, 1, nil)
	waitActive(t, p, 2)
	waitStandby(t, p, 1)
	membersBefore := exitIDs(p)
	reserveID := standbyIDs(p)[0]
	before := n.Load()

	p.Fail(mustStandby(t, p, reserveID), "reserve tunnel died")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		ids := standbyIDs(p)
		if len(ids) == 1 && ids[0] != reserveID {
			break
		}
		time.Sleep(time.Millisecond)
	}
	ids := standbyIDs(p)
	if len(ids) != 1 || ids[0] == reserveID {
		t.Fatalf("standby = %v, want one fresh reserve replacing %q", ids, reserveID)
	}
	if got := exitIDs(p); len(got) != 2 || !hasExitID(got, membersBefore[0]) || !hasExitID(got, membersBefore[1]) {
		t.Fatalf("exits = %v, membership must be untouched by a failed reserve", got)
	}
	if n.Load() != before+1 {
		t.Fatalf("enrollments = %d, want %d (one reserve replenish only)", n.Load(), before+1)
	}
}

func mustStandby(t *testing.T, p *Pool, id string) *Exit {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, e := range p.standby {
		if e.ID == id {
			return e
		}
	}
	t.Fatalf("standby exit %q not found", id)
	return nil
}

// TestNoStandbyByDefault pins the opt-in default: without config standby there
// are no reserves and the standby[] key is an empty list.
func TestNoStandbyByDefault(t *testing.T) {
	p, _ := standbyPool(t, 2, 0, nil)
	waitActive(t, p, 2)
	if got := p.Status()["standby"].([]string); len(got) != 0 {
		t.Fatalf("standby = %v, want empty by default", got)
	}
}
