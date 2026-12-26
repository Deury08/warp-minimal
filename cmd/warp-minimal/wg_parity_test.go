package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// wgLikePool mimics the WireGuard pool: it supports the toggle verbs but has no
// observable exit facts.
type wgLikePool struct {
	desired int
	added   int
	removed string
	drained bool
}

func (w *wgLikePool) Status() map[string]any {
	return map[string]any{"pool_size": 1, "desired": w.desired, "active": w.desired, "healthy": w.desired, "exits": []string{}}
}
func (w *wgLikePool) RecycleAll() (bool, map[string]any) { return false, w.Status() }
func (w *wgLikePool) Close()                             {}
func (w *wgLikePool) Swap(string, string) (bool, map[string]any, string) {
	return true, w.Status(), ""
}
func (w *wgLikePool) AddExits(count int) (int, int, string) {
	w.added = count
	w.desired += count
	return count, w.desired, ""
}
func (w *wgLikePool) RemoveExit(id string, drain bool) (int, string) {
	w.removed = id
	w.drained = drain
	w.desired--
	return w.desired, ""
}

// TestWGLikePoolUsesToggleRoutesWithoutExitFacts pins S10: a manageable pool
// without exit facts still serves POST /exits and DELETE /exit/<id>, keeps GET
// /exits at 404 and declares exit_control without the exits capability.
func TestWGLikePoolUsesToggleRoutesWithoutExitFacts(t *testing.T) {
	p := &wgLikePool{desired: 2}

	exits := exitsHandler(p)
	rec := httptest.NewRecorder()
	exits.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/exits", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /exits status = %d, want 404 without exit facts", rec.Code)
	}

	rec = httptest.NewRecorder()
	exits.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/exits", strings.NewReader(`{"count":2}`)))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /exits status = %d, want 202; body %s", rec.Code, rec.Body.String())
	}
	if p.added != 2 || !strings.Contains(rec.Body.String(), `"desired":4`) {
		t.Fatalf("POST /exits added=%d body=%s, want count 2 desired 4", p.added, rec.Body.String())
	}

	exit := exitHandler(p)
	rec = httptest.NewRecorder()
	exit.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/exit/abc", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /exit/abc status = %d, want 404 without exit facts", rec.Code)
	}
	rec = httptest.NewRecorder()
	exit.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/exit/abc", nil))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("DELETE /exit/abc status = %d, want 202; body %s", rec.Code, rec.Body.String())
	}
	if p.removed != "abc" || !p.drained {
		t.Fatalf("DELETE removed=%q drain=%v, want abc/true", p.removed, p.drained)
	}
	rec = httptest.NewRecorder()
	exit.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/exit/abc?drain=false", nil))
	if p.drained {
		t.Fatalf("DELETE ?drain=false kept drain=true")
	}

	rec = httptest.NewRecorder()
	healthHandler(p, "wireguard").ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	body := rec.Body.String()
	if !strings.Contains(body, `"exit_control":{"add":true,"remove":true,"swap_modes":["make-before-break","drain-then-enroll"]}`) {
		t.Fatalf("/health missing exit_control declaration: %s", body)
	}
	if strings.Contains(body, `"exits":true`) {
		t.Fatalf("/health must not declare exits:true without exit facts: %s", body)
	}
}
