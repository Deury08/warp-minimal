package warp

import (
	"context"
	"net/netip"
	"testing"
)

// The CONNECT target lookup is the resolution point that fails silently: the
// pool can be full and /health green while every proxied hostname dies on the
// platform resolver. So the seam has to be proven here, not only at
// registration time, and it has to be proven to pass an address that only the
// configured server could produce.
func TestResolveTargetUsesConfiguredResolver(t *testing.T) {
	answer := netip.MustParseAddr("127.0.0.9")
	server := startFakeDNS(t, answer)

	resolver, err := NewResolver(server)
	if err != nil {
		t.Fatalf("NewResolver(%q): %v", server, err)
	}
	if resolver == nil {
		t.Fatal("NewResolver returned nil for a configured server")
	}

	tun := &Tunnel{resolver: resolver}
	got, err := tun.resolveTarget(context.Background(), "target-seam.invalid:443")
	if err != nil {
		t.Fatalf("resolveTarget with a configured resolver: %v", err)
	}
	if got.Addr() != answer || got.Port() != 443 {
		t.Fatalf("resolveTarget = %s, want %s:443", got, answer)
	}
}

// Without a configured resolver the tunnel must keep today's behaviour. The
// claim that is testable everywhere is narrower than "the lookup fails": the
// platform resolver may well answer anything in some environments. What must
// never happen is the tunnel consulting the configured-server path when none is
// configured, which the fake server's unique answer detects.
func TestResolveTargetWithoutResolverIgnoresConfiguredServer(t *testing.T) {
	answer := netip.MustParseAddr("127.0.0.9")
	server := startFakeDNS(t, answer)

	if resolver, err := NewResolver(""); err != nil || resolver != nil {
		t.Fatalf("NewResolver(\"\") = (%v, %v), want (nil, nil)", resolver, err)
	}

	tun := &Tunnel{}
	got, err := tun.resolveTarget(context.Background(), "target-seam.invalid:443")
	if err == nil && got.Addr() == answer {
		t.Fatalf("resolved %s with no resolver configured: the tunnel used the fake DNS server at %s", got, server)
	}
}
