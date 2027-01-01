package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeRekeyPool answers the rekey verb from canned values, so handler tests pin
// the HTTP contract without a live pool.
type fakeRekeyPool struct {
	fakeFactsPool
	mu      sync.Mutex
	calls   int
	started bool
	desired int
	reason  string
	state   string
	at      int64
}

func (f *fakeRekeyPool) Rekey(string) (bool, int, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.started, f.desired, f.reason
}

func (f *fakeRekeyPool) RekeyStatus() (string, int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state, f.at
}

func (f *fakeRekeyPool) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// TestRekeyHandlerAnswers202 pins S1's accepted response: 202 with exactly
// {"rekeying":true,"exit":"<id>","desired":<n>} and the route matched before
// the proxy catch-all (never 407).
func TestRekeyHandlerAnswers202(t *testing.T) {
	fp := &fakeRekeyPool{started: true, desired: 3}
	h := factsHandler(t, fp)

	req := httptest.NewRequest(http.MethodPost, "/rekey", strings.NewReader(`{"exit":"warp-abc"}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /rekey = %d, want 202; body %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body.String())
	}
	if body["rekeying"] != true || body["exit"] != "warp-abc" || body["desired"] != float64(3) {
		t.Fatalf("body = %v, want rekeying=true exit=warp-abc desired=3", body)
	}
	if got := fp.callCount(); got != 1 {
		t.Fatalf("pool Rekey called %d times, want 1", got)
	}
}

// TestRekeyDuplicateStaysAccepted pins that a duplicate in-flight request
// (started=false, no reason) still answers 202 with the same body.
func TestRekeyDuplicateStaysAccepted(t *testing.T) {
	fp := &fakeRekeyPool{started: false, desired: 2}
	h := factsHandler(t, fp)

	req := httptest.NewRequest(http.MethodPost, "/rekey", strings.NewReader(`{"exit":"warp-abc"}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("duplicate POST /rekey = %d, want 202; body %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["rekeying"] != true || body["exit"] != "warp-abc" {
		t.Fatalf("duplicate body = %v, want rekeying=true exit=warp-abc", body)
	}
}

// TestRekeyUnknownExit404PlainText pins S1: an unknown exit answers 404 in
// plain text, like /exit/<id>.
func TestRekeyUnknownExit404PlainText(t *testing.T) {
	fp := &fakeRekeyPool{reason: "unknown_exit"}
	h := factsHandler(t, fp)

	req := httptest.NewRequest(http.MethodPost, "/rekey", strings.NewReader(`{"exit":"warp-nope"}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("POST /rekey unknown = %d, want 404", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("Content-Type = %q, want text/plain (plain text body, same as /exit/<id>)", ct)
	}
	if !strings.Contains(rec.Body.String(), "404 page not found") {
		t.Fatalf("body = %q, want plain 404 text", rec.Body.String())
	}
}

// TestRekeyRejectsNonPost405 pins the method contract.
func TestRekeyRejectsNonPost405(t *testing.T) {
	h := factsHandler(t, &fakeRekeyPool{})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/rekey", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /rekey = %d, want 405", rec.Code)
	}
}

// TestRekeyMissingExit400 pins that an empty exit body never reaches the pool.
func TestRekeyMissingExit400(t *testing.T) {
	fp := &fakeRekeyPool{}
	h := factsHandler(t, fp)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/rekey", strings.NewReader(`{}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST /rekey without exit = %d, want 400", rec.Code)
	}
	if fp.callCount() != 0 {
		t.Fatalf("pool Rekey called %d times for an empty exit, want 0", fp.callCount())
	}
}

// TestRekeyUnsupportedStackAnswers501 pins that a stack without the capability
// answers 501 instead of falling through to the proxy.
func TestRekeyUnsupportedStackAnswers501(t *testing.T) {
	h := factsHandler(t, plainPool{})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/rekey", strings.NewReader(`{"exit":"warp-abc"}`)))
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("POST /rekey on unsupported stack = %d, want 501", rec.Code)
	}
}
