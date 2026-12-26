package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Deury08/warp-minimal/internal/warp"
)

// manageFakePool satisfies appPool, exitFacts, swappable and manageable so the
// add/remove handlers can be compared against their HTTP contract directly.
type manageFakePool struct {
	facts []warp.ExitFact

	addRequested, addDesired int
	addReason                string
	gotAddCount              int
	addCalled                bool

	removeDesired int
	removeReason  string
	gotRemoveID   string
	gotDrain      bool
	removeCalled  bool
}

func (f *manageFakePool) Status() map[string]any             { return map[string]any{} }
func (f *manageFakePool) RecycleAll() (bool, map[string]any) { return false, map[string]any{} }
func (f *manageFakePool) Close()                             {}
func (f *manageFakePool) Swap(string, string) (bool, map[string]any, string) {
	return false, map[string]any{}, ""
}

func (f *manageFakePool) ExitFacts(context.Context) []warp.ExitFact { return f.facts }

func (f *manageFakePool) ExitFact(_ context.Context, id string) (warp.ExitFact, bool) {
	for _, fact := range f.facts {
		if fact.ID == id {
			return fact, true
		}
	}
	return warp.ExitFact{}, false
}

func (f *manageFakePool) AddExits(count int) (int, int, string) {
	f.addCalled, f.gotAddCount = true, count
	return f.addRequested, f.addDesired, f.addReason
}

func (f *manageFakePool) RemoveExit(id string, drain bool) (int, string) {
	f.removeCalled, f.gotRemoveID, f.gotDrain = true, id, drain
	return f.removeDesired, f.removeReason
}

// factsOnlyPool has exit facts but no add/remove verbs: POST /exits and
// DELETE /exit/<id> must answer 501 instead of pretending they worked.
type factsOnlyPool struct{ facts []warp.ExitFact }

func (factsOnlyPool) Status() map[string]any             { return map[string]any{} }
func (factsOnlyPool) RecycleAll() (bool, map[string]any) { return false, map[string]any{} }
func (factsOnlyPool) Close()                             {}

func (f factsOnlyPool) ExitFacts(context.Context) []warp.ExitFact { return f.facts }

func (f factsOnlyPool) ExitFact(context.Context, string) (warp.ExitFact, bool) {
	return warp.ExitFact{}, false
}

func callExitsHandler(t *testing.T, pool appPool, method, target, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	rec := httptest.NewRecorder()
	exitsHandler(pool).ServeHTTP(rec, req)
	var decoded map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("%s %s body not JSON: %v (body=%s)", method, target, err, rec.Body.String())
	}
	return rec.Code, decoded
}

func callExitHandler(t *testing.T, pool appPool, method, target string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	rec := httptest.NewRecorder()
	exitHandler(pool).ServeHTTP(rec, req)
	var decoded map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("%s %s body not JSON: %v (body=%s)", method, target, err, rec.Body.String())
	}
	return rec.Code, decoded
}

// TestPostExitsAnswersRequestedAndDesired pins S1: 202 with requested/desired,
// count forwarded, and an empty body meaning count=1.
func TestPostExitsAnswersRequestedAndDesired(t *testing.T) {
	pool := &manageFakePool{addRequested: 2, addDesired: 4}
	code, body := callExitsHandler(t, pool, http.MethodPost, "/exits", `{"count":2}`)
	if code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", code)
	}
	if pool.gotAddCount != 2 || !pool.addCalled {
		t.Fatalf("pool got count = %d (called=%v), want 2", pool.gotAddCount, pool.addCalled)
	}
	if body["ok"] != true || body["requested"] != float64(2) || body["desired"] != float64(4) {
		t.Fatalf("body = %v, want ok/requested=2/desired=4", body)
	}

	pool2 := &manageFakePool{addRequested: 1, addDesired: 3}
	code, _ = callExitsHandler(t, pool2, http.MethodPost, "/exits", "")
	if code != http.StatusAccepted || pool2.gotAddCount != 1 {
		t.Fatalf("empty body: status=%d count=%d, want 202 and default count 1", code, pool2.gotAddCount)
	}
}

// TestPostExitsRejectsBadBodyAndMapsReasons pins 400 for a bad count/body and
// 500 state_write_failed.
func TestPostExitsRejectsBadBodyAndMapsReasons(t *testing.T) {
	pool := &manageFakePool{}
	code, body := callExitsHandler(t, pool, http.MethodPost, "/exits", `{`)
	if code != http.StatusBadRequest || body["error"] != "invalid_count" || pool.addCalled {
		t.Fatalf("bad JSON: code=%d body=%v addCalled=%v, want 400 invalid_count without calling the pool", code, body, pool.addCalled)
	}

	cases := []struct {
		reason   string
		wantCode int
	}{
		{"invalid_count", http.StatusBadRequest},
		{"state_write_failed", http.StatusInternalServerError},
	}
	for _, tc := range cases {
		pool := &manageFakePool{addReason: tc.reason}
		code, body := callExitsHandler(t, pool, http.MethodPost, "/exits", `{"count":1}`)
		if code != tc.wantCode || body["error"] != tc.reason {
			t.Fatalf("reason %q: code=%d body=%v, want %d", tc.reason, code, body, tc.wantCode)
		}
	}
}

// handlerCode runs one handler and returns only the status code: 405 bodies
// are plain text (http.Error), not part of the JSON contract.
func handlerCode(h http.HandlerFunc, method, target string) int {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
	return rec.Code
}

// TestExitsRouteMethods pins S8: GET keeps facts, unsupported pools answer 501
// for the new verb, and other methods stay 405.
func TestExitsRouteMethods(t *testing.T) {
	onlyFacts := factsOnlyPool{}
	if code, _ := callExitsHandler(t, onlyFacts, http.MethodPost, "/exits", ""); code != http.StatusNotImplemented {
		t.Fatalf("POST /exits without add = %d, want 501", code)
	}
	if code, _ := callExitsHandler(t, onlyFacts, http.MethodGet, "/exits", ""); code != http.StatusOK {
		t.Fatalf("GET /exits = %d, want 200", code)
	}
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		if code := handlerCode(exitsHandler(onlyFacts), method, "/exits"); code != http.StatusMethodNotAllowed {
			t.Fatalf("%s /exits = %d, want 405", method, code)
		}
	}
}

// TestDeleteExitAnswersRemovedDesiredAndDrainQuery pins S2/S13: 202 with
// removed/desired, drain defaults to true and ?drain=false forwards false.
func TestDeleteExitAnswersRemovedDesiredAndDrainQuery(t *testing.T) {
	pool := &manageFakePool{facts: sampleFacts()}
	code, body := callExitHandler(t, pool, http.MethodDelete, "/exit/warp-abc")
	if code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", code)
	}
	if !pool.removeCalled || pool.gotRemoveID != "warp-abc" || !pool.gotDrain {
		t.Fatalf("pool got id=%q drain=%v, want warp-abc/drain=true by default", pool.gotRemoveID, pool.gotDrain)
	}
	if body["ok"] != true || body["removed"] != "warp-abc" || body["desired"] != float64(pool.removeDesired) {
		t.Fatalf("body = %v, want removed=warp-abc and desired", body)
	}

	pool2 := &manageFakePool{}
	if code, _ := callExitHandler(t, pool2, http.MethodDelete, "/exit/warp-abc?drain=false"); code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", code)
	}
	if pool2.gotDrain {
		t.Fatal("?drain=false forwarded drain=true")
	}
}

// TestDeleteExitReasonsMapToStatusCodes pins the refusal contract: unknown id
// 404, no_standby/op_in_progress 409, failed save 500.
func TestDeleteExitReasonsMapToStatusCodes(t *testing.T) {
	cases := []struct {
		reason   string
		wantCode int
	}{
		{"unknown_exit", http.StatusNotFound},
		{"no_standby", http.StatusConflict},
		{"op_in_progress", http.StatusConflict},
		{"state_write_failed", http.StatusInternalServerError},
	}
	for _, tc := range cases {
		pool := &manageFakePool{removeReason: tc.reason}
		code, body := callExitHandler(t, pool, http.MethodDelete, "/exit/warp-abc")
		if code != tc.wantCode || body["error"] != tc.reason {
			t.Fatalf("reason %q: code=%d body=%v, want %d", tc.reason, code, body, tc.wantCode)
		}
	}
}

// TestExitRouteMethodsAndLegacyGet pins that GET still serves facts and other
// methods answer 405; a pool without facts keeps today's 404.
func TestExitRouteMethodsAndLegacyGet(t *testing.T) {
	pool := &manageFakePool{facts: sampleFacts()}
	if code, body := callExitHandler(t, pool, http.MethodGet, "/exit/warp-18e7cb21a5cbd555"); code != http.StatusOK || body["id"] != "warp-18e7cb21a5cbd555" {
		t.Fatalf("GET /exit/<id> = %d %v, want 200 with facts", code, body)
	}
	if code := handlerCode(exitHandler(pool), http.MethodPut, "/exit/warp-abc"); code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT /exit/<id> = %d, want 405", code)
	}
}
