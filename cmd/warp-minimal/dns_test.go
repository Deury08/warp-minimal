package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// An absent dns value must stay absent: empty is the contract for "use the
// platform resolver", which is what every existing config gets.
func TestConfigDNSDefaultsEmpty(t *testing.T) {
	cfg, err := loadConfig(filepath.Join(t.TempDir(), "absent.json"))
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.DNS != "" {
		t.Fatalf("dns default = %q, want empty", cfg.DNS)
	}
}

// The flag wins only when set. A regression here would either ignore -dns or
// silently wipe a configured server whenever the flag is absent.
func TestDNSFlagValue(t *testing.T) {
	cases := []struct {
		name      string
		configVal string
		flagVal   string
		want      string
	}{
		{"unset flag keeps config", "9.9.9.9:53", "", "9.9.9.9:53"},
		{"set flag overrides config", "9.9.9.9:53", "1.1.1.1:53", "1.1.1.1:53"},
		{"both empty stays empty", "", "", ""},
		{"flag alone", "", "1.1.1.1:53", "1.1.1.1:53"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := dnsFlagValue(&Config{DNS: tc.configVal}, tc.flagVal); got != tc.want {
				t.Fatalf("dnsFlagValue = %q, want %q", got, tc.want)
			}
		})
	}
}

// -print-config is the documented way to prove what a build will do, so the new
// key has to appear there.
func TestFormatConfigShowsDNS(t *testing.T) {
	out, err := formatConfig(&Config{DNS: "1.1.1.1:53"})
	if err != nil {
		t.Fatalf("formatConfig: %v", err)
	}
	if !strings.Contains(string(out), `"dns": "1.1.1.1:53"`) {
		t.Fatalf("print-config omitted dns:\n%s", out)
	}
}
