package warp

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"time"
)

// resolverDialTimeout bounds a single UDP/TCP exchange with the configured DNS
// server, so an unreachable server fails fast instead of hanging a dial.
const resolverDialTimeout = 5 * time.Second

// NewResolver builds the DNS resolver the binary uses for the control plane and
// for every CONNECT target. An empty addr returns (nil, nil): nil means "keep
// today's behaviour" (net.DefaultResolver / http.DefaultClient), so the
// no-config path stays byte-identical.
//
// The lookup is always the pure Go resolver (PreferGo) dialing addr directly:
// that is what makes a CGO_ENABLED=0 binary resolve on a host without
// /etc/resolv.conf. addr must be a literal host:port; a name would have to be
// resolved before it could be used, so it is rejected rather than silently
// falling back to the host resolver the setting exists to replace.
func NewResolver(addr string) (*net.Resolver, error) {
	if addr == "" {
		return nil, nil
	}
	server, err := netip.ParseAddrPort(addr)
	if err != nil {
		return nil, fmt.Errorf("dns server %q: %w", addr, err)
	}
	if server.Port() == 0 {
		return nil, fmt.Errorf("dns server %q: port must be 1-65535", addr)
	}
	if server.Addr().IsUnspecified() {
		return nil, fmt.Errorf("dns server %q: unspecified address %s", addr, server.Addr())
	}
	serverAddr := server.String()

	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			// The resolver asks for udp, and for tcp when a response was
			// truncated. Both go to the configured server; the address the
			// resolver passes is the one from resolv.conf, which is exactly
			// what this setting replaces.
			if network != "udp" && network != "tcp" {
				network = "udp"
			}
			d := net.Dialer{Timeout: resolverDialTimeout}
			return d.DialContext(ctx, network, serverAddr)
		},
	}, nil
}

// controlPlaneClient returns the HTTP client for the Cloudflare control-plane
// calls (registration, enrollment). A nil resolver returns http.DefaultClient
// itself, so an unconfigured binary keeps today's client exactly — including
// HTTP(S)_PROXY support.
func controlPlaneClient(resolver *net.Resolver) *http.Client {
	if resolver == nil {
		return http.DefaultClient
	}
	return &http.Client{Transport: controlPlaneTransport(resolver)}
}

// controlPlaneTransport clones http.DefaultTransport and replaces ONLY
// DialContext. Proxy (http.ProxyFromEnvironment), TLSHandshakeTimeout,
// IdleConnTimeout, ForceAttemptHTTP2, MaxIdleConns and every other default stay
// untouched; dropping Proxy would be a silent regression for anyone proxying.
func controlPlaneTransport(resolver *net.Resolver) *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if resolver == nil {
		return tr
	}
	// Same dial timeouts as the default transport: only the hostname lookup is
	// replaced, so the pure Go resolver asks the configured server.
	tr.DialContext = (&net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		Resolver:  resolver,
	}).DialContext
	return tr
}
