package warp

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Registration failure classes published per exit as error_class in /exits and
// /exit/<id>. They describe why a Cloudflare registration/enrollment call
// failed; the proxy reports connection health only and derives no quota policy
// from them. "" (the zero value) means healthy.
const (
	ErrorClassRateLimited = "rate_limited"
	ErrorClassParse1015   = "parse_1015"
	ErrorClassLocalTLS    = "local_tls"
	ErrorClassLocalProxy  = "local_proxy"
	ErrorClassNetwork     = "network"
	ErrorClassUnknown     = "unknown"
)

// Default retry-after seconds published alongside rate_limited / parse_1015
// when Cloudflare sends no Retry-After header: a 429 clears slowly (15 min), a
// Cloudflare 1015 page clears faster (60 s).
const (
	rateLimitedRetryAfterSeconds = 900
	parse1015RetryAfterSeconds   = 60
)

// controlPlaneStatusError preserves the HTTP status, body snippet and parsed
// Retry-After of a failed control-plane call so the class survives
// fmt.Errorf wrapping. Its Error string ("status N: body") keeps every existing
// error message byte-identical.
type controlPlaneStatusError struct {
	Status     int
	Body       string
	RetryAfter int
}

func (e *controlPlaneStatusError) Error() string {
	return fmt.Sprintf("status %d: %s", e.Status, e.Body)
}

// controlPlaneStatus builds the typed error for a non-OK control-plane
// response, reading Retry-After (delta-seconds or HTTP-date) when present.
func controlPlaneStatus(resp *http.Response, body []byte) error {
	return &controlPlaneStatusError{
		Status:     resp.StatusCode,
		Body:       string(body),
		RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
	}
}

// parseRetryAfter accepts delta-seconds or an HTTP-date; anything else, or a
// non-positive value, means "no header".
func parseRetryAfter(value string) int {
	v := strings.TrimSpace(value)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs > 0 {
			return secs
		}
		return 0
	}
	if when, err := http.ParseTime(v); err == nil {
		if secs := int(time.Until(when).Seconds()); secs > 0 {
			return secs
		}
	}
	return 0
}

func retrySeconds(header, fallback int) int64 {
	if header > 0 {
		return int64(header)
	}
	return int64(fallback)
}

// ClassifyRegistrationError maps a registration/enrollment failure to the
// error_class enum and, for rate_limited / parse_1015, the retry-after seconds.
// The second result is 0 for every other class and for nil.
func ClassifyRegistrationError(err error) (class string, retryAfter int64) {
	if err == nil {
		return "", 0
	}
	var statusErr *controlPlaneStatusError
	if errors.As(err, &statusErr) {
		body := strings.ToLower(statusErr.Body)
		if strings.Contains(body, "1015") {
			return ErrorClassParse1015, retrySeconds(statusErr.RetryAfter, parse1015RetryAfterSeconds)
		}
		if statusErr.Status == http.StatusTooManyRequests {
			return ErrorClassRateLimited, retrySeconds(statusErr.RetryAfter, rateLimitedRetryAfterSeconds)
		}
		return ErrorClassUnknown, 0
	}

	lowered := strings.ToLower(err.Error())
	var opErr *net.OpError
	if (errors.As(err, &opErr) && strings.Contains(strings.ToLower(opErr.Op), "proxyconnect")) ||
		strings.Contains(lowered, "proxyconnect") ||
		strings.Contains(lowered, "proxy authentication") {
		return ErrorClassLocalProxy, 0
	}

	var recordErr tls.RecordHeaderError
	var unknownAuthority x509.UnknownAuthorityError
	var hostnameErr x509.HostnameError
	var certInvalid x509.CertificateInvalidError
	if errors.As(err, &recordErr) || errors.As(err, &unknownAuthority) ||
		errors.As(err, &hostnameErr) || errors.As(err, &certInvalid) {
		return ErrorClassLocalTLS, 0
	}

	var netErr net.Error
	var urlErr *url.Error
	if errors.As(err, &opErr) || errors.As(err, &netErr) || errors.As(err, &urlErr) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return ErrorClassNetwork, 0
	}
	return ErrorClassUnknown, 0
}

// ClassifyFailureReason classifies a runtime failure string (a tunnel or proxy
// error that put an exit in cooldown) into the same error_class enum. It is
// used for exits whose failure did not come from a typed control-plane call.
func ClassifyFailureReason(reason string) (class string, retryAfter int64) {
	if reason == "" {
		return ErrorClassUnknown, 0
	}
	lowered := strings.ToLower(reason)
	switch {
	case strings.Contains(lowered, "1015"):
		return ErrorClassParse1015, parse1015RetryAfterSeconds
	case strings.Contains(lowered, "429"),
		strings.Contains(lowered, "too many requests"),
		strings.Contains(lowered, "rate limit"):
		return ErrorClassRateLimited, rateLimitedRetryAfterSeconds
	case strings.Contains(lowered, "proxyconnect"),
		strings.Contains(lowered, "proxy authentication"):
		return ErrorClassLocalProxy, 0
	case strings.Contains(lowered, "tls"),
		strings.Contains(lowered, "x509"),
		strings.Contains(lowered, "certificate"):
		return ErrorClassLocalTLS, 0
	case strings.Contains(lowered, "timeout"),
		strings.Contains(lowered, "deadline exceeded"),
		strings.Contains(lowered, "connection refused"),
		strings.Contains(lowered, "connection reset"),
		strings.Contains(lowered, "no route to host"),
		strings.Contains(lowered, "network is unreachable"),
		strings.Contains(lowered, "broken pipe"),
		strings.Contains(lowered, "unexpected eof"),
		strings.Contains(lowered, "eof"),
		strings.Contains(lowered, "dial"),
		strings.Contains(lowered, "netstack"),
		strings.Contains(lowered, "tunnel read"),
		strings.Contains(lowered, "tunnel write"),
		strings.Contains(lowered, "use of closed network connection"):
		return ErrorClassNetwork, 0
	}
	return ErrorClassUnknown, 0
}
