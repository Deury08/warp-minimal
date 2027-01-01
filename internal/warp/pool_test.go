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

// fakeExit builds an Exit whose tunnel Close is a no-op, so pool tests never
// touch the network, a netstack, or the operator's live proxy.
func fakeExit(id string) *Exit {
	tun := &Tunnel{}
	tun.masqueClose = func() {}
	exit := &Exit{ID: id}
	exit.SetTunnel(tun)
	return exit
}

// testPool builds a pool with an injected exit factory and millisecond retry
// delays: convergence has to happen inside a test, not after a 10s backoff.
func testPool(t *testing.T, size int, factory exitFactory) *Pool {
	t.Helper()
	p := newPoolWith(PoolConfig{PoolSize: size}, poolOptions{
		verifyEgress:     verifyByID,
		factory:          factory,
		fillRetryInitial: time.Millisecond,
		fillRetryMax:     2 * time.Millisecond,
	})
	t.Cleanup(p.Close)
	return p
}

func activeExits(p *Pool) int { return p.Status()["active"].(int) }

// waitActive polls until the pool reaches want, so a test asserts the outcome
// instead of an internal timing.
func waitActive(t *testing.T, p *Pool, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if activeExits(p) == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("active = %d, want %d; status %v", activeExits(p), want, p.Status())
}

// closeCountingExit is a fake exit whose tunnel Close increments a counter, so a
// test can prove a tunnel was actually torn down (not merely dropped).
func closeCountingExit(id string, closes *atomic.Int64) *Exit {
	tun := &Tunnel{}
	tun.masqueClose = func() { closes.Add(1) }
	exit := &Exit{ID: id}
	exit.SetTunnel(tun)
	return exit
}

func poolExit(p *Pool, i int) *Exit {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.exits[i]
}

// TestPoolFillsEverySlot pins the invariant the whole pool exists for: the
// configured pool_size is a promise about reality, not a wish.
func TestPoolFillsEverySlot(t *testing.T) {
	var n atomic.Int64
	p := testPool(t, 2, func(context.Context) (*Exit, error) {
		return fakeExit(fmt.Sprintf("warp-fill-%d", n.Add(1))), nil
	})

	waitActive(t, p, 2)

	if got := p.Status()["healthy"].(int); got != 2 {
		t.Errorf("healthy = %d, want 2", got)
	}
	if first, second := poolExit(p, 0), poolExit(p, 1); first == second {
		t.Errorf("both slots hold the same exit %q: one enrollment was overwritten", first.ID)
	}
}

// TestPoolKeepsRetryingAfterTransientFailures is the regression this work
// exists for: today the bootstrap gives up after 3 attempts per slot, so a
// transient enrollment failure leaves the pool permanently short.
func TestPoolKeepsRetryingAfterTransientFailures(t *testing.T) {
	var calls atomic.Int64
	p := testPool(t, 2, func(context.Context) (*Exit, error) {
		// 6 failures == 3 attempts for each of the 2 slots: exactly enough for
		// the old bootstrap to exhaust both and stay empty forever.
		if n := calls.Add(1); n <= 6 {
			return nil, errors.New("transient enroll failure")
		}
		return fakeExit(fmt.Sprintf("warp-retry-%d", calls.Load())), nil
	})

	waitActive(t, p, 2)
}

// TestFailIsIdempotent pins the counters and the cooldown against a double fail
// (onDead plus a dial error on the same exit). The replacement is held in flight
// so the assertion cannot depend on how fast the fake factory succeeds.
func TestFailIsIdempotent(t *testing.T) {
	block := make(chan struct{})
	var calls atomic.Int64
	p := testPool(t, 1, func(context.Context) (*Exit, error) {
		if calls.Add(1) == 1 {
			return fakeExit("warp-fail"), nil
		}
		<-block
		return nil, errors.New("replacement held in flight")
	})
	waitActive(t, p, 1)

	exit := poolExit(p, 0)
	p.Fail(exit, "tunnel read error")
	firstCooldown := exit.Cooldown
	p.Fail(exit, "tunnel read error")

	status := p.Status()
	if got := status["healthy"].(int); got != 0 {
		t.Errorf("healthy = %d, want 0 after a double fail", got)
	}
	if got := status["cooling_down"].(int); got != 1 {
		t.Errorf("cooling_down = %d, want 1 after a double fail", got)
	}
	if !exit.Cooldown.Equal(firstCooldown) {
		t.Errorf("the second fail extended the cooldown: %v -> %v", firstCooldown, exit.Cooldown)
	}
	close(block)
}

// TestPoolCloseDuringFillEnrollmentLeaksNothing pins that an enrollment which
// finishes after Close() is torn down instead of being appended to a closed pool.
func TestPoolCloseDuringFillEnrollmentLeaksNothing(t *testing.T) {
	gate := make(chan struct{})
	var closes, calls atomic.Int64
	p := newPoolWith(PoolConfig{PoolSize: 1}, poolOptions{
		verifyEgress: verifyByID,
		factory: func(context.Context) (*Exit, error) {
			if calls.Add(1) == 1 {
				<-gate
			}
			return closeCountingExit("warp-late", &closes), nil
		},
		fillRetryInitial: time.Millisecond,
		fillRetryMax:     2 * time.Millisecond,
	})

	time.Sleep(30 * time.Millisecond) // fill is parked inside the factory
	p.Close()
	close(gate)
	time.Sleep(150 * time.Millisecond)

	if got := p.Status()["active"].(int); got != 0 {
		t.Errorf("active = %d after Close, want 0", got)
	}
	if got := closes.Load(); got != 1 {
		t.Errorf("tunnel Close calls = %d, want 1: an exit enrolled after Close leaked its tunnel", got)
	}
}

// TestAcquireJoinsFillWithoutRace must run under -race: Acquire reads the exits
// slice header while the fill reconciler appends to it. Only the race detector
// reports the torn read, so this test is a detector assertion, not a plain one.
func TestAcquireJoinsFillWithoutRace(t *testing.T) {
	var n atomic.Int64
	p := testPool(t, 8, func(context.Context) (*Exit, error) {
		return fakeExit(fmt.Sprintf("warp-u%d", n.Add(1))), nil
	})
	for i := 0; i < 4000; i++ {
		_, _ = p.Acquire(context.Background())
	}
}

// TestPermanentReplacementFailureReleasesSlot pins that a slot whose replacement
// cannot be re-enrolled is handed back to the fill reconciler instead of holding
// a pool_size seat in cooldown for the life of the process.
func TestPermanentReplacementFailureReleasesSlot(t *testing.T) {
	var calls atomic.Int64
	p := newPoolWith(PoolConfig{PoolSize: 1}, poolOptions{
		verifyEgress: verifyByID,
		factory: func(context.Context) (*Exit, error) {
			if calls.Add(1) == 1 {
				return fakeExit("warp-dead"), nil
			}
			return nil, errors.New("WARP stays unreachable")
		},
		fillRetryInitial: time.Millisecond,
		fillRetryMax:     2 * time.Millisecond,
		replaceAttempts:  2,
		replaceInitial:   time.Millisecond,
		replaceMax:       2 * time.Millisecond,
	})
	t.Cleanup(p.Close)
	waitActive(t, p, 1)

	p.Fail(poolExit(p, 0), "tunnel read error")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		status := p.Status()
		if status["active"].(int) == 0 && status["cooling_down"].(int) == 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("status %v, want active=0 cooling_down=0 after a permanently failed replacement (slot released to fill)", p.Status())
}

// TestStatusExitIDsAreDistinguishable pins the /health contract the relay reads:
// two exits enrolled in the same era share their leading hex digits, so a
// truncated id makes a rotation look like no change at all.
func TestStatusExitIDsAreDistinguishable(t *testing.T) {
	ids := []string{"warp-18e50dc0687bad70", "warp-18e50dc06a8dcd8c"}
	var n atomic.Int64
	p := testPool(t, 2, func(context.Context) (*Exit, error) {
		return fakeExit(ids[int(n.Add(1))-1]), nil
	})
	waitActive(t, p, 2)

	seen := map[string]bool{}
	for _, entry := range p.Status()["exits"].([]string) {
		seen[strings.SplitN(entry, " (", 2)[0]] = true
	}
	if len(seen) != 2 {
		t.Errorf("exit labels = %v, want 2 distinguishable ids", seen)
	}
}

// swapPool returns an already-filled pool of the given size whose factory mints
// a fresh id per enrollment, so a replacement is distinguishable from what it
// replaced.
func swapPool(t *testing.T, size int) *Pool {
	t.Helper()
	var n atomic.Int64
	p := newPoolWith(PoolConfig{PoolSize: size}, poolOptions{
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
	waitActive(t, p, size)
	return p
}

func exitAt(p *Pool, i int) *Exit {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.exits[i]
}

func setStreams(p *Pool, e *Exit, n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e.streams = n
}

func healthyOf(p *Pool) int { return p.Status()["healthy"].(int) }

func waitHealthy(t *testing.T, p *Pool, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if healthyOf(p) == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("healthy = %d, want %d; status %v", healthyOf(p), want, p.Status())
}

// TestSwapRefusesLastHealthy pins the one rule that makes a per-exit swap safe:
// it may never rotate the only exit that can still serve traffic.
func TestSwapRefusesLastHealthy(t *testing.T) {
	p := swapPool(t, 1)
	target := exitAt(p, 0)

	started, status, reason := p.Swap(target.ID, "")
	if started || reason != "no_standby" {
		t.Fatalf("Swap on the only usable exit = started %v reason %q; want false/\"no_standby\"", started, reason)
	}
	if got := status["healthy"].(int); got != 1 {
		t.Fatalf("healthy = %d, want 1 (a refused swap must not degrade the pool)", got)
	}
	if exitAt(p, 0) != target {
		t.Fatal("refused swap replaced the exit anyway")
	}
}

// TestSwapUnknownExit pins that an unknown target is named as such instead of
// silently rotating some other exit.
func TestSwapUnknownExit(t *testing.T) {
	p := swapPool(t, 2)

	started, _, reason := p.Swap("warp-does-not-exist", "")
	if started || reason != "unknown_exit" {
		t.Fatalf("Swap with an unknown id = started %v reason %q; want false/\"unknown_exit\"", started, reason)
	}
	if activeExits(p) != 2 || healthyOf(p) != 2 {
		t.Fatalf("a rejected swap changed the pool: %v", p.Status())
	}
}

// TestSwapDrainsThenReplacesOnlyTarget pins the whole point of the feature: the
// target stops taking work, its live stream finishes, and only then is it
// re-enrolled — while the standby exit is never touched.
func TestSwapDrainsThenReplacesOnlyTarget(t *testing.T) {
	p := swapPool(t, 2)
	target, standby := exitAt(p, 0), exitAt(p, 1)
	setStreams(p, target, 1) // a live stream keeps the target draining

	started, status, reason := p.Swap(target.ID, SwapModeDrainThenEnroll)
	if !started || reason != "" {
		t.Fatalf("Swap = started %v reason %q; want true and no reason", started, reason)
	}
	if got := status["healthy"].(int); got != 1 {
		t.Fatalf("healthy = %d while the target drains, want 1", got)
	}

	// While the stream lives the target must not be re-enrolled.
	time.Sleep(20 * time.Millisecond)
	if exitAt(p, 0) != target {
		t.Fatal("target was replaced while it still had a live stream")
	}

	setStreams(p, target, 0) // the stream ends
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && exitAt(p, 0) == target {
		time.Sleep(time.Millisecond)
	}
	if exitAt(p, 0) == target {
		t.Fatalf("target was never re-enrolled after draining: %v", p.Status())
	}
	if got := exitAt(p, 0).ID; got == target.ID {
		t.Fatalf("re-enrolled exit reused the id %q; the relay confirms rotation by comparing ids", got)
	}
	if exitAt(p, 1) != standby {
		t.Fatal("the standby exit was replaced too; a swap must touch exactly one exit")
	}
	waitHealthy(t, p, 2)
}

// TestSwapSameExitIsRefusedWhileInFlight pins S6: a second swap on the same exit
// is refused with swap_in_progress (the handler maps it to 409) instead of
// starting a second drain of the same exit, and the status still names it.
func TestSwapSameExitIsRefusedWhileInFlight(t *testing.T) {
	p := swapPool(t, 2)
	target := exitAt(p, 0)
	setStreams(p, target, 1)

	if started, _, _ := p.Swap(target.ID, SwapModeDrainThenEnroll); !started {
		t.Fatal("first swap did not start")
	}
	started, status, reason := p.Swap(target.ID, SwapModeDrainThenEnroll)
	if started {
		t.Fatal("second swap started while the first one was still draining")
	}
	if reason != "swap_in_progress" {
		t.Fatalf("reason = %q, want \"swap_in_progress\"", reason)
	}
	if status == nil {
		t.Fatal("a refused swap must still report the pool status")
	}
	if got := status["target"]; got != target.ID {
		t.Fatalf("status[target] = %v, want %q", got, target.ID)
	}

	setStreams(p, target, 0)
	waitHealthy(t, p, 2)
}

// TestStatusReportsServedPerExit pins the counter the relay uses instead of the
// CONNECT header (its HTTP stack hides that reply): /health must show a
// monotonic served count per exit, so a snapshot diff around one attempt names
// the exit that carried it.
func TestStatusReportsServedPerExit(t *testing.T) {
	p := swapPool(t, 2)
	first, second := exitAt(p, 0), exitAt(p, 1)
	first.noteServed()
	first.noteServed()

	exits := p.Status()["exits"].([]string)
	if !strings.Contains(exits[0], "served=2") {
		t.Fatalf("exits[0] = %q, want served=2", exits[0])
	}
	if !strings.Contains(exits[1], "served=0") {
		t.Fatalf("exits[1] = %q, want served=0 (only the exit that served may count)", exits[1])
	}
	if got := second.servedCount(); got != 0 {
		t.Fatalf("the standby exit counted %d tunnels, want 0", got)
	}
}

// TestSwapReportsAcceptedTarget pins the 202 body the relay parses: it must name
// the exit the swap actually took, so the caller never guesses.
func TestSwapReportsAcceptedTarget(t *testing.T) {
	p := swapPool(t, 2)
	target := exitAt(p, 0)
	defer setStreams(p, target, 0)

	started, status, reason := p.Swap(target.ID, SwapModeDrainThenEnroll)
	if !started || reason != "" {
		t.Fatalf("Swap = started %v reason %q; want true and no reason", started, reason)
	}
	if got := status["target"]; got != target.ID {
		t.Fatalf("status[target] = %v, want %q", got, target.ID)
	}
	setStreams(p, target, 0)
	waitHealthy(t, p, 2)
}

// TestSwapTwoExitsInParallel pins S6: ops are per exit, so two different exits
// swap concurrently instead of waiting on one global slot.
func TestSwapTwoExitsInParallel(t *testing.T) {
	p := swapPool(t, 3)
	first, second, untouched := exitAt(p, 0), exitAt(p, 1), exitAt(p, 2)
	setStreams(p, first, 1)
	setStreams(p, second, 1)

	if started, _, reason := p.Swap(first.ID, SwapModeDrainThenEnroll); !started || reason != "" {
		t.Fatalf("swap first = started %v reason %q; want started", started, reason)
	}
	if started, _, reason := p.Swap(second.ID, SwapModeDrainThenEnroll); !started || reason != "" {
		t.Fatalf("swap second = started %v reason %q; want started while the first is still draining", started, reason)
	}
	// Both targets stay in place while they drain.
	time.Sleep(20 * time.Millisecond)
	if exitAt(p, 0) != first || exitAt(p, 1) != second {
		t.Fatal("a draining target was replaced while it still had a live stream")
	}

	setStreams(p, first, 0)
	setStreams(p, second, 0)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && (exitAt(p, 0) == first || exitAt(p, 1) == second) {
		time.Sleep(time.Millisecond)
	}
	if exitAt(p, 0) == first || exitAt(p, 1) == second {
		t.Fatalf("targets were not both re-enrolled: %v", p.Status())
	}
	if exitAt(p, 2) != untouched {
		t.Fatal("the untouched exit was replaced")
	}
	waitHealthy(t, p, 3)
}

// TestRecycleFansOutPerExitAndStaysIdempotent pins S7: /recycle rotates every
// exit as a per-exit swap op that enrolls its replacement before draining the
// old one, a second call while one is in flight duplicates nothing, and a swap
// on an exit already being rotated is refused with swap_in_progress.
func TestRecycleFansOutPerExitAndStaysIdempotent(t *testing.T) {
	var n atomic.Int64
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	factory := func(ctx context.Context) (*Exit, error) {
		id := n.Add(1)
		if id > 2 {
			// Replacement enrollments wait on the gate, so the test can hold
			// the pool in a deterministic state while every old exit drains.
			select {
			case <-gate:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return fakeExit(fmt.Sprintf("warp-gen-%d", id)), nil
	}
	p := newPoolWith(PoolConfig{PoolSize: 2}, poolOptions{
		verifyEgress:     verifyByID,
		factory:          factory,
		fillRetryInitial: time.Millisecond,
		fillRetryMax:     2 * time.Millisecond,
		replaceAttempts:  3,
		replaceInitial:   time.Millisecond,
		replaceMax:       2 * time.Millisecond,
	})
	t.Cleanup(p.Close)
	t.Cleanup(release) // LIFO: release runs before Close, unblocking enrollments
	waitActive(t, p, 2)

	first, second := exitAt(p, 0), exitAt(p, 1)
	setStreams(p, first, 1)
	setStreams(p, second, 1)

	started, status := p.RecycleAll()
	if !started {
		t.Fatal("RecycleAll did not start")
	}
	if status["recycling"] != true {
		t.Fatalf("recycling = %v in the recycle answer, want true", status["recycling"])
	}
	exits := status["exits"].([]string)
	if !strings.Contains(exits[0], "draining") || !strings.Contains(exits[1], "draining") {
		t.Fatalf("exits = %v, want both draining while their streams live", exits)
	}

	// A call that arrives while the recycle is in flight duplicates nothing.
	again, againStatus := p.RecycleAll()
	if again {
		t.Fatal("a second RecycleAll started a duplicate cycle")
	}
	if againStatus["recycling"] != true {
		t.Fatalf("recycling = %v during the in-flight recycle, want true", againStatus["recycling"])
	}

	// An exit already carrying a recycle op refuses a swap; the empty-target
	// form never panics while no exit is usable.
	if started, _, reason := p.Swap(first.ID, ""); started || reason != "swap_in_progress" {
		t.Fatalf("Swap on a recycling exit = started %v reason %q; want swap_in_progress", started, reason)
	}
	if started, _, reason := p.Swap("", ""); started || reason != "no_standby" {
		t.Fatalf("Swap with empty target while every exit drains = started %v reason %q; want no_standby", started, reason)
	}

	// Make-before-break: replacements get enrolled while the old exits still
	// drain, so the pool carries an extra active exit until they retire.
	release()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && activeExits(p) != 4 {
		time.Sleep(time.Millisecond)
	}
	if activeExits(p) != 4 {
		t.Fatalf("active = %d while the old exits still drain, want 4 (2 draining + 2 replacements): %v", activeExits(p), p.Status())
	}
	if healthyOf(p) != 2 {
		t.Fatalf("healthy = %d with the replacements serving and the old exits draining, want 2", healthyOf(p))
	}

	setStreams(p, first, 0)
	setStreams(p, second, 0)
	for time.Now().Before(deadline) && activeExits(p) != 2 {
		time.Sleep(time.Millisecond)
	}
	if activeExits(p) != 2 {
		t.Fatalf("active = %d after the drains finished, want 2: %v", activeExits(p), p.Status())
	}
	ids := exitIDs(p)
	if hasExitID(ids, first.ID) || hasExitID(ids, second.ID) {
		t.Fatalf("exits = %v, retired targets %q/%q still listed", ids, first.ID, second.ID)
	}
	for time.Now().Before(deadline) && p.Status()["recycling"] == true {
		time.Sleep(time.Millisecond)
	}
	if p.Status()["recycling"] != false {
		t.Fatalf("recycling = %v after every recycle op finished, want false", p.Status()["recycling"])
	}
	waitHealthy(t, p, 2)
}

// TestDrainingOutranksCooldownInStatus pins the state the relay infers "swap in
// progress" from: an exit being swapped reports draining even if its tunnel also
// died mid-swap, because otherwise the state disappears while the swap is still
// running and the consumer thinks it finished.
func TestDrainingOutranksCooldownInStatus(t *testing.T) {
	p := swapPool(t, 2)

	p.mu.Lock()
	p.exits[0].draining = true
	p.exits[0].Cooldown = time.Now().Add(time.Minute)
	exits := p.statusLocked()["exits"].([]string)
	p.mu.Unlock()

	if !strings.Contains(exits[0], "draining") {
		t.Fatalf("exits[0] = %q, want draining (a swap in flight outranks cooldown)", exits[0])
	}
}

func hasExitID(ids []string, id string) bool {
	for _, got := range ids {
		if got == id {
			return true
		}
	}
	return false
}

// TestSwapMakeBeforeBreakEnrollsBeforeDraining pins S3: the default mode
// enrolls the replacement while the old exit still serves its live stream, so
// no in-flight stream is cut and the pool only retires the old exit once it
// drains. The untouched exits are never operated on.
func TestSwapMakeBeforeBreakEnrollsBeforeDraining(t *testing.T) {
	p := swapPool(t, 3)
	first, untouched, standby := exitAt(p, 0), exitAt(p, 1), exitAt(p, 2)
	setStreams(p, first, 1)

	started, status, reason := p.Swap(first.ID, "")
	if !started || reason != "" {
		t.Fatalf("Swap = started %v reason %q; want true and no reason", started, reason)
	}
	if got := status["target"]; got != first.ID {
		t.Fatalf("status[target] = %v, want %q", got, first.ID)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && activeExits(p) != 4 {
		time.Sleep(time.Millisecond)
	}
	if got := activeExits(p); got != 4 {
		t.Fatalf("active = %d while the target still drains, want 4 (3 slots + replacement): %v", got, p.Status())
	}
	if got := healthyOf(p); got != 3 {
		t.Fatalf("healthy = %d with the replacement serving and the target draining, want 3", got)
	}
	if ids := exitIDs(p); !hasExitID(ids, first.ID) {
		t.Fatalf("exits = %v, want the draining target %q still listed", ids, first.ID)
	}

	setStreams(p, first, 0)
	for time.Now().Before(deadline) && activeExits(p) != 3 {
		time.Sleep(time.Millisecond)
	}
	if got := activeExits(p); got != 3 {
		t.Fatalf("active = %d after the drain finished, want 3: %v", got, p.Status())
	}
	ids := exitIDs(p)
	if hasExitID(ids, first.ID) {
		t.Fatalf("exits = %v, retired target %q is still listed", ids, first.ID)
	}
	if !hasExitID(ids, untouched.ID) || !hasExitID(ids, standby.ID) {
		t.Fatalf("exits = %v, want untouched exits %q and %q still serving", ids, untouched.ID, standby.ID)
	}
	if got := healthyOf(p); got != 3 {
		t.Fatalf("healthy = %d after the swap, want 3", got)
	}
}

// TestSwapMakeBeforeBreakAbortsOnEnrollmentFailure pins S4: a failed
// replacement enrollment aborts the swap and the old exit returns to service
// untouched, so the pool keeps its full capacity instead of losing the target.
func TestSwapMakeBeforeBreakAbortsOnEnrollmentFailure(t *testing.T) {
	var n atomic.Int64
	var failEnroll atomic.Bool
	factory := func(ctx context.Context) (*Exit, error) {
		if failEnroll.Load() {
			return nil, errors.New("enroll boom")
		}
		return fakeExit(fmt.Sprintf("warp-abort-%d", n.Add(1))), nil
	}
	p := newPoolWith(PoolConfig{PoolSize: 2}, poolOptions{
		verifyEgress:     verifyByID,
		factory:          factory,
		fillRetryInitial: time.Millisecond,
		fillRetryMax:     2 * time.Millisecond,
		replaceAttempts:  3,
		replaceInitial:   time.Millisecond,
		replaceMax:       2 * time.Millisecond,
	})
	t.Cleanup(p.Close)
	waitActive(t, p, 2)
	first := exitAt(p, 0)
	failEnroll.Store(true)

	started, _, reason := p.Swap(first.ID, "")
	if !started || reason != "" {
		t.Fatalf("Swap = started %v reason %q; want started", started, reason)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && healthyOf(p) != 2 {
		time.Sleep(time.Millisecond)
	}
	if got := healthyOf(p); got != 2 {
		t.Fatalf("healthy = %d after the aborted swap, want 2: %v", got, p.Status())
	}
	if got := activeExits(p); got != 2 {
		t.Fatalf("active = %d after the aborted swap, want 2", got)
	}
	if exitAt(p, 0) != first {
		t.Fatal("the aborted swap replaced the target anyway")
	}
	p.mu.Lock()
	draining, usable := first.draining, p.usableLocked(first)
	p.mu.Unlock()
	if draining || !usable {
		t.Fatalf("target draining=%v usable=%v after the abort, want false/true", draining, usable)
	}
}

// TestSwapRejectsUnknownMode pins that an unrecognized mode is rejected
// without touching the pool.
func TestSwapRejectsUnknownMode(t *testing.T) {
	p := swapPool(t, 2)
	target := exitAt(p, 0)
	started, _, reason := p.Swap(target.ID, "no-such-mode")
	if started || reason != "invalid_mode" {
		t.Fatalf("Swap with unknown mode = started %v reason %q; want false/\"invalid_mode\"", started, reason)
	}
	if activeExits(p) != 2 || healthyOf(p) != 2 {
		t.Fatalf("an invalid mode changed the pool: %v", p.Status())
	}
	p.mu.Lock()
	draining := target.draining
	p.mu.Unlock()
	if draining {
		t.Fatal("an invalid mode marked the target draining")
	}
}

// verifyByID returns a distinct egress IP per exit id, so a freshly enrolled
// candidate never collides with the exit it replaces unless a test says so.
func verifyByID(_ context.Context, e *Exit) (string, error) {
	return "2001:db8::" + e.ID, nil
}

func poolContains(p *Pool, target *Exit) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.containsLocked(target)
}

// TestSwapVerifiedRejectsSameIP pins S2: a candidate that would egress from the
// same IP as the exit it replaces is rejected, the old exit keeps serving, and
// /health exposes the rejection as last_rejected.
func TestSwapVerifiedRejectsSameIP(t *testing.T) {
	const sameIP = "2001:db8::same"
	var n atomic.Int64
	p := newPoolWith(PoolConfig{PoolSize: 2}, poolOptions{
		verifyEgress: func(context.Context, *Exit) (string, error) { return sameIP, nil },
		factory: func(context.Context) (*Exit, error) {
			return fakeExit(fmt.Sprintf("warp-same-%d", n.Add(1))), nil
		},
		fillRetryInitial: time.Millisecond,
		fillRetryMax:     2 * time.Millisecond,
		replaceAttempts:  1,
		replaceInitial:   time.Millisecond,
		replaceMax:       2 * time.Millisecond,
	})
	t.Cleanup(p.Close)
	waitActive(t, p, 2)
	target := exitAt(p, 0)

	started, _, reason := p.Swap(target.ID, "")
	if !started || reason != "" {
		t.Fatalf("Swap = started %v reason %q; want started", started, reason)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := p.Status()["last_rejected"]; ok {
			break
		}
		time.Sleep(time.Millisecond)
	}
	rej, ok := p.Status()["last_rejected"].(map[string]any)
	if !ok {
		t.Fatalf("last_rejected missing after a same_ip rejection: %v", p.Status())
	}
	if rej["exit"] != target.ID || rej["ip"] != sameIP || rej["reason"] != "same_ip" {
		t.Fatalf("last_rejected = %v, want exit=%s ip=%s reason=same_ip", rej, target.ID, sameIP)
	}
	if at, _ := rej["at"].(int64); at == 0 {
		t.Fatalf("last_rejected.at = %v, want epoch seconds", rej["at"])
	}
	waitHealthy(t, p, 2)
	if exitAt(p, 0) != target {
		t.Fatal("a rejected candidate replaced the target anyway")
	}
	p.mu.Lock()
	draining := target.draining
	p.mu.Unlock()
	if draining {
		t.Fatal("target still draining after the candidate was rejected: it must keep serving")
	}
	if activeExits(p) != 2 {
		t.Fatalf("active = %d after rejection, want 2", activeExits(p))
	}
}

// TestSwapVerifiedRejectsVerifyFailed pins S2: when the candidate's egress trace
// fails the swap is refused with verify_failed and the old exit keeps serving.
func TestSwapVerifiedRejectsVerifyFailed(t *testing.T) {
	var n atomic.Int64
	p := newPoolWith(PoolConfig{PoolSize: 2}, poolOptions{
		verifyEgress: func(context.Context, *Exit) (string, error) {
			return "", errors.New("trace boom")
		},
		factory: func(context.Context) (*Exit, error) {
			return fakeExit(fmt.Sprintf("warp-vf-%d", n.Add(1))), nil
		},
		fillRetryInitial: time.Millisecond,
		fillRetryMax:     2 * time.Millisecond,
		replaceAttempts:  1,
		replaceInitial:   time.Millisecond,
		replaceMax:       2 * time.Millisecond,
	})
	t.Cleanup(p.Close)
	waitActive(t, p, 2)
	target := exitAt(p, 0)

	started, _, reason := p.Swap(target.ID, "")
	if !started || reason != "" {
		t.Fatalf("Swap = started %v reason %q; want started", started, reason)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := p.Status()["last_rejected"]; ok {
			break
		}
		time.Sleep(time.Millisecond)
	}
	rej, ok := p.Status()["last_rejected"].(map[string]any)
	if !ok {
		t.Fatalf("last_rejected missing after verify_failed: %v", p.Status())
	}
	if rej["reason"] != "verify_failed" || rej["exit"] != target.ID {
		t.Fatalf("last_rejected = %v, want reason=verify_failed exit=%s", rej, target.ID)
	}
	waitHealthy(t, p, 2)
	p.mu.Lock()
	draining := target.draining
	p.mu.Unlock()
	if draining {
		t.Fatal("target still draining after verify_failed: it must keep serving")
	}
	if activeExits(p) != 2 {
		t.Fatalf("active = %d after rejection, want 2", activeExits(p))
	}
}

// TestSwapVerifiedAcceptsFreshEgress pins the happy path: a candidate with a
// different egress IP completes the swap and leaves no last_rejected behind.
func TestSwapVerifiedAcceptsFreshEgress(t *testing.T) {
	p := swapPool(t, 2)
	target := exitAt(p, 0)

	started, _, reason := p.Swap(target.ID, "")
	if !started || reason != "" {
		t.Fatalf("Swap = started %v reason %q; want started", started, reason)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && poolContains(p, target) {
		time.Sleep(time.Millisecond)
	}
	if poolContains(p, target) {
		t.Fatalf("target still in the pool after a verified swap: %v", p.Status())
	}
	waitHealthy(t, p, 2)
	if _, has := p.Status()["last_rejected"]; has {
		t.Fatalf("last_rejected present after a clean swap: %v", p.Status())
	}
}

// TestFailPublishesRuntimeErrorClass pins S3 for the runtime failure path: the
// last failure reason of a cooldown exit is classified into error_class, with
// retry_after_seconds only for rate_limited / parse_1015.
func TestFailPublishesRuntimeErrorClass(t *testing.T) {
	var n atomic.Int64
	p := newPoolWith(PoolConfig{PoolSize: 2}, poolOptions{
		verifyEgress: verifyByID,
		factory: func(context.Context) (*Exit, error) {
			return fakeExit(fmt.Sprintf("warp-fail-%d", n.Add(1))), nil
		},
		fillRetryInitial: time.Millisecond,
		fillRetryMax:     2 * time.Millisecond,
		replaceAttempts:  1,
		replaceInitial:   time.Millisecond,
		replaceMax:       2 * time.Millisecond,
	})
	t.Cleanup(p.Close)
	waitActive(t, p, 2)

	limited, plain := exitAt(p, 0), exitAt(p, 1)
	p.Fail(limited, "connect-ip dial: status 429: slow down")
	p.Fail(plain, "hijacking not supported")

	check := func(e *Exit, wantClass string, wantRetry int64) {
		t.Helper()
		p.mu.Lock()
		f := e.factLocked()
		p.mu.Unlock()
		if f.ErrorClass != wantClass || f.RetryAfterSeconds != wantRetry {
			t.Fatalf("exit %s fact = {%q, %d}, want {%q, %d}", e.ID, f.ErrorClass, f.RetryAfterSeconds, wantClass, wantRetry)
		}
	}
	check(limited, ErrorClassRateLimited, 0)
	check(plain, ErrorClassUnknown, 0)
}

// TestReplacementRegistrationFailureClassifiesCooldownExit pins S3 for the
// enrollment path: when a cooldown exit's replacement cannot register, the
// failing exit in /exits (state cooldown) carries the class and retry window.
func TestReplacementRegistrationFailureClassifiesCooldownExit(t *testing.T) {
	var n atomic.Int64
	p := newPoolWith(PoolConfig{PoolSize: 1}, poolOptions{
		verifyEgress: verifyByID,
		factory: func(context.Context) (*Exit, error) {
			if n.Add(1) == 1 {
				return fakeExit("warp-first"), nil
			}
			return nil, fmt.Errorf("registration failed: %w", statusError(429, "slow down", "120"))
		},
		fillRetryInitial: time.Millisecond,
		fillRetryMax:     2 * time.Millisecond,
		replaceAttempts:  1,
		replaceInitial:   time.Millisecond,
		replaceMax:       2 * time.Millisecond,
	})
	t.Cleanup(p.Close)
	waitActive(t, p, 1)
	target := exitAt(p, 0)

	p.Fail(target, "tunnel read error: unexpected EOF")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		f := target.factLocked()
		p.mu.Unlock()
		if f.ErrorClass == ErrorClassRateLimited && f.RetryAfterSeconds == 120 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	p.mu.Lock()
	f := target.factLocked()
	p.mu.Unlock()
	t.Fatalf("cooldown exit fact = {%q, %d}, want the replacement registration class {rate_limited, 120}", f.ErrorClass, f.RetryAfterSeconds)
}

// TestSwapRecordsLastRotation pins S5: a completed verified swap publishes the
// top-level last_rotation fact in /health with the old and new egress IPs.
func TestSwapRecordsLastRotation(t *testing.T) {
	var n atomic.Int64
	p := newPoolWith(PoolConfig{PoolSize: 2}, poolOptions{
		verifyEgress: func(_ context.Context, e *Exit) (string, error) {
			return "2001:db8::" + e.ID, nil
		},
		factory: func(context.Context) (*Exit, error) {
			return fakeExit(fmt.Sprintf("warp-rot-%d", n.Add(1))), nil
		},
		fillRetryInitial: time.Millisecond,
		fillRetryMax:     2 * time.Millisecond,
		replaceAttempts:  1,
		replaceInitial:   time.Millisecond,
		replaceMax:       2 * time.Millisecond,
	})
	t.Cleanup(p.Close)
	waitActive(t, p, 2)
	target := exitAt(p, 0)
	oldIP := "2001:db8::" + target.ID

	if started, _, reason := p.Swap(target.ID, ""); !started || reason != "" {
		t.Fatalf("Swap = started %v reason %q; want started", started, reason)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := p.Status()["last_rotation"]; ok {
			break
		}
		time.Sleep(time.Millisecond)
	}
	rot, ok := p.Status()["last_rotation"].(map[string]any)
	if !ok {
		t.Fatalf("last_rotation missing after a completed swap: %v", p.Status())
	}
	if rot["ip_before"] != oldIP {
		t.Fatalf("last_rotation.ip_before = %v, want %s", rot["ip_before"], oldIP)
	}
	if rot["exit_before"] != target.ID {
		t.Fatalf("last_rotation.exit_before = %v, want %s", rot["exit_before"], target.ID)
	}
	newID, _ := rot["exit"].(string)
	if newID == "" || newID == target.ID {
		t.Fatalf("last_rotation.exit = %q, want the replacement id", newID)
	}
	if rot["ip_after"] != "2001:db8::"+newID || rot["ip_after"] == rot["ip_before"] {
		t.Fatalf("last_rotation.ip_after = %v, want a fresh IP for %s", rot["ip_after"], newID)
	}
	if retry, present := rot["retry_after"]; !present || retry != nil {
		t.Fatalf("last_rotation.retry_after = %v (present=%v), want JSON null", retry, present)
	}
	if at, ok := rot["at"].(int64); !ok || at == 0 {
		t.Fatalf("last_rotation.at = %v, want epoch seconds", rot["at"])
	}
}

// TestSwapRecordsNullIPBefore pins S5's null contract: when the old exit's IP
// cannot be observed by trace, ip_before is present with null instead of an
// empty string or an omitted key.
func TestSwapRecordsNullIPBefore(t *testing.T) {
	var n atomic.Int64
	p := newPoolWith(PoolConfig{PoolSize: 2}, poolOptions{
		verifyEgress: func(_ context.Context, e *Exit) (string, error) {
			if e.ID == "warp-null-1" {
				return "", fmt.Errorf("trace unavailable")
			}
			return "2001:db8::fresh", nil
		},
		factory: func(context.Context) (*Exit, error) {
			return fakeExit(fmt.Sprintf("warp-null-%d", n.Add(1))), nil
		},
		fillRetryInitial: time.Millisecond,
		fillRetryMax:     2 * time.Millisecond,
		replaceAttempts:  1,
		replaceInitial:   time.Millisecond,
		replaceMax:       2 * time.Millisecond,
	})
	t.Cleanup(p.Close)
	waitActive(t, p, 2)
	target := exitAt(p, 0)

	if started, _, reason := p.Swap(target.ID, ""); !started || reason != "" {
		t.Fatalf("Swap = started %v reason %q; want started", started, reason)
	}
	deadline := time.Now().Add(2 * time.Second)
	var rot map[string]any
	for time.Now().Before(deadline) {
		if r, ok := p.Status()["last_rotation"].(map[string]any); ok {
			rot = r
			break
		}
		time.Sleep(time.Millisecond)
	}
	if rot == nil {
		t.Fatalf("last_rotation missing after a completed swap: %v", p.Status())
	}
	if ip, present := rot["ip_before"]; !present || ip != nil {
		t.Fatalf("last_rotation.ip_before = %v (present=%v), want JSON null", ip, present)
	}
	if rot["ip_after"] != "2001:db8::fresh" {
		t.Fatalf("last_rotation.ip_after = %v, want the fresh trace result", rot["ip_after"])
	}
}

// TestRekeyRecordsLastRotation pins S5: a verified rekey counts as a rotation
// with ip_before == ip_after on the same exit id, no exit_before and a null
// retry_after (the rekey was not rate limited).
func TestRekeyRecordsLastRotation(t *testing.T) {
	newTunnel := countingTunnel(nil)
	p := newPoolWith(PoolConfig{PoolSize: 1}, poolOptions{
		verifyEgress: verifyByID,
		factory: func(context.Context) (*Exit, error) {
			e := &Exit{ID: "warp-rk-last"}
			e.SetTunnel(countingTunnel(nil))
			return e, nil
		},
		fillRetryInitial: time.Millisecond,
		fillRetryMax:     2 * time.Millisecond,
		rekeyTunnel: func(context.Context, *Exit) (*Tunnel, error) {
			return newTunnel, nil
		},
	})
	t.Cleanup(p.Close)
	waitActive(t, p, 1)
	target := exitAt(p, 0)

	if ok, _, reason := p.Rekey(target.ID); !ok || reason != "" {
		t.Fatalf("Rekey = (%v, %q), want accepted", ok, reason)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if s, _ := p.RekeyStatus(); s == "done" {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if s, _ := p.RekeyStatus(); s != "done" {
		t.Fatalf("RekeyStatus = %q, want done", s)
	}
	rot, ok := p.Status()["last_rotation"].(map[string]any)
	if !ok {
		t.Fatalf("last_rotation missing after a done rekey: %v", p.Status())
	}
	wantIP := "2001:db8::" + target.ID
	if rot["ip_before"] != wantIP || rot["ip_after"] != wantIP {
		t.Fatalf("last_rotation IPs = (%v, %v), want (%s, %s)", rot["ip_before"], rot["ip_after"], wantIP, wantIP)
	}
	if rot["exit"] != target.ID {
		t.Fatalf("last_rotation.exit = %v, want %s", rot["exit"], target.ID)
	}
	if eb, present := rot["exit_before"]; present {
		t.Fatalf("last_rotation.exit_before = %v, want omitted when the exit did not change", eb)
	}
	if retry, present := rot["retry_after"]; !present || retry != nil {
		t.Fatalf("last_rotation.retry_after = %v (present=%v), want JSON null", retry, present)
	}
}

// TestRecycleRecordsLastRotation pins S5: recycle rotations go through the same
// verified swap path and publish last_rotation.
func TestRecycleRecordsLastRotation(t *testing.T) {
	var n atomic.Int64
	p := newPoolWith(PoolConfig{PoolSize: 2}, poolOptions{
		verifyEgress: verifyByID,
		factory: func(context.Context) (*Exit, error) {
			return fakeExit(fmt.Sprintf("warp-fake-%d", n.Add(1))), nil
		},
		fillRetryInitial: time.Millisecond,
		fillRetryMax:     2 * time.Millisecond,
		replaceAttempts:  1,
		replaceInitial:   time.Millisecond,
		replaceMax:       2 * time.Millisecond,
	})
	t.Cleanup(p.Close)
	waitActive(t, p, 2)

	if started, _ := p.RecycleAll(); !started {
		t.Fatal("RecycleAll did not start")
	}
	deadline := time.Now().Add(2 * time.Second)
	var rot map[string]any
	for time.Now().Before(deadline) {
		if r, ok := p.Status()["last_rotation"].(map[string]any); ok {
			rot = r
			break
		}
		time.Sleep(time.Millisecond)
	}
	if rot == nil {
		t.Fatalf("last_rotation missing after recycle: %v", p.Status())
	}
	if rot["exit"] == "" || rot["exit_before"] == "" || rot["exit"] == rot["exit_before"] {
		t.Fatalf("recycle last_rotation = %v, want a changed exit id", rot)
	}
}

// TestFailedSwapKeepsLastRotation pins S5: a rejected swap never overwrites the
// last verified rotation record.
func TestFailedSwapKeepsLastRotation(t *testing.T) {
	var n atomic.Int64
	var reject atomic.Bool
	p := newPoolWith(PoolConfig{PoolSize: 2}, poolOptions{
		verifyEgress: func(_ context.Context, e *Exit) (string, error) {
			if reject.Load() {
				return "2001:db8::same", nil
			}
			return "2001:db8::" + e.ID, nil
		},
		factory: func(context.Context) (*Exit, error) {
			return fakeExit(fmt.Sprintf("warp-keep-%d", n.Add(1))), nil
		},
		fillRetryInitial: time.Millisecond,
		fillRetryMax:     2 * time.Millisecond,
		replaceAttempts:  1,
		replaceInitial:   time.Millisecond,
		replaceMax:       2 * time.Millisecond,
	})
	t.Cleanup(p.Close)
	waitActive(t, p, 2)

	if started, _, reason := p.Swap(exitAt(p, 0).ID, ""); !started || reason != "" {
		t.Fatalf("first Swap = started %v reason %q; want started", started, reason)
	}
	deadline := time.Now().Add(2 * time.Second)
	var first map[string]any
	for time.Now().Before(deadline) {
		if r, ok := p.Status()["last_rotation"].(map[string]any); ok {
			first = r
			break
		}
		time.Sleep(time.Millisecond)
	}
	if first == nil {
		t.Fatalf("last_rotation missing after the verified swap: %v", p.Status())
	}

	reject.Store(true)
	target := exitAt(p, 0)
	if started, _, reason := p.Swap(target.ID, ""); !started || reason != "" {
		t.Fatalf("second Swap = started %v reason %q; want started", started, reason)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := p.Status()["last_rejected"]; ok {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if _, ok := p.Status()["last_rejected"]; !ok {
		t.Fatalf("second swap did not reject its candidate: %v", p.Status())
	}
	after, ok := p.Status()["last_rotation"].(map[string]any)
	if !ok || after["at"] != first["at"] || after["exit"] != first["exit"] || after["ip_after"] != first["ip_after"] {
		t.Fatalf("a rejected swap overwrote last_rotation: %v != %v", after, first)
	}
}
