package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// swapFakePool answers /swap with exactly what the test dictates, so the
// handler's mapping from pool reason to HTTP contract can be compared directly.
type swapFakePool struct {
	started bool
	status  map[string]any
	reason  string
}

func (swapFakePool) Status() map[string]any             { return map[string]any{} }
func (swapFakePool) RecycleAll() (bool, map[string]any) { return false, map[string]any{} }
func (swapFakePool) Close()                             {}
func (f swapFakePool) Swap(string) (bool, map[string]any, string) {
	return f.started, f.status, f.reason
}

func postSwap(t *testing.T, pool appPool) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	swapHandler(pool).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/swap", nil))
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /swap: %v (body=%s)", err, rec.Body.String())
	}
	return rec.Code, body
}

// TestSwapReasonsMapToStatusCodes pins S6/S9: swap_in_progress maps to 409 like
// no_standby, unknown_exit stays 404, and the accepted call stays 202.
func TestSwapReasonsMapToStatusCodes(t *testing.T) {
	cases := []struct {
		name      string
		reason    string
		wantCode  int
		wantError string
		wantOK    bool
	}{
		{"accepted", "", http.StatusAccepted, "", true},
		{"unknown exit", "unknown_exit", http.StatusNotFound, "unknown_exit", false},
		{"no standby", "no_standby", http.StatusConflict, "no_standby", false},
		{"swap in progress", "swap_in_progress", http.StatusConflict, "swap_in_progress", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool := swapFakePool{started: tc.reason == "", status: map[string]any{}, reason: tc.reason}
			code, body := postSwap(t, pool)
			if code != tc.wantCode {
				t.Fatalf("status = %d, want %d (body=%v)", code, tc.wantCode, body)
			}
			if body["ok"] != tc.wantOK {
				t.Fatalf("ok = %v, want %v", body["ok"], tc.wantOK)
			}
			if tc.wantError == "" {
				if body["swapping"] != true {
					t.Fatalf("swapping = %v in the accepted 202 body, want true", body["swapping"])
				}
			} else if body["error"] != tc.wantError {
				t.Fatalf("error = %v, want %q", body["error"], tc.wantError)
			}
		})
	}
}

// TestSwapRejectsNonPOST keeps the method contract the bridge relies on.
func TestSwapRejectsNonPOST(t *testing.T) {
	rec := httptest.NewRecorder()
	swapHandler(swapFakePool{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/swap", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /swap status = %d, want 405", rec.Code)
	}
}
