package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestFactObserveFIFOParsesTheQuery pins the wire contract of the observation
// mode: the consumer picks FIFO with ?observe=fifo and anything else keeps the
// default (parallel). Silent by contract, like the rest of the endpoint: a
// misspelled value must not turn into an error the caller has to handle.
func TestFactObserveFIFOParsesTheQuery(t *testing.T) {
	cases := []struct {
		query string
		want  bool
	}{
		{"", false},
		{"?observe=", false},
		{"?observe=fifo", true},
		{"?observe=FIFO", true},
		{"?observe=+fifo+", true},
		{"?observe=parallel", false},
		{"?observe=nope", false},
		{"?other=fifo", false},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodGet, "/exits"+c.query, nil)
		if got := factObserveFIFO(r); got != c.want {
			t.Errorf("factObserveFIFO(%q) = %v, want %v", c.query, got, c.want)
		}
	}
}

// TestFactSelectionParsesIDs pins the selection wire contract: the consumer
// names exits with ?ids=a,b,c, in its own order, and blank entries are dropped.
func TestFactSelectionParsesIDs(t *testing.T) {
	cases := []struct {
		query    string
		wantIDs  []string
		wantFIFO bool
	}{
		{"", nil, false},
		{"?ids=", nil, false},
		{"?ids=warp-b,warp-a", []string{"warp-b", "warp-a"}, false},
		{"?ids=+warp-a+,,warp-c+,", []string{"warp-a", "warp-c"}, false},
		{"?ids=warp-a&observe=fifo", []string{"warp-a"}, true},
		{"?observe=fifo", nil, true},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodGet, "/exits"+c.query, nil)
		got := factSelection(r)
		if len(got.IDs) != len(c.wantIDs) {
			t.Fatalf("factSelection(%q).IDs = %v, want %v", c.query, got.IDs, c.wantIDs)
		}
		for i := range c.wantIDs {
			if got.IDs[i] != c.wantIDs[i] {
				t.Fatalf("factSelection(%q).IDs = %v, want %v", c.query, got.IDs, c.wantIDs)
			}
		}
		if got.Serial != c.wantFIFO {
			t.Fatalf("factSelection(%q).Serial = %v, want %v", c.query, got.Serial, c.wantFIFO)
		}
	}
}
