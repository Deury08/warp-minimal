package warp

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func statusError(status int, body, retryAfter string) error {
	h := http.Header{}
	if retryAfter != "" {
		h.Set("Retry-After", retryAfter)
	}
	resp := &http.Response{StatusCode: status, Header: h}
	return controlPlaneStatus(resp, []byte(body))
}

// TestClassifyRegistrationError pins S3's enum and the retry-after rule: only
// rate_limited and parse_1015 carry retry_after_seconds.
func TestClassifyRegistrationError(t *testing.T) {
	cases := []struct {
		name      string
		err       error
		wantClass string
		wantRetry int64
	}{
		{"nil", nil, "", 0},
		{"429 without Retry-After", fmt.Errorf("registration failed: %w", statusError(429, "slow down", "")), ErrorClassRateLimited, 0},
		{"429 with Retry-After", fmt.Errorf("registration failed: %w", statusError(429, "slow down", "120")), ErrorClassRateLimited, 120},
		{"1015 body without Retry-After", fmt.Errorf("registration failed: %w", statusError(403, "<html>error code: 1015</html>", "")), ErrorClassParse1015, 0},
		{"1015 with Retry-After", fmt.Errorf("enrollment failed: %w", statusError(429, "error code: 1015", "30")), ErrorClassParse1015, 30},
		{"server error", fmt.Errorf("registration failed: %w", statusError(500, "boom", "")), ErrorClassUnknown, 0},
		{"local tls", &url.Error{Op: "Post", URL: "https://api.cloudflareclient.com", Err: tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}}, ErrorClassLocalTLS, 0},
		{"local proxy", &url.Error{Op: "Post", URL: "https://api.cloudflareclient.com", Err: &net.OpError{Op: "proxyconnect", Net: "tcp", Err: errors.New("connection refused")}}, ErrorClassLocalProxy, 0},
		{"network", &url.Error{Op: "Post", URL: "https://api.cloudflareclient.com", Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}}, ErrorClassNetwork, 0},
		{"deadline", fmt.Errorf("POST registration: %w", context.DeadlineExceeded), ErrorClassNetwork, 0},
		{"unknown", errors.New("something odd"), ErrorClassUnknown, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			class, retry := ClassifyRegistrationError(tc.err)
			if class != tc.wantClass || retry != tc.wantRetry {
				t.Fatalf("ClassifyRegistrationError = (%q, %d), want (%q, %d)", class, retry, tc.wantClass, tc.wantRetry)
			}
			if class != ErrorClassRateLimited && class != ErrorClassParse1015 && retry != 0 {
				t.Fatalf("retry_after_seconds = %d for class %q, want 0", retry, class)
			}
		})
	}
}

// TestControlPlaneStatusKeepsErrorText pins that wrapping the typed status error
// leaves every existing error message byte-identical.
func TestControlPlaneStatusKeepsErrorText(t *testing.T) {
	err := fmt.Errorf("registration failed: %w", statusError(429, "slow down", ""))
	if got := err.Error(); got != "registration failed: status 429: slow down" {
		t.Fatalf("error text = %q, want the legacy wording", got)
	}
	if !strings.Contains(err.Error(), "status 429") {
		t.Fatalf("wrapped error lost the status: %q", err.Error())
	}
}

// TestClassifyFailureReason pins the runtime-reason classification of S3: the
// same enum and retry_after_seconds rule, fed by plain error strings.
func TestClassifyFailureReason(t *testing.T) {
	cases := []struct {
		reason    string
		wantClass string
		wantRetry int64
	}{
		{"", ErrorClassUnknown, 0},
		{"POST registration: status 429: slow down", ErrorClassRateLimited, 0},
		{"connect-ip dial: status 429: too many requests", ErrorClassRateLimited, 0},
		{"error code: 1015", ErrorClassParse1015, 0},
		{"tls: failed to verify certificate", ErrorClassLocalTLS, 0},
		{"proxyconnect tcp: dial tcp 127.0.0.1:3128: connection refused", ErrorClassLocalProxy, 0},
		{"listen tcp 127.0.0.1:0: bind: address already in use", ErrorClassLocalProxy, 0},
		{"tunnel read error: read tcp: connection reset by peer", ErrorClassNetwork, 0},
		{"netstack tcp dial: i/o timeout", ErrorClassNetwork, 0},
		{"hijacking not supported", ErrorClassUnknown, 0},
	}
	for _, tc := range cases {
		class, retry := ClassifyFailureReason(tc.reason)
		if class != tc.wantClass || retry != tc.wantRetry {
			t.Errorf("ClassifyFailureReason(%q) = (%q, %d), want (%q, %d)", tc.reason, class, retry, tc.wantClass, tc.wantRetry)
		}
	}
}
