package warp

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

type Exit struct {
	ID         string
	PrivateKey string
	Endpoint   string
	IPv6       string
	CreatedAt  time.Time
	// EnrolledAt is when this exit's enrollment (register + tunnel) completed.
	// /exits publishes it so the control plane can tell a freshly enrolled exit
	// from an older one without inferring it from the trace cache.
	EnrolledAt time.Time
	Cooldown   time.Time
	InUse      bool
	streams    int // active conns THROUGH the exit; also the swap drain signal
	// draining marks an exit that must take no new work because a per-exit swap
	// is in flight: its live streams keep running, then it is re-enrolled.
	// Guarded by Pool.mu.
	draining bool
	// removing marks an exit being taken out of the membership: it stops serving
	// new work and is retired (after draining) once its op finishes. Guarded by
	// Pool.mu.
	removing bool
	// rekeying marks an exit whose device-key rotation is in flight. Guarded by
	// Pool.mu and published as rekeying:true in /exits.
	rekeying bool
	// errorClass and retryAfterSeconds classify why this exit is failing (the
	// runtime failure that put it in cooldown, or the registration failure that
	// kept its replacement from coming up). Only exposed while the exit is not
	// healthy: /exits publishes error_class "" for a healthy exit. Guarded by
	// Pool.mu.
	errorClass        string
	retryAfterSeconds int64
	// deviceID and token are the Cloudflare registration this exit belongs to.
	// Rekey PATCHes a new key over that SAME registration (no new enrollment,
	// so the egress IP and the exit id do not change). Never published, never
	// logged, never serialized.
	deviceID string
	token    string

	// served counts the CONNECT tunnels this exit established. Monotonic and never
	// reset, so a client whose HTTP stack hides the CONNECT reply can still
	// attribute an upstream failure by diffing /health around one attempt: the
	// exit whose served went up is the one that carried it. Atomic, because the
	// proxy increments it without holding Pool.mu.
	served     int64
	InUseSince time.Time
	tunnel     *Tunnel

	// obs cachea el último trace de egreso de ESTA exit y obsMu serializa el
	// trace sobre ella: ver ObserveEgressIP. Nunca se toma con Pool.mu tomado.
	obsMu sync.Mutex
	obs   egressObservation
}

func (e *Exit) Tunnel() *Tunnel {
	return e.tunnel
}

func (e *Exit) SetTunnel(t *Tunnel) {
	e.tunnel = t
}

func (e *Exit) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if e.tunnel == nil {
		return nil, ErrNoTunnel
	}
	return e.tunnel.DialContext(ctx, network, addr)
}

type PoolConfig struct {
	PoolSize int
	Stack    string
	// Desired overrides PoolSize as the initial desired membership (loaded from
	// membership.json). Zero keeps PoolSize.
	Desired int
	// Membership persists add/remove changes. nil keeps membership in memory
	// only (tests, and stacks without persistence).
	Membership MembershipStore
	// Standby is how many enrolled, healthy reserves to keep out of traffic
	// (hot reserves). 0 disables them.
	Standby int
	// Resolver, when set, is used for every outbound hostname lookup: the
	// control plane (registration, enrollment) and CONNECT targets. nil keeps
	// the platform resolver, which is today's behaviour for every config that
	// does not set one.
	Resolver *net.Resolver
}

type WireGuardConfig struct {
	PrivateKey    string
	PeerPublicKey string
	Endpoint      string
	ClientIPv4    string
	ClientIPv6    string
	Reserved      []int
	// MASQUE enrollment data (valid after RegisterDevice).
	Token    string
	DeviceID string
}

var (
	ErrNotImplemented  = NewError("not implemented")
	ErrWarpUnavailable = NewError("WARP egress unavailable")
	ErrNoTunnel        = NewError("no tunnel available")
	ErrNoHealthyExit   = NewError("no healthy WARP exit available")
	ErrNoEgressIP      = NewError("egress trace returned no IP")
)

type warpError string

func NewError(msg string) error   { return warpError(msg) }
func (e warpError) Error() string { return string(e) }

// servedCount reports the monotonic CONNECT count this exit established, for
// /health. Safe without Pool.mu: the counter is atomic.
func (e *Exit) servedCount() int64 { return atomic.LoadInt64(&e.served) }

// noteServed records that this exit established one CONNECT tunnel.
func (e *Exit) noteServed() { atomic.AddInt64(&e.served, 1) }
