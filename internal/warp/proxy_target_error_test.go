package warp

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Tests for the rule: a dial failure caused by the requested destination
// itself (unresolvable name, IPv4 literal on an IPv6-only stack, malformed
// host/port) is never evidence about the exit's health. Blaming the exit for it
// puts a healthy exit in a 30 minute cooldown and burns one WARP device
// enrollment replacing it, which is what drove the measured 201 enrolls / 191
// replacements churn on the live pool.

// TestUnreachableTargetDoesNotBlameTheExit drives both proxy paths with a real
// Tunnel in ipv6-only mode and an IPv4 literal target: the dial fails before
// any traffic enters the tunnel, so the client gets 502 and the pool is left
// alone.
func TestUnreachableTargetDoesNotBlameTheExit(t *testing.T) {
	tun := &Tunnel{defaultIPv6: true}
	exit := &stubEgress{id: "warp-1270a0000001", dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
		return tun.DialContext(ctx, network, addr)
	}}

	t.Run("plain http", func(t *testing.T) {
		pool := &recordingPool{exit: exit}
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:443/", nil)
		rec := httptest.NewRecorder()

		ProxyHandlerEgress(pool)(rec, req)

		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadGateway)
		}
		if len(pool.failed) != 0 {
			t.Fatalf("exit was blamed %d time(s) for a destination the ipv6-only stack cannot dial: %v", len(pool.failed), pool.failed)
		}
	})

	t.Run("connect", func(t *testing.T) {
		pool := &recordingPool{exit: exit}
		req := httptest.NewRequest(http.MethodConnect, "http://127.0.0.1:443/", nil)
		req.Host = "127.0.0.1:443"
		rec := httptest.NewRecorder()

		handleConnect(rec, req, pool, pool)

		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadGateway)
		}
		if len(pool.failed) != 0 {
			t.Fatalf("exit was blamed %d time(s) for a destination the ipv6-only stack cannot dial: %v", len(pool.failed), pool.failed)
		}
	})
}

// TestUnresolvableTargetDoesNotBlameTheExit: the same rule for a name that
// does not resolve (the peer's own probe of api.ipify.org hit this path).
func TestUnresolvableTargetDoesNotBlameTheExit(t *testing.T) {
	tun := &Tunnel{
		resolver: &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
				return nil, fmt.Errorf("no dns in test")
			},
		},
	}
	exit := &stubEgress{id: "warp-1270a0000002", dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
		return tun.DialContext(ctx, network, addr)
	}}
	pool := &recordingPool{exit: exit}
	req := httptest.NewRequest(http.MethodGet, "http://api.ipify.org/", nil)
	rec := httptest.NewRecorder()

	ProxyHandlerEgress(pool)(rec, req)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadGateway)
	}
	if len(pool.failed) != 0 {
		t.Fatalf("exit was blamed %d time(s) for a name that did not resolve: %v", len(pool.failed), pool.failed)
	}
}

// TestConnectTunnelErrorStillBlamesTheExit is the guard on the other side: a
// genuine tunnel failure on a well-formed target still marks the exit failed,
// so the pool replaces it. The target rule must not silence this.
func TestConnectTunnelErrorStillBlamesTheExit(t *testing.T) {
	exit := &stubEgress{id: "warp-1270a0000003", dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
		return nil, fmt.Errorf("tunnel is down")
	}}
	pool := &recordingPool{exit: exit}
	req := httptest.NewRequest(http.MethodConnect, "http://example.com:443/", nil)
	req.Host = "example.com:443"
	rec := httptest.NewRecorder()

	handleConnect(rec, req, pool, pool)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadGateway)
	}
	if len(pool.failed) != 1 {
		t.Fatalf("exit blamed %d time(s), want exactly 1: a real tunnel failure must still count", len(pool.failed))
	}
}

// TestLoopbackTargetDoesNotBlameTheExit: a loopback destination (::1 here, which
// passes the IPv6-only stack filter and would otherwise fail inside netstack)
// is a client-side resolution error, never evidence about the exit.
func TestLoopbackTargetDoesNotBlameTheExit(t *testing.T) {
	tun := &Tunnel{defaultIPv6: true}
	exit := &stubEgress{id: "warp-1270a0000003", dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
		return tun.DialContext(ctx, network, addr)
	}}
	pool := &recordingPool{exit: exit}
	req := httptest.NewRequest(http.MethodConnect, "http://[::1]:443/", nil)
	req.Host = "[::1]:443"
	rec := httptest.NewRecorder()

	handleConnect(rec, req, pool, pool)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadGateway)
	}
	if len(pool.failed) != 0 {
		t.Fatalf("exit was blamed %d time(s) for a loopback destination: %v", len(pool.failed), pool.failed)
	}
}
