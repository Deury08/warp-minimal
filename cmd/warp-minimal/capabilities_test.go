package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestHealthDeclaresExitsCapability pins the signal the control plane needs.
//
// It must not probe for /exits: pointed at a build without the route (or with
// the old catch-all proxy behaviour), that probe lands on the proxy, the pool
// blames an exit and the exit cools down for 30 minutes. A diagnostic read
// costing a working exit is not acceptable, so the capability is declared here
// instead of discovered by hitting it.
func TestHealthDeclaresExitsCapability(t *testing.T) {
	h := factsHandler(t, fakeFactsPool{facts: sampleFacts()})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))

	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /health: %v", err)
	}

	caps, ok := body["capabilities"].(map[string]any)
	if !ok {
		t.Fatalf("/health.capabilities missing; the control plane reads absence as legacy: %s", rec.Body.String())
	}
	if got, ok := caps["exits"].(bool); !ok || !got {
		t.Fatalf("capabilities.exits = %v, want true", caps["exits"])
	}
}

// TestHealthDeclaresExitControlWithoutBreakingExits pins S14: capabilities.exits
// stays the exact boolean true (an object there turns preferred routing off on
// current relays) and the new verbs are declared in the sibling exit_control.
func TestHealthDeclaresExitControlWithoutBreakingExits(t *testing.T) {
	h := factsHandler(t, fakeFactsPool{facts: sampleFacts()})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))

	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /health: %v", err)
	}
	caps, ok := body["capabilities"].(map[string]any)
	if !ok {
		t.Fatalf("/health.capabilities missing: %s", rec.Body.String())
	}
	if got, ok := caps["exits"].(bool); !ok || !got {
		t.Fatalf("capabilities.exits = %v, want exact boolean true", caps["exits"])
	}
	if got, ok := caps["exits_history"].(bool); !ok || !got {
		t.Fatalf("capabilities.exits_history = %v, want exact boolean true", caps["exits_history"])
	}
	ctrl, ok := caps["exit_control"].(map[string]any)
	if !ok {
		t.Fatalf("capabilities.exit_control missing: %s", rec.Body.String())
	}
	modes, ok := ctrl["swap_modes"].([]any)
	if !ok || len(modes) != 2 || modes[0] != "make-before-break" || modes[1] != "drain-then-enroll" {
		t.Fatalf("exit_control.swap_modes = %v, want [make-before-break drain-then-enroll]", ctrl["swap_modes"])
	}
	if ctrl["add"] != true || ctrl["remove"] != true || ctrl["standby"] != true {
		t.Fatalf("exit_control add/remove/standby = %v/%v/%v, want true/true/true", ctrl["add"], ctrl["remove"], ctrl["standby"])
	}
	if ctrl["swap_verified"] != true {
		t.Fatalf("exit_control.swap_verified = %v, want exact boolean true", ctrl["swap_verified"])
	}
	if ctrl["rekey"] != true {
		t.Fatalf("exit_control.rekey = %v, want exact boolean true", ctrl["rekey"])
	}
	if ctrl["rekey_state"] != "idle" {
		t.Fatalf("exit_control.rekey_state = %v, want idle before any rekey", ctrl["rekey_state"])
	}
	if _, present := ctrl["rekey_at"]; !present {
		t.Fatalf("exit_control.rekey_at missing: %s", rec.Body.String())
	}
}

// TestHealthOmitsCapabilityWithoutFacts covers the other half of the contract:
// a build that does not serve /exits must OMIT the key, not send false. Absence
// is what keeps an old binary from being able to lie about what it supports.
func TestHealthOmitsCapabilityWithoutFacts(t *testing.T) {
	h := factsHandler(t, plainPool{})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))

	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /health: %v", err)
	}
	if _, present := body["capabilities"]; present {
		t.Fatalf("/health.capabilities must be absent without the /exits route, got: %s", rec.Body.String())
	}
}
