package warp

import (
	"context"
	"encoding/binary"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
)

// startFakeDNS runs a throwaway UDP DNS server on 127.0.0.1:0 that answers
// every A query with answer and every other query with NOERROR/0 answers. It
// never touches the internet: it exists so a lookup can only succeed through
// the resolver under test.
func startFakeDNS(t *testing.T, answer netip.Addr) string {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake dns: %v", err)
	}
	t.Cleanup(func() { pc.Close() })

	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if resp := fakeDNSResponse(buf[:n], answer); resp != nil {
				_, _ = pc.WriteTo(resp, from)
			}
		}
	}()
	return pc.LocalAddr().String()
}

// fakeDNSResponse mirrors the query ID and question section and adds one A
// record for the invented name. Any unsupported qtype gets an empty answer, so
// the pure Go resolver falls back to the A query a test can predict.
func fakeDNSResponse(query []byte, answer netip.Addr) []byte {
	if len(query) < 12 {
		return nil
	}
	// Walk the QNAME labels to find the question section end.
	i := 12
	for i < len(query) {
		l := int(query[i])
		if l == 0 {
			i++
			break
		}
		i += 1 + l
	}
	if i+4 > len(query) {
		return nil
	}
	qtype := binary.BigEndian.Uint16(query[i : i+2])
	question := query[12 : i+4]

	answerA := qtype == 1 && answer.Is4()
	resp := make([]byte, 0, 12+len(question)+16)
	resp = append(resp, query[0], query[1]) // ID
	resp = append(resp, 0x81, 0x80)         // QR|RD, RA
	resp = append(resp, 0, 1)               // QDCOUNT
	if answerA {
		resp = append(resp, 0, 1) // ANCOUNT
	} else {
		resp = append(resp, 0, 0)
	}
	resp = append(resp, 0, 0, 0, 0) // NSCOUNT, ARCOUNT
	resp = append(resp, question...)
	if answerA {
		a := answer.As4()
		resp = append(resp, 0xC0, 0x0C, 0, 1, 0, 1) // pointer to QNAME, A, IN
		resp = append(resp, 0, 0, 0, 30)            // TTL
		resp = append(resp, 0, 4)                   // RDLENGTH
		resp = append(resp, a[:]...)
	}
	return resp
}

// TestNewResolverEmptyMeansTodaysBehaviour pins the empty-config path: no
// resolver and the plain http.DefaultClient, byte-identical to today.
func TestNewResolverEmptyMeansTodaysBehaviour(t *testing.T) {
	resolver, err := NewResolver("")
	if err != nil {
		t.Fatalf("NewResolver(%q) returned error: %v", "", err)
	}
	if resolver != nil {
		t.Fatalf("NewResolver(%q) = %#v, want nil", "", resolver)
	}
	if got := controlPlaneClient(nil); got != http.DefaultClient {
		t.Fatalf("controlPlaneClient(nil) = %p, want http.DefaultClient %p", got, http.DefaultClient)
	}
}

// TestNewResolverRejectsUnusableAddress pins the hard-fail rule: a DNS value
// without a port or not parseable as host:port is an error the caller reports,
// never a silent fallback to the host resolver.
func TestNewResolverRejectsUnusableAddress(t *testing.T) {
	for _, addr := range []string{
		"127.0.0.1",        // no port
		"127.0.0.1:53:53",  // not host:port
		"not-an-address",   // not an address
		"127.0.0.1:0",      // port 0 is not dialable
		"[::1]",            // v6 literal without port
		"dns.example:53",   // a hostname: resolving it needs the resolver itself
		"udp://8.8.8.8:53", // URL, not host:port
	} {
		resolver, err := NewResolver(addr)
		if err == nil {
			t.Fatalf("NewResolver(%q) accepted an unusable address", addr)
		}
		if resolver != nil {
			t.Fatalf("NewResolver(%q) returned a resolver alongside error %v", addr, err)
		}
		if !strings.Contains(err.Error(), addr) {
			t.Fatalf("NewResolver(%q) error %q does not name the value", addr, err)
		}
	}
}

// TestNewResolverAcceptsLiteralServer pins the accepted shape, including IPv6
// in brackets.
func TestNewResolverAcceptsLiteralServer(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:53", "[::1]:5353", "192.0.2.1:5353"} {
		resolver, err := NewResolver(addr)
		if err != nil {
			t.Fatalf("NewResolver(%q) returned error: %v", addr, err)
		}
		if resolver == nil {
			t.Fatalf("NewResolver(%q) = nil, want a resolver", addr)
		}
		if !resolver.PreferGo {
			t.Fatalf("NewResolver(%q).PreferGo = false, want the pure Go resolver", addr)
		}
		if resolver.Dial == nil {
			t.Fatalf("NewResolver(%q).Dial = nil, want the configured server", addr)
		}
	}
}

// TestConfiguredResolverResolvesThroughItsServer proves the seam: a name that
// exists nowhere is answered by the configured server, not by the host.
func TestConfiguredResolverResolvesThroughItsServer(t *testing.T) {
	const name = "warp-resolver-probe.invalid"
	addr := startFakeDNS(t, netip.MustParseAddr("127.0.0.1"))

	resolver, err := NewResolver(addr)
	if err != nil {
		t.Fatalf("NewResolver(%q) returned error: %v", addr, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ips, err := resolver.LookupNetIP(ctx, "ip4", name)
	if err != nil {
		t.Fatalf("lookup %q through the configured resolver: %v", name, err)
	}
	want := netip.MustParseAddr("127.0.0.1")
	if len(ips) != 1 || ips[0] != want {
		t.Fatalf("lookup %q = %v, want [%s]", name, ips, want)
	}
}

// TestControlPlaneClientResolvesThroughItsServer proves the client seam end to
// end without the internet: the invented name only resolves if the transport
// dials through the configured DNS server, which points at 127.0.0.1.
func TestControlPlaneClientResolvesThroughItsServer(t *testing.T) {
	// A host proxy would reroute the dial and hide a broken seam.
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("ALL_PROXY", "")
	t.Setenv("NO_PROXY", "*")

	const name = "control-plane-probe.invalid"
	dnsAddr := startFakeDNS(t, netip.MustParseAddr("127.0.0.1"))

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse test server URL: %v", err)
	}
	_, port, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("split test server host: %v", err)
	}

	resolver, err := NewResolver(dnsAddr)
	if err != nil {
		t.Fatalf("NewResolver(%q) returned error: %v", dnsAddr, err)
	}
	client := controlPlaneClient(resolver)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+name+":"+port+"/", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do through %q: %v", name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusNoContent)
	}
}

// TestControlPlaneTransportIsACloneNotABareTransport guards the silent
// regression that would break every user behind a proxy: the configured client
// must keep http.ProxyFromEnvironment and every other default transport knob.
func TestControlPlaneTransportIsACloneNotABareTransport(t *testing.T) {
	base := http.DefaultTransport.(*http.Transport)

	resolver, err := NewResolver("127.0.0.1:5353")
	if err != nil {
		t.Fatalf("NewResolver returned error: %v", err)
	}
	client := controlPlaneClient(resolver)
	if client == http.DefaultClient {
		t.Fatal("controlPlaneClient with a resolver returned http.DefaultClient")
	}
	tr, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("client.Transport = %T, want *http.Transport", client.Transport)
	}
	if tr == base {
		t.Fatal("client.Transport is the shared default transport, want a clone")
	}

	if tr.Proxy == nil {
		t.Fatal("Proxy dropped: HTTP(S)_PROXY would stop working")
	}
	if got, want := reflect.ValueOf(tr.Proxy).Pointer(), reflect.ValueOf(http.ProxyFromEnvironment).Pointer(); got != want {
		t.Fatalf("Proxy is not http.ProxyFromEnvironment: %#x != %#x", got, want)
	}
	if tr.TLSHandshakeTimeout != base.TLSHandshakeTimeout {
		t.Fatalf("TLSHandshakeTimeout = %v, want the default %v", tr.TLSHandshakeTimeout, base.TLSHandshakeTimeout)
	}
	if tr.IdleConnTimeout != base.IdleConnTimeout {
		t.Fatalf("IdleConnTimeout = %v, want the default %v", tr.IdleConnTimeout, base.IdleConnTimeout)
	}
	if tr.MaxIdleConns != base.MaxIdleConns {
		t.Fatalf("MaxIdleConns = %d, want the default %d", tr.MaxIdleConns, base.MaxIdleConns)
	}
	if tr.MaxIdleConnsPerHost != base.MaxIdleConnsPerHost {
		t.Fatalf("MaxIdleConnsPerHost = %d, want the default %d", tr.MaxIdleConnsPerHost, base.MaxIdleConnsPerHost)
	}
	if tr.ForceAttemptHTTP2 != base.ForceAttemptHTTP2 {
		t.Fatalf("ForceAttemptHTTP2 = %v, want the default %v", tr.ForceAttemptHTTP2, base.ForceAttemptHTTP2)
	}
	if tr.ExpectContinueTimeout != base.ExpectContinueTimeout {
		t.Fatalf("ExpectContinueTimeout = %v, want the default %v", tr.ExpectContinueTimeout, base.ExpectContinueTimeout)
	}
	if tr.DisableCompression != base.DisableCompression {
		t.Fatalf("DisableCompression = %v, want the default %v", tr.DisableCompression, base.DisableCompression)
	}
	if tr.DialContext == nil {
		t.Fatal("DialContext = nil: the resolver would not be used")
	}
}
