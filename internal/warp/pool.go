package warp

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"
)

const (
	cooldownDuration    = 30 * time.Minute
	registrationTimeout = 30 * time.Second

	// Replacement retry: after createExit fails once (e.g. transient DNS
	// outage), retry with exponential backoff 10s -> 60s cap, up to 20
	// attempts (~15 min coverage) so the pool self-heals without a restart.
	replaceRetryInitial  = 10 * time.Second
	replaceRetryMaxDelay = 60 * time.Second
	replaceRetryAttempts = 20

	// Fill retry logging: keep detail for the first attempts, then only every
	// 10th. The fill path retries forever, so a long WARP outage must not flood
	// the log for as long as it lasts.
	fillLogFirst = 5
	fillLogEvery = 10

	// Swap drain: how long a swapped-out exit may keep serving its live streams
	// before it is re-enrolled anyway. Best effort by design — a stream that
	// never ends must not pin the slot forever.
	drainTimeout = 120 * time.Second
)

// exitFactory enrolls one exit. Production uses Pool.createExit; tests inject a
// fake so pool behavior (fill, retry, failover) is pinned without WARP.
type exitFactory func(context.Context) (*Exit, error)

type exitOpKind string

const (
	opSwap    exitOpKind = "swap"
	opRecycle exitOpKind = "recycle"
	opRemove  exitOpKind = "remove"
	opRekey   exitOpKind = "rekey"
)

// Swap modes accepted by POST /swap. An empty mode means the default,
// SwapModeMakeBeforeBreak.
const (
	SwapModeMakeBeforeBreak = "make-before-break"
	SwapModeDrainThenEnroll = "drain-then-enroll"
)

func validSwapMode(mode string) bool {
	return mode == "" || mode == SwapModeMakeBeforeBreak || mode == SwapModeDrainThenEnroll
}

// exitOp is one in-flight operation over a single exit. Ops live per exit, so
// two different exits can be swapped at the same time while the same exit never
// carries two operations.
type exitOp struct {
	kind   exitOpKind
	mode   string
	target *Exit
}

// poolOptions carries test seams. The zero value is production behavior.
type poolOptions struct {
	factory          exitFactory
	fillRetryInitial time.Duration
	fillRetryMax     time.Duration

	replaceAttempts int
	replaceInitial  time.Duration
	replaceMax      time.Duration

	// verifyEgress observes the real egress IP of an exit through its tunnel.
	// nil uses the production trace (ObserveEgressIP with the cache cleared).
	verifyEgress egressVerifier

	// rekeyTunnel rotates the device key over the existing registration and
	// returns a new tunnel for that SAME device. nil uses the production MASQUE
	// re-enrollment (PATCH /reg/<id> with a fresh EC key, no new device).
	rekeyTunnel func(context.Context, *Exit) (*Tunnel, error)
}

// egressVerifier returns the egress IP an exit currently uses. Injected in
// tests so the swap verification runs without a live netstack.
type egressVerifier func(context.Context, *Exit) (string, error)

// defaultEgressVerifier clears the trace cache and asks Cloudflare which IP the
// exit's tunnel really uses. A failed or empty trace is a verification failure.
func defaultEgressVerifier(ctx context.Context, e *Exit) (string, error) {
	e.invalidateTraceCache()
	ip, _, _, err := e.ObserveEgressIP(ctx)
	if err != nil {
		return ip, err
	}
	if ip == "" {
		return "", ErrNoEgressIP
	}
	return ip, nil
}

// swapRejection is the last candidate a verified swap refused. /health
// publishes it as last_rejected; the proxy knows connection health only, never
// quota or any policy the control plane keeps on its side.
type swapRejection struct {
	Exit   string `json:"exit"`
	IP     string `json:"ip"`
	Reason string `json:"reason"`
	At     int64  `json:"at"`
}

// exitRotation is the last completed verified rotation (swap, recycle or a
// rekey of the same exit), published as top-level last_rotation in /health.
// ip_before/ip_after are nil when the egress trace could not observe them;
// retry_after is nil unless a rate_limited/parse_1015 window throttled that
// rotation.
type exitRotation struct {
	IPBefore   *string `json:"ip_before"`
	IPAfter    *string `json:"ip_after"`
	RetryAfter *int64  `json:"retry_after"`
	At         int64   `json:"at"`
	Exit       string  `json:"exit"`
	ExitBefore string  `json:"exit_before,omitempty"`
}

type Pool struct {
	mu            sync.Mutex
	config        PoolConfig
	exits         []*Exit
	standby       []*Exit // enrolled reserves: no new traffic, not in exits nor desired
	standbyTarget int
	desired       int // wanted membership size; add/remove changes it and persists it
	starting      int // enrollments in flight right now
	healthy       int
	coolingDown   int
	ops           map[*Exit]*exitOp // in-flight operation per exit; distinct exits run in parallel
	retrying      map[*Exit]bool
	membership    MembershipStore
	verify        egressVerifier
	rekey         func(context.Context, *Exit) (*Tunnel, error)
	rekeyState    string // "" (idle) | rekeying | done | failed
	rekeyAt       time.Time
	lastRejected  *swapRejection
	lastRotation  *exitRotation
	stopped       chan struct{}
	closeOnce     sync.Once
	wake          chan struct{} // buffered(1): tells the reconciler the desired membership changed

	factory          exitFactory
	fillRetryInitial time.Duration
	fillRetryMax     time.Duration

	replaceAttempts int
	replaceInitial  time.Duration
	replaceMax      time.Duration
}

func NewPool(cfg PoolConfig) (*Pool, error) { return newPoolWith(cfg, poolOptions{}), nil }

func newPoolWith(cfg PoolConfig, opt poolOptions) *Pool {
	if cfg.PoolSize <= 0 {
		cfg.PoolSize = 2
	}
	if cfg.Stack == "" {
		cfg.Stack = "ipv6"
	}
	if opt.fillRetryInitial <= 0 {
		opt.fillRetryInitial = replaceRetryInitial
	}
	if opt.fillRetryMax <= 0 {
		opt.fillRetryMax = replaceRetryMaxDelay
	}
	if opt.replaceAttempts <= 0 {
		opt.replaceAttempts = replaceRetryAttempts
	}
	if opt.replaceInitial <= 0 {
		opt.replaceInitial = replaceRetryInitial
	}
	if opt.replaceMax <= 0 {
		opt.replaceMax = replaceRetryMaxDelay
	}

	desired := cfg.Desired
	if desired <= 0 {
		desired = cfg.PoolSize
	}
	if desired > MaxPoolSize {
		desired = MaxPoolSize
	}
	standbyTarget := cfg.Standby
	if standbyTarget < 0 {
		standbyTarget = 0
	}
	if standbyTarget > MaxPoolSize {
		standbyTarget = MaxPoolSize
	}

	p := &Pool{
		config:           cfg,
		exits:            make([]*Exit, 0, desired),
		standby:          make([]*Exit, 0, standbyTarget),
		standbyTarget:    standbyTarget,
		desired:          desired,
		ops:              make(map[*Exit]*exitOp),
		retrying:         make(map[*Exit]bool),
		membership:       cfg.Membership,
		stopped:          make(chan struct{}),
		wake:             make(chan struct{}, 1),
		factory:          opt.factory,
		fillRetryInitial: opt.fillRetryInitial,
		fillRetryMax:     opt.fillRetryMax,
		replaceAttempts:  opt.replaceAttempts,
		replaceInitial:   opt.replaceInitial,
		replaceMax:       opt.replaceMax,
	}
	if opt.verifyEgress != nil {
		p.verify = opt.verifyEgress
	} else {
		p.verify = defaultEgressVerifier
	}
	if opt.rekeyTunnel != nil {
		p.rekey = opt.rekeyTunnel
	} else {
		p.rekey = p.rotateKey
	}

	// A single reconciler owns filling: two enrollments racing on the same
	// slice could append one exit and overwrite it with the other, leaving
	// len(exits) short of pool_size while healthy still counted both.
	go p.reconcile()

	return p
}

// buildExit enrolls through the injected factory when a test provided one.
func (p *Pool) buildExit(ctx context.Context) (*Exit, error) {
	if p.factory != nil {
		return p.factory(ctx)
	}
	return p.createExit(ctx)
}

func (p *Pool) Acquire(ctx context.Context) (*Exit, error) {
	// p.mu is held across the whole scan. The slice header is shared state, so
	// ranging it unlocked raced with the fill reconciler appending an exit: a
	// torn header could return the wrong exit, or miss a healthy one, on a live
	// request. Nothing reached under this lock re-enters p.mu (Exit.Tunnel only
	// reads a field, and a tunnel's on-dead callback runs after that tunnel
	// releases its own mutex), so p.mu -> t.mu is the only lock order in play.
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, e := range p.exits {
		// Exits are SHARED: a MASQUE tunnel is a full netstack host that
		// carries any number of concurrent TCP flows, so an exit is
		// available whenever it is healthy, regardless of other streams.
		if !e.draining && e.Cooldown.IsZero() && e.Tunnel() != nil {
			e.streams++
			e.InUseSince = time.Now()
			return e, nil
		}
	}
	return nil, fmt.Errorf("no WARP exit available (all cooling down or starting)")
}

// AcquirePrefer devuelve el exit con ese ID si existe y es usable. Un id
// desconocido, draining o en cooldown cae en Acquire — misma rama, sin error:
// el caller pidió una preferencia, no una garantía, y quedarse sin salida por
// un id viejo sería peor que servirlo por otra.
func (p *Pool) AcquirePrefer(ctx context.Context, id string) (*Exit, error) {
	p.mu.Lock()
	for _, e := range p.exits {
		if e.ID != id {
			continue
		}
		// Mismo criterio de usabilidad que Acquire, sin repetir la búsqueda.
		if !e.draining && e.Cooldown.IsZero() && e.Tunnel() != nil {
			e.streams++
			e.InUseSince = time.Now()
			p.mu.Unlock()
			return e, nil
		}
		break
	}
	p.mu.Unlock()
	return p.Acquire(ctx)
}

func (p *Pool) Release(exit *Exit) {
	if exit == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if exit.streams > 0 {
		exit.streams--
	}
}

func (p *Pool) Fail(exit *Exit, reason string) {
	if exit == nil {
		return
	}
	p.mu.Lock()
	if !exit.Cooldown.IsZero() {
		// Already failed (onDead plus a dial error on the same exit): its
		// replacement is running and the counters are already accounted for.
		p.mu.Unlock()
		return
	}
	exit.streams = 0
	exit.Cooldown = time.Now().Add(cooldownDuration)
	exit.errorClass, exit.retryAfterSeconds = ClassifyFailureReason(reason)

	// A dead standby reserve is dropped from the reserve set, never replaced as
	// a member: the reconciler enrolls a fresh reserve instead.
	inStandby := false
	for i, e := range p.standby {
		if e == exit {
			p.standby = append(p.standby[:i], p.standby[i+1:]...)
			inStandby = true
			break
		}
	}
	if inStandby {
		p.signalWakeLocked()
		p.mu.Unlock()
		if exit.Tunnel() != nil {
			exit.Tunnel().Close()
		}
		log.Printf("WARP standby exit %s failed: %s; replenishing reserve", exit.ID, reason)
		return
	}

	// A make-before-break swap already carries its own replacement enrollment:
	// suppressing the auto-replace keeps a dead target from racing a second
	// enrollment for the same seat. The swap goroutine retires the target once
	// its (now empty) drain completes, or heals the pool if its own enrollment
	// fails.
	op := p.ops[exit]
	mbb := op != nil && op.kind == opSwap && (op.mode == "" || op.mode == SwapModeMakeBeforeBreak)
	p.recountLocked()
	if !mbb {
		go p.replaceExit(exit)
	}
	p.mu.Unlock()
	log.Printf("WARP exit %s failed: %s (cooldown %v)", exit.ID, reason, cooldownDuration)
}

// SupportsStandby reports that this pool can keep hot reserves (config standby).
func (p *Pool) SupportsStandby() bool { return true }

// takeStandbyLocked pops a usable reserve from the reserve set (or drops stale
// ones). p.mu held.
func (p *Pool) takeStandbyLocked() *Exit {
	for len(p.standby) > 0 {
		last := len(p.standby) - 1
		reserve := p.standby[last]
		p.standby = p.standby[:last]
		if reserve != nil && reserve.Cooldown.IsZero() && reserve.Tunnel() != nil && !reserve.removing {
			return reserve
		}
	}
	return nil
}

// promoteStandbyLocked moves a healthy reserve into the membership when a member
// seat is open: promotion costs no enrollment, so capacity never waits on the
// registration path. p.mu held.
func (p *Pool) promoteStandbyLocked() *Exit {
	if p.membersLocked() >= p.desired {
		return nil
	}
	reserve := p.takeStandbyLocked()
	if reserve == nil {
		return nil
	}
	p.exits = append(p.exits, reserve)
	p.recountLocked()
	return reserve
}

// reconcile is the single reconciler that keeps the desired membership enrolled
// (`desired` exits that are not being removed) plus the configured hot reserves.
// It promotes a usable reserve into an open seat first (no enrollment on the
// critical path) and only enrolls when nothing is left to promote. It never gives
// up: a transient enrollment failure only delays convergence, so the pool
// recovers on its own when the network returns instead of staying short until a
// restart. Contrast replaceExit, which handles an exit that exists but broke.
func (p *Pool) reconcile() {
	delay := p.fillRetryInitial
	attempt := 0
	for {
		select {
		case <-p.stopped:
			return
		default:
		}

		p.mu.Lock()
		closed := p.closedLocked()
		promoted := p.promoteStandbyLocked()
		needMember := p.membersLocked() < p.desired
		needStandby := len(p.standby) < p.standbyTarget
		p.mu.Unlock()
		if closed {
			return
		}
		if promoted != nil {
			log.Printf("WARP standby %s promoted to the pool (no enrollment needed)", promoted.ID)
			continue
		}
		if !needMember && !needStandby {
			// Membership and reserves are satisfied; wait for a change.
			attempt = 0
			delay = p.fillRetryInitial
			select {
			case <-p.stopped:
				return
			case <-p.wake:
			}
			continue
		}

		p.mu.Lock()
		accepting := !p.closedLocked()
		if accepting {
			p.starting++
		}
		p.mu.Unlock()
		if !accepting {
			return
		}
		exit, err := p.buildExit(context.Background())
		p.mu.Lock()
		p.starting--
		outcome := ""
		if err == nil && !p.closedLocked() {
			switch {
			case p.membersLocked() < p.desired:
				p.exits = append(p.exits, exit)
				p.recountLocked()
				outcome = "member"
			case len(p.standby) < p.standbyTarget:
				p.standby = append(p.standby, exit)
				outcome = "standby"
			}
		}
		p.mu.Unlock()
		if err == nil {
			attempt = 0
			delay = p.fillRetryInitial
			switch outcome {
			case "member":
				log.Printf("WARP exit %s ready at %s", exit.ID, exit.IPv6)
			case "standby":
				log.Printf("WARP standby exit %s ready at %s", exit.ID, exit.IPv6)
			default:
				if exit.Tunnel() != nil {
					// Membership shrank while enrolling: never leak the tunnel.
					exit.Tunnel().Close()
				}
			}
			continue
		}

		attempt++
		// Always retry; only the logging thins out so a long outage does not
		// flood the log for as long as it lasts.
		if attempt <= fillLogFirst || attempt%fillLogEvery == 0 {
			log.Printf("WARP exit fill failed (attempt %d, next retry in %v): %v", attempt, delay, err)
		}

		select {
		case <-p.stopped:
			return
		case <-p.wake:
			attempt = 0
			delay = p.fillRetryInitial
		case <-time.After(delay):
			delay *= 2
			if delay > p.fillRetryMax {
				delay = p.fillRetryMax
			}
		}
	}
}

// membersLocked counts exits that belong to the desired membership (removing
// exits no longer count: their seat was given up). p.mu held.
func (p *Pool) membersLocked() int {
	n := 0
	for _, e := range p.exits {
		if !e.removing {
			n++
		}
	}
	return n
}

// signalWakeLocked wakes the reconciler if it is waiting for a membership
// change. Buffered(1), so a burst of changes collapses into one re-check.
// p.mu held.
func (p *Pool) signalWakeLocked() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// containsLocked reports whether exit is still one of the pool's exits. p.mu held.
func (p *Pool) containsLocked(exit *Exit) bool {
	for _, e := range p.exits {
		if e == exit {
			return true
		}
	}
	return false
}

// closedLocked reports whether Close has already run. Call it with p.mu held.
func (p *Pool) closedLocked() bool {
	select {
	case <-p.stopped:
		return true
	default:
		return false
	}
}

func (p *Pool) replaceExit(failed *Exit) {
	// Dedup guard: Fail + concurrent RecycleAll must not stack two retry
	// loops for the same exit.
	p.mu.Lock()
	if p.retrying[failed] || !p.containsLocked(failed) {
		p.mu.Unlock()
		return
	}
	p.retrying[failed] = true
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.retrying, failed)
		p.mu.Unlock()
	}()

	delay := p.replaceInitial
	for attempt := 1; attempt <= p.replaceAttempts; attempt++ {
		select {
		case <-p.stopped:
			log.Printf("WARP pool closed: replacement for %s aborted", failed.ID)
			return
		default:
		}

		ctx, cancel := context.WithTimeout(context.Background(), registrationTimeout)
		exit, err := p.buildExit(ctx)
		cancel()
		if err == nil {
			p.finishReplacement(failed, exit)
			return
		}

		// The failed exit is still visible in /exits (state cooldown) while its
		// replacement cannot enroll: publish why the registration failed on it.
		class, retry := ClassifyRegistrationError(err)
		p.mu.Lock()
		if p.containsLocked(failed) {
			failed.errorClass = class
			failed.retryAfterSeconds = retry
		}
		p.mu.Unlock()
		if attempt == p.replaceAttempts {
			log.Printf("WARP pool replacement permanently failed for %s after %d attempts: %v", failed.ID, attempt, err)
			p.releaseSlot(failed)
			return
		}
		log.Printf("WARP exit replacement failed for %s (attempt %d/%d, next retry in %v): %v", failed.ID, attempt, p.replaceAttempts, delay, err)

		select {
		case <-p.stopped:
			log.Printf("WARP pool closed: replacement for %s aborted", failed.ID)
			return
		case <-time.After(delay):
		}
		delay *= 2
		if delay > p.replaceMax {
			delay = p.replaceMax
		}
	}
}

// releaseSlot drops an exit that could not be replaced, so the fill reconciler
// owns the seat again. Keeping a permanently cooling exit in the slice would let
// it occupy one of the pool_size seats forever while the fill path, seeing a full
// pool, never enrolls a working exit in its place.
func (p *Pool) releaseSlot(exit *Exit) {
	p.mu.Lock()
	for i, e := range p.exits {
		if e == exit {
			p.exits = append(p.exits[:i], p.exits[i+1:]...)
			break
		}
	}
	p.recountLocked()
	p.mu.Unlock()

	if exit.Tunnel() != nil {
		exit.Tunnel().Close()
	}
	log.Printf("WARP exit %s released: the fill reconciler owns this slot again", exit.ID)
}

func (p *Pool) finishReplacement(failed, exit *Exit) {
	p.mu.Lock()
	defer p.mu.Unlock()

	// Close the old tunnel
	if failed.Tunnel() != nil {
		failed.Tunnel().Close()
	}
	for i, e := range p.exits {
		if e == failed {
			p.exits[i] = exit
			break
		}
	}
	// Recalculate counters from actual state (single source of truth).
	p.recountLocked()
	log.Printf("WARP exit replaced: %s -> %s (healthy=%d cooling=%d)", failed.ID, exit.ID, p.healthy, p.coolingDown)
}

// recountLocked derives both counters from the exits themselves. Every other
// place used to adjust them by hand, so a double fail or a lost append could
// leave /health reporting a pool that does not exist. Call it with p.mu held.
func (p *Pool) recountLocked() {
	healthy, cooling := 0, 0
	for _, e := range p.exits {
		switch {
		case e.removing:
			// Being taken out of the membership: unavailable for new work and
			// not part of the serving capacity.
		case !e.Cooldown.IsZero():
			cooling++
		case e.draining:
			// Draining: still finishing live streams, unavailable for new work, so
			// it must not be counted as healthy.
		case e.Tunnel() != nil:
			healthy++
		}
	}
	p.healthy = healthy
	p.coolingDown = cooling
}

// usableLocked reports whether an exit may serve a new request. p.mu held.
func (p *Pool) usableLocked(e *Exit) bool {
	return e != nil && !e.removing && !e.draining && e.Cooldown.IsZero() && e.Tunnel() != nil
}

// hasStandbyLocked reports whether some exit other than target stays usable, so a
// swap can never degrade the last one. p.mu held.
func (p *Pool) hasStandbyLocked(target *Exit) bool {
	for _, e := range p.exits {
		if e != target && p.usableLocked(e) {
			return true
		}
	}
	return false
}

// Swap rotates exactly one exit: it stops handing that exit to new requests, lets
// its live streams finish (best effort, bounded by drainTimeout) and re-enrolls
// only that exit. The other exits keep serving untouched, which is what
// RecycleAll cannot do: recycle replaces every exit and cuts the streams in
// flight, and it burns one enrollment per exit instead of one total.
//
// Empty targetID picks the exit carrying the most streams, because that is the
// egress most likely to be the one being rate-limited. Async: an accepted swap
// is recorded as a per-exit op, so a second swap on the SAME exit is refused with
// "swap_in_progress" while a swap on a different exit runs in parallel. Returns
// a reason of "unknown_exit", "no_standby" or "swap_in_progress" when nothing
// ran.
func (p *Pool) Swap(targetID, mode string) (started bool, status map[string]any, reason string) {
	if !validSwapMode(mode) {
		return false, p.Status(), "invalid_mode"
	}
	p.mu.Lock()
	var target *Exit
	if targetID == "" {
		for _, e := range p.exits {
			if !p.usableLocked(e) || p.ops[e] != nil {
				continue
			}
			if target == nil || e.streams > target.streams {
				target = e
			}
		}
		if target == nil {
			// Every exit is already draining or busy: never invent a target.
			s := p.statusLocked()
			p.mu.Unlock()
			return false, s, "no_standby"
		}
	} else {
		for _, e := range p.exits {
			if e.ID == targetID {
				target = e
				break
			}
		}
		if target == nil {
			s := p.statusLocked()
			p.mu.Unlock()
			return false, s, "unknown_exit"
		}
		if p.ops[target] != nil {
			s := p.statusLocked()
			s["target"] = target.ID
			p.mu.Unlock()
			return false, s, "swap_in_progress"
		}
	}

	if !p.usableLocked(target) || !p.hasStandbyLocked(target) {
		s := p.statusLocked()
		s["target"] = target.ID
		p.mu.Unlock()
		return false, s, "no_standby"
	}

	target.draining = true
	p.ops[target] = &exitOp{kind: opSwap, mode: mode, target: target}
	p.recountLocked()
	s := p.statusLocked()
	s["target"] = target.ID
	p.mu.Unlock()

	log.Printf("WARP swap requested for %s (mode=%s)", target.ID, effectiveSwapMode(mode))
	go p.completeOp(target)
	return true, s, ""
}

// effectiveSwapMode resolves the mode an op runs with: an empty mode is the
// default, make-before-break.
func effectiveSwapMode(mode string) string {
	if mode == "" {
		return SwapModeMakeBeforeBreak
	}
	return mode
}

// completeOp finishes one per-exit operation. Make-before-break (the default)
// enrolls the replacement first and retires the old exit after it drains;
// drain-then-enroll retires first and re-enrolls in place. The op lives per
// exit, so other exits keep running their own.
func (p *Pool) completeOp(target *Exit) {
	p.mu.Lock()
	op := p.ops[target]
	kind, mode := opSwap, ""
	if op != nil {
		kind, mode = op.kind, op.mode
	}
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		delete(p.ops, target)
		p.recountLocked()
		recycleDone := kind == opRecycle && !p.recyclingLocked()
		p.mu.Unlock()
		if recycleDone {
			log.Print("WARP pool recycle complete: fresh egress addresses enrolled")
		}
	}()

	if effectiveSwapMode(mode) == SwapModeMakeBeforeBreak {
		p.swapMakeBeforeBreak(target)
		return
	}

	if !p.waitDrained(target) {
		log.Printf("WARP pool closed: swap for %s aborted", target.ID)
		return
	}
	log.Printf("WARP swap for %s: drained, re-enrolling that exit only", target.ID)
	p.replaceExit(target)
}

// swapMakeBeforeBreak admits a freshly enrolled replacement BEFORE retiring the
// target, so a live stream keeps its tunnel until the new exit is already up.
// The target is already draining (no new requests), the other exits cover
// capacity while the replacement registers, and a failed enrollment aborts the
// swap without touching the old exit.
func (p *Pool) swapMakeBeforeBreak(target *Exit) {
	// The exit being replaced keeps its tunnel while it drains, so its current
	// egress IP can be probed: a candidate that would come back on the same IP
	// is not a rotation.
	oldIP := p.probeEgress(target)

	// With a hot reserve available, promotion is the replacement: it is already
	// enrolled and healthy, so the swap finishes without an enrollment on the
	// critical path. The reserve still has to prove its egress changed before
	// the old exit is cut.
	p.mu.Lock()
	reserve := p.takeStandbyLocked()
	p.mu.Unlock()
	if reserve != nil {
		ip, err := p.verifyEgress(reserve)
		if err == nil && (oldIP == "" || ip != oldIP) {
			p.mu.Lock()
			if p.closedLocked() {
				p.mu.Unlock()
				if reserve.Tunnel() != nil {
					reserve.Tunnel().Close()
				}
				return
			}
			p.exits = append(p.exits, reserve)
			p.recountLocked()
			p.signalWakeLocked() // replenish the reserve in the background
			p.mu.Unlock()
			log.Printf("WARP swap for %s: promoted standby %s; draining the old exit", target.ID, reserve.ID)
			if !p.waitDrained(target) {
				return
			}
			p.retireExit(target)
			p.recordRotation(target, reserve, oldIP, ip, nil)
			return
		}
		reason := rejectionVerifyFailed
		if err == nil {
			reason = rejectionSameIP
		}
		p.rejectCandidate(target, reserve, ip, reason)
		// The reserve was discarded: replenish the reserve set in the background.
		p.mu.Lock()
		p.recountLocked()
		p.signalWakeLocked()
		p.mu.Unlock()
	}

	ctx, cancel := context.WithTimeout(context.Background(), registrationTimeout)
	replacement, err := p.buildExit(ctx)
	cancel()
	if err != nil {
		p.abortSwap(target, err)
		return
	}

	ip, verr := p.verifyEgress(replacement)
	if verr != nil {
		p.rejectCandidate(target, replacement, ip, rejectionVerifyFailed)
		return
	}
	if oldIP != "" && ip == oldIP {
		p.rejectCandidate(target, replacement, ip, rejectionSameIP)
		return
	}

	p.mu.Lock()
	if p.closedLocked() {
		p.mu.Unlock()
		if replacement.Tunnel() != nil {
			replacement.Tunnel().Close()
		}
		return
	}
	p.exits = append(p.exits, replacement)
	p.recountLocked()
	p.mu.Unlock()
	log.Printf("WARP swap for %s: replacement %s ready (egress verified); draining the old exit", target.ID, replacement.ID)

	if !p.waitDrained(target) {
		return
	}
	p.retireExit(target)
	p.recordRotation(target, replacement, oldIP, ip, nil)
}

// recordRotation publishes the last completed verified rotation (S5) as
// top-level last_rotation in /health. A trace that could not observe an IP is
// published as null, never as an empty string; exit_before is only present when
// the exit id changed.
func (p *Pool) recordRotation(before, after *Exit, ipBefore, ipAfter string, retryAfter *int64) {
	ipPtr := func(ip string) *string {
		if ip == "" {
			return nil
		}
		return &ip
	}
	beforeID := ""
	if before != nil {
		beforeID = before.ID
	}
	rot := &exitRotation{
		IPBefore:   ipPtr(ipBefore),
		IPAfter:    ipPtr(ipAfter),
		RetryAfter: retryAfter,
		At:         time.Now().Unix(),
		Exit:       after.ID,
	}
	if beforeID != after.ID {
		rot.ExitBefore = beforeID
	}
	p.mu.Lock()
	p.lastRotation = rot
	p.mu.Unlock()
}

// TracksExitHistory reports that this pool publishes last_rotation in /health.
// The WireGuard pool does not implement it, so capabilities.exits_history is
// declared for MASQUE only.
func (p *Pool) TracksExitHistory() bool { return true }

// Rejection reasons published in /health last_rejected. They are connection
// health verdicts only; the proxy knows nothing about quota.
const (
	rejectionSameIP       = "same_ip"
	rejectionVerifyFailed = "verify_failed"
)

// probeEgress returns the exit's current egress IP, or "" when it cannot be
// determined. Best effort: an unknown old IP only skips the same_ip check.
func (p *Pool) probeEgress(e *Exit) string {
	ctx, cancel := context.WithTimeout(context.Background(), traceTimeout)
	defer cancel()
	ip, err := p.verify(ctx, e)
	if err != nil {
		return ""
	}
	return ip
}

// verifyEgress asks the verifier which IP the exit egresses from right now.
func (p *Pool) verifyEgress(e *Exit) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), traceTimeout)
	defer cancel()
	ip, err := p.verify(ctx, e)
	if err != nil {
		return ip, err
	}
	if ip == "" {
		return "", ErrNoEgressIP
	}
	return ip, nil
}

// rejectCandidate records the refusal, closes the candidate tunnel and puts the
// target back into service. Only egress health is judged here (same_ip,
// verify_failed); any quota or burned-address policy lives in the control plane.
func (p *Pool) rejectCandidate(target, candidate *Exit, ip, reason string) {
	p.mu.Lock()
	p.lastRejected = &swapRejection{
		Exit:   target.ID,
		IP:     ip,
		Reason: reason,
		At:     time.Now().Unix(),
	}
	failed := !target.Cooldown.IsZero()
	if !failed {
		target.draining = false
	}
	p.recountLocked()
	p.mu.Unlock()

	candidateID := ""
	if candidate != nil {
		candidateID = candidate.ID
		if candidate.Tunnel() != nil {
			candidate.Tunnel().Close()
		}
	}
	log.Printf("WARP swap for %s rejected candidate %s: %s (ip=%q)", target.ID, candidateID, reason, ip)
	if failed {
		go p.replaceExit(target)
	}
}

// VerifiesSwapCandidate reports that this pool checks a swap candidate's egress
// (same_ip / verify_failed) before retiring the exit it replaces. The WireGuard
// pool does not implement it, so /health declares swap_verified for MASQUE only.
func (p *Pool) VerifiesSwapCandidate() bool { return true }

// abortSwap puts the target back into service when the replacement could not be
// enrolled: its tunnel is intact, so the swap simply does not happen. If the
// target died during the attempt its cooldown stays and the normal replacement
// path heals the pool.
func (p *Pool) abortSwap(target *Exit, err error) {
	p.mu.Lock()
	failed := !target.Cooldown.IsZero()
	if !failed {
		target.draining = false
	}
	p.recountLocked()
	p.mu.Unlock()
	log.Printf("WARP swap for %s aborted, replacement enrollment failed: %v", target.ID, err)
	if failed {
		go p.replaceExit(target)
	}
}

// retireExit closes the drained target and drops it from the pool, leaving its
// already-enrolled replacement in place.
func (p *Pool) retireExit(target *Exit) {
	if target.Tunnel() != nil {
		target.Tunnel().Close()
	}
	p.mu.Lock()
	for i, e := range p.exits {
		if e == target {
			p.exits = append(p.exits[:i], p.exits[i+1:]...)
			break
		}
	}
	p.recountLocked()
	p.mu.Unlock()
	log.Printf("WARP exit retired after swap: %s", target.ID)
}

// waitDrained blocks until target has no live streams, the drain deadline passes
// (a stream that never ends must not pin the slot forever), or the pool closes.
// It reports false only when the pool is closing.
func (p *Pool) waitDrained(target *Exit) bool {
	deadline := time.Now().Add(drainTimeout)
	for {
		p.mu.Lock()
		streams := target.streams
		p.mu.Unlock()
		switch {
		case streams == 0:
			return true
		case time.Now().After(deadline):
			log.Printf("WARP swap for %s: drain timed out with %d stream(s) still open; closing anyway", target.ID, streams)
			return true
		}
		select {
		case <-p.stopped:
			return false
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// completeRemove finishes one remove op: with drain=true it waits for the exit's
// live streams first (bounded by drainTimeout); with drain=false it cuts only
// that exit's streams immediately. Either way it closes that tunnel, frees the
// slot and drops the op so the reconciler can re-check the desired membership.
func (p *Pool) completeRemove(target *Exit, drain bool) {
	if drain {
		if !p.waitDrained(target) {
			return // pool closing: Close tears every tunnel down
		}
	}
	p.retireExit(target)
	p.mu.Lock()
	delete(p.ops, target)
	p.recountLocked()
	p.signalWakeLocked()
	p.mu.Unlock()
	log.Printf("WARP exit removed: %s (drain=%v)", target.ID, drain)
}

// AddExits grows the desired membership by count. The new desired is persisted
// BEFORE the pool mutates memory: a failed save answers state_write_failed and
// leaves the pool untouched. The enrollment itself is async (the reconciler
// does it); the new exit shows up in the status once enrolled.
func (p *Pool) AddExits(count int) (requested, desired int, reason string) {
	if count < 1 || count > MaxPoolSize {
		return 0, 0, "invalid_count"
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	newDesired := p.desired + count
	if newDesired > MaxPoolSize {
		return 0, p.desired, "invalid_count"
	}
	if p.membership != nil {
		if err := p.membership.Save(newDesired); err != nil {
			log.Printf("WARP membership write failed: %v", err)
			return 0, p.desired, "state_write_failed"
		}
	}
	p.desired = newDesired
	p.signalWakeLocked()
	log.Printf("WARP membership add: requested=%d desired=%d", count, p.desired)
	return count, p.desired, ""
}

// RemoveExit takes one exit out of the membership: it stops serving new work,
// drains its live streams (or cuts them when drain=false), then retires the slot
// and decreases desired. The new desired is persisted BEFORE the exit is marked
// removing; a failed save leaves the pool unchanged.
func (p *Pool) RemoveExit(id string, drain bool) (desired int, reason string) {
	p.mu.Lock()
	var target *Exit
	for _, e := range p.exits {
		if e.ID == id {
			target = e
			break
		}
	}
	if target == nil {
		p.mu.Unlock()
		return p.desiredNow(), "unknown_exit"
	}
	if p.ops[target] != nil {
		p.mu.Unlock()
		return p.desiredNow(), "op_in_progress"
	}
	// Never remove down to zero, and never remove the last usable exit.
	if p.desired <= 1 || (p.usableLocked(target) && !p.hasStandbyLocked(target)) {
		p.mu.Unlock()
		return p.desiredNow(), "no_standby"
	}
	newDesired := p.desired - 1
	if p.membership != nil {
		if err := p.membership.Save(newDesired); err != nil {
			log.Printf("WARP membership write failed: %v", err)
			p.mu.Unlock()
			return p.desiredNow(), "state_write_failed"
		}
	}
	p.desired = newDesired
	target.removing = true
	p.ops[target] = &exitOp{kind: opRemove, target: target}
	p.recountLocked()
	snapshot := p.desired
	p.mu.Unlock()
	log.Printf("WARP membership remove requested: %s (desired=%d drain=%v)", id, snapshot, drain)
	go p.completeRemove(target, drain)
	return snapshot, ""
}

// desiredNow reads the desired membership under the lock (rejections keep the
// lock-free path out of AddExits/RemoveExit).
func (p *Pool) desiredNow() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.desired
}

// rotateKey re-enrolls an exit's tunnel against its EXISTING registration:
// NewMasqueTunnel PATCHes a fresh EC key over /reg/<deviceID> (no POST /reg, no
// new device, so the egress IP stays) and dials a fresh QUIC session on it.
func (p *Pool) rotateKey(ctx context.Context, e *Exit) (*Tunnel, error) {
	if e.deviceID == "" || e.token == "" {
		return nil, fmt.Errorf("exit %s has no registration credentials to rekey", e.ID)
	}
	cfg := WireGuardConfig{DeviceID: e.deviceID, Token: e.token}
	return NewMasqueTunnel(ctx, cfg, "", p.config.Resolver)
}

// Rekey rotates one exit's device key over its existing Cloudflare
// registration, keeping the exit id and its egress IP. Accepted asynchronously:
// started is true only for the call that launched the op, while a duplicate
// that arrives in flight is still accepted (202) without duplicating work.
// Reasons: "unknown_exit", "op_in_progress" (a swap or remove owns the exit),
// "no_standby" (the exit is not usable right now).
func (p *Pool) Rekey(id string) (started bool, desired int, reason string) {
	p.mu.Lock()
	var target *Exit
	for _, e := range p.exits {
		if e.ID == id {
			target = e
			break
		}
	}
	if target == nil {
		d := p.desired
		p.mu.Unlock()
		return false, d, "unknown_exit"
	}
	if op := p.ops[target]; op != nil {
		if op.kind == opRekey {
			// Duplicate in flight: accepted without duplicating work.
			d := p.desired
			p.mu.Unlock()
			return false, d, ""
		}
		d := p.desired
		p.mu.Unlock()
		return false, d, "op_in_progress"
	}
	if !p.usableLocked(target) {
		d := p.desired
		p.mu.Unlock()
		return false, d, "no_standby"
	}
	target.rekeying = true
	p.ops[target] = &exitOp{kind: opRekey, target: target}
	p.rekeyState = "rekeying"
	p.rekeyAt = time.Now()
	p.recountLocked()
	d := p.desired
	p.mu.Unlock()
	log.Printf("WARP rekey requested for %s", target.ID)
	go p.completeRekey(target)
	return true, d, ""
}

// completeRekey finishes one rekey op: it prepares the new tunnel for the SAME
// device while the old one keeps serving, then drains the live streams (120s
// cap) and swaps the tunnel under the lock, closing the old one afterwards. A
// failed rotation leaves the old tunnel intact.
func (p *Pool) completeRekey(target *Exit) {
	outcome := "failed"
	defer func() {
		p.mu.Lock()
		delete(p.ops, target)
		target.rekeying = false
		still := false
		for _, op := range p.ops {
			if op.kind == opRekey {
				still = true
				break
			}
		}
		if still {
			p.rekeyState = "rekeying"
		} else {
			p.rekeyState = outcome
		}
		p.rekeyAt = time.Now()
		p.recountLocked()
		p.mu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), registrationTimeout)
	tunnel, err := p.rekey(ctx, target)
	cancel()
	if err != nil {
		log.Printf("WARP rekey for %s failed: %v", target.ID, err)
		return
	}

	// Same exit, same egress IP: the verified rotation history still records a
	// rekey (ip_before == ip_after) when the traces can observe both sides.
	oldIP := p.probeEgress(target)

	p.mu.Lock()
	if p.closedLocked() || p.ops[target] == nil {
		p.mu.Unlock()
		if tunnel != nil {
			tunnel.Close()
		}
		return
	}
	// New tunnel is ready: stop handing the exit new work while its live
	// streams finish on the old tunnel, then install the new one.
	target.draining = true
	p.recountLocked()
	p.mu.Unlock()

	if !p.waitDrained(target) {
		if tunnel != nil {
			tunnel.Close()
		}
		return
	}

	p.mu.Lock()
	old := target.tunnel
	target.tunnel = tunnel
	target.draining = false
	target.EnrolledAt = time.Now()
	p.recountLocked()
	p.mu.Unlock()

	// Fresh trace after the rotation: /exits must not keep reporting an IP
	// observed before the key changed.
	target.invalidateTraceCache()
	if old != nil {
		old.Close()
	}
	newIP := p.probeEgress(target)
	p.recordRotation(target, target, oldIP, newIP, nil)
	outcome = "done"
	log.Printf("WARP rekey for %s done: device key rotated on the same registration (same egress IP)", target.ID)
}

// RekeyStatus reports the pool-wide state of the last rekey operation: idle
// before any, rekeying while one is in flight, done or failed after the last
// transition, with the epoch-second timestamp of that transition.
func (p *Pool) RekeyStatus() (state string, at int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	state = p.rekeyState
	if state == "" {
		state = "idle"
	}
	return state, epochSec(p.rekeyAt)
}

func (p *Pool) createExit(ctx context.Context) (*Exit, error) {
	ctx, cancel := context.WithTimeout(ctx, registrationTimeout)
	defer cancel()

	cfg, err := RegisterDevice(ctx, p.config.Resolver)
	if err != nil {
		return nil, fmt.Errorf("register device: %w", err)
	}

	// MASQUE is the default egress (WireGuard is DPI-blocked on many ISPs).
	tunnel, err := NewMasqueTunnel(ctx, cfg, "", p.config.Resolver)
	if err != nil {
		return nil, fmt.Errorf("create masque tunnel: %w", err)
	}

	exit := &Exit{
		ID:         fmt.Sprintf("warp-%x", time.Now().UnixNano()),
		PrivateKey: cfg.PrivateKey,
		Endpoint:   cfg.Endpoint,
		IPv6:       cfg.ClientIPv6,
		CreatedAt:  time.Now(),
		EnrolledAt: time.Now(),
		deviceID:   cfg.DeviceID,
		token:      cfg.Token,
	}
	exit.SetTunnel(tunnel)

	// A dead MASQUE session must fail this exit immediately (auto-replace):
	// otherwise requests queue on a zombie tunnel until the dial times out.
	tunnel.SetOnDead(func(reason string) {
		p.Fail(exit, reason)
	})

	return exit, nil
}

// Recycle re-enrolls every exit so all tunnels get fresh WARP egress IPs.
// It is a concurrent fan-out of per-exit ops: every eligible exit gets its own
// op and drains on its own clock, so two different exits can be operated at the
// same time. Idempotent: a second call while a recycle is in flight just reports
// the in-flight state and never duplicates the (rate-limited) enrollment work.
// Returns started=true if a new cycle started, plus the current Status snapshot
// either way; Status carries "recycling" for the caller.
func (p *Pool) RecycleAll() (started bool, status map[string]any) {
	p.mu.Lock()
	if p.recyclingLocked() {
		s := p.statusLocked()
		p.mu.Unlock()
		return false, s
	}
	targets := make([]*Exit, 0, len(p.exits))
	for _, e := range p.exits {
		if e == nil || !e.Cooldown.IsZero() || e.removing || p.ops[e] != nil {
			// Already cooling down (its replacement is running), being removed
			// or already carrying an op: never duplicate work.
			continue
		}
		targets = append(targets, e)
	}
	for _, e := range targets {
		e.draining = true
		p.ops[e] = &exitOp{kind: opRecycle, target: e}
	}
	p.recountLocked()
	snapshot := p.statusLocked()
	p.mu.Unlock()
	if len(targets) == 0 {
		return false, snapshot
	}
	for _, t := range targets {
		go p.completeOp(t)
	}
	return true, snapshot
}

// recyclingLocked reports whether a recycle is in flight. p.mu held.
func (p *Pool) recyclingLocked() bool {
	for _, op := range p.ops {
		if op.kind == opRecycle {
			return true
		}
	}
	return false
}

func (p *Pool) Status() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.statusLocked()
}

// stateLocked nombra el estado de la exit. Debe llamarse con Pool.mu tomado.
//
// Los valores son parte del contrato con el plano de control, que los mapea sin
// traducir, y coinciden con los que siempre viajaron embebidos en /health.
// Precedencia: removing > draining > cooldown > starting > in_use > healthy.
func (e *Exit) stateLocked() string {
	switch {
	case e.removing:
		return "removing"
	// draining va primero: un swap en vuelo es el hecho dominante, y el consumidor
	// infiere "swap en progreso" de este estado. Si el túnel de la exit drenante
	// muere a mitad del swap, cooldown no debe taparlo.
	case e.draining:
		return "draining"
	case !e.Cooldown.IsZero():
		return "cooldown"
	case e.Tunnel() == nil:
		return "starting"
	case e.streams > 0:
		return "in_use"
	}
	return "healthy"
}

// statusLocked arma el estado del pool. Debe llamarse con p.mu ya tomado.
func (p *Pool) statusLocked() map[string]any {
	// MUST be called with p.mu already held. Do not lock here.
	exits := make([]string, len(p.exits))
	for i, e := range p.exits {
		// Formato INTACTO y por contrato: el plano de control lo parsea
		// (relay.mjs warpExitSnapshot) y de él salen la atribución por served y
		// la detección de rotación. La versión estructurada vive en GET /exits;
		// no cambiar esta forma.
		exits[i] = fmt.Sprintf("%s (%s, served=%d, streams=%d)", e.ID, e.stateLocked(), e.servedCount(), e.streams)
	}

	standby := make([]string, len(p.standby))
	for i, e := range p.standby {
		standby[i] = fmt.Sprintf("%s (%s, served=%d, streams=%d)", e.ID, e.stateLocked(), e.servedCount(), e.streams)
	}

	out := map[string]any{
		"pool_size":    p.config.PoolSize,
		"desired":      p.desired,
		"starting":     p.starting,
		"recycling":    p.recyclingLocked(),
		"active":       len(p.exits),
		"healthy":      p.healthy,
		"cooling_down": p.coolingDown,
		"exits":        exits,
		"standby":      standby,
	}
	if p.lastRejected != nil {
		out["last_rejected"] = map[string]any{
			"exit":   p.lastRejected.Exit,
			"ip":     p.lastRejected.IP,
			"reason": p.lastRejected.Reason,
			"at":     p.lastRejected.At,
		}
	}
	if p.lastRotation != nil {
		rot := map[string]any{
			"ip_before":   nil,
			"ip_after":    nil,
			"retry_after": nil,
			"at":          p.lastRotation.At,
			"exit":        p.lastRotation.Exit,
		}
		if p.lastRotation.IPBefore != nil {
			rot["ip_before"] = *p.lastRotation.IPBefore
		}
		if p.lastRotation.IPAfter != nil {
			rot["ip_after"] = *p.lastRotation.IPAfter
		}
		if p.lastRotation.RetryAfter != nil {
			rot["retry_after"] = *p.lastRotation.RetryAfter
		}
		if p.lastRotation.ExitBefore != "" {
			rot["exit_before"] = p.lastRotation.ExitBefore
		}
		out["last_rotation"] = rot
	}
	return out
}

func (p *Pool) Close() {
	p.closeOnce.Do(func() { close(p.stopped) })
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, e := range p.exits {
		if e.Tunnel() != nil {
			e.Tunnel().Close()
		}
	}
	for _, e := range p.standby {
		if e != nil && e.Tunnel() != nil {
			e.Tunnel().Close()
		}
	}
	p.exits = nil
	p.standby = nil
	p.recountLocked()
}
