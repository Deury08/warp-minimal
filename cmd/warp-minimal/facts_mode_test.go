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
