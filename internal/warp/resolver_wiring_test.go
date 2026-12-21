package warp

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"
)

// startCountingFakeDNS is startFakeDNS plus a query counter. The counter is what
// makes "the configured server was/was not consulted" assertable: a name that
// never resolves cannot detect a lookup that went to the wrong server, so the
// negative form needs to count instead of comparing answers.
func startCountingFakeDNS(t *testing.T, answer netip.Addr) (string, *atomic.Int64) {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake dns: %v", err)
	}
	t.Cleanup(func() { pc.Close() })

	var queries atomic.Int64
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			queries.Add(1)
			if resp := fakeDNSResponse(buf[:n], answer); resp != nil {
				_, _ = pc.WriteTo(resp, from)
			}
		}
	}()
	return pc.LocalAddr().String(), &queries
}

// RegisterDevice is what the pool calls to bring a device up, and with the seam
// in place it is the first lookup of the whole program. Exercising only
// resolveTarget would leave the control-plane half of the contract unproved, so
// this test drives the real function: the fake server answers every A query with
// a loopback address nothing listens on, which means the POST dies at connect
// time and no traffic ever reaches Cloudflare.
func TestRegisterDeviceUsesConfiguredResolver(t *testing.T) {
	// The configured client clones http.DefaultTransport, so it honors the proxy
	// environment. Clearing it keeps the dial on the resolver under test.
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("NO_PROXY", "*")

	answer := netip.MustParseAddr("127.0.0.9")
	addr, queries := startCountingFakeDNS(t, answer)

	resolver, err := NewResolver(addr)
	if err != nil {
		t.Fatalf("NewResolver(%q): %v", addr, err)
	}
	if resolver == nil {
		t.Fatal("NewResolver returned nil for a configured server")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// The POST is expected to fail: the fake server hands back an address with
	// no listener behind it. The assertion is about where the lookup went.
	if _, err := RegisterDevice(ctx, resolver); err == nil {
		t.Fatal("RegisterDevice succeeded against a dead loopback address")
	}
	if got := queries.Load(); got == 0 {
		t.Fatalf("RegisterDevice never queried the configured DNS server at %s: the control-plane client ignored the resolver", addr)
	}
}

// With no resolver installed the tunnel must never reach the configured-server
// path. Counting queries makes that observable; the answer-comparing form could
// not, because a .invalid name never resolves either way.
func TestResolveTargetWithoutResolverNeverQueriesConfiguredServer(t *testing.T) {
	answer := netip.MustParseAddr("127.0.0.9")
	addr, queries := startCountingFakeDNS(t, answer)

	resolver, err := NewResolver(addr)
	if err != nil {
		t.Fatalf("NewResolver(%q): %v", addr, err)
	}
	if resolver == nil {
		t.Fatal("NewResolver returned nil for a configured server")
	}

	// The configured resolver exists but is deliberately not installed on the
	// tunnel: this is the no-resolver configuration every current config gets.
	tun := &Tunnel{}
	if _, err := tun.resolveTarget(context.Background(), "target-seam.invalid:443"); err == nil {
		t.Log("platform resolver answered a .invalid name; the query count below is the assertion that matters")
	}

	if got := queries.Load(); got != 0 {
		t.Fatalf("tunnel queried the configured DNS server %s %d time(s) with no resolver installed", addr, got)
	}
}

// A configured server that accepts the datagram and then says nothing must not
// stall a lookup. UDP has no handshake, so the dial timeout alone bounds nothing
// here: the response read is the step that hangs, and only a connection deadline
// stops it. The bounded read below is that deadline, observed from outside.
func TestDialResolverBoundsABlackHoledUDPExchange(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen black hole: %v", err)
	}
	t.Cleanup(func() { pc.Close() })
	// Drain and ignore: the server never answers, which is the black hole.
	go func() {
		buf := make([]byte, 512)
		for {
			if _, _, err := pc.ReadFrom(buf); err != nil {
				return
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	conn, err := dialResolver(ctx, "udp", pc.LocalAddr().String())
	if err != nil {
		t.Fatalf("dialResolver: %v", err)
	}
	defer conn.Close()

	if _, err := conn.Write([]byte("query")); err != nil {
		t.Fatalf("write: %v", err)
	}
	start := time.Now()
	_, readErr := conn.Read(make([]byte, 512))
	elapsed := time.Since(start)

	var netErr net.Error
	if !errors.As(readErr, &netErr) || !netErr.Timeout() {
		t.Fatalf("read error = %v, want a timeout from the connection deadline", readErr)
	}
	if elapsed > resolverDialTimeout+3*time.Second {
		t.Fatalf("read timed out after %s, want about %s", elapsed, resolverDialTimeout)
	}
	if elapsed < resolverDialTimeout/2 {
		t.Fatalf("read timed out after %s, too early for the %s deadline", elapsed, resolverDialTimeout)
	}
}

// NewMasqueTunnel is the constructor the pool actually uses, and its first act is
// enrollment. Proving that enrollment goes to the configured server closes the
// first half of the propagation the review found untested: if the constructor
// dropped or ignored the resolver it receives, this lookup would go to the
// platform resolver and the fake server would see nothing.
//
// The device id/token are invented on purpose: the point is where the lookup
// goes, and the request is expected to die at connect, never at Cloudflare.
func TestNewMasqueTunnelEnrollsThroughConfiguredResolver(t *testing.T) {
	answer := netip.MustParseAddr("127.0.0.9")
	addr, queries := startCountingFakeDNS(t, answer)

	resolver, err := NewResolver(addr)
	if err != nil {
		t.Fatalf("NewResolver(%q): %v", addr, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cfg := WireGuardConfig{DeviceID: "test-device", Token: "test-token"}
	if _, err := NewMasqueTunnel(ctx, cfg, "", resolver); err == nil {
		t.Fatal("NewMasqueTunnel succeeded against a dead loopback address")
	}
	if got := queries.Load(); got == 0 {
		t.Fatalf("NewMasqueTunnel never queried the configured DNS server at %s: enrollment ignored the resolver", addr)
	}
}
