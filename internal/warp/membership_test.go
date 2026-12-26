package warp

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMembershipStoreRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "membership.json")
	s := NewFileMembershipStore(path, "ipv6")
	if err := s.Save(3); err != nil {
		t.Fatalf("Save(3): %v", err)
	}
	got, ok := s.Load()
	if !ok || got != 3 {
		t.Fatalf("Load = (%d, %v), want (3, true)", got, ok)
	}
	// The atomic write leaves no temp file behind.
	tmp, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".membership-*.tmp"))
	if err != nil {
		t.Fatalf("glob tmp: %v", err)
	}
	if len(tmp) != 0 {
		t.Fatalf("leftover temp files: %v", tmp)
	}
}

// TestMembershipLoadIgnoresBadFiles pins the startup fallback: absent, corrupt,
// unknown-field, unknown-version, foreign-stack or out-of-range content is
// ignored (ok=false), never a fatal error that blocks the proxy.
func TestMembershipLoadIgnoresBadFiles(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"corrupt json", "{"},
		{"unknown field", `{"version":1,"stack":"ipv6","desired":2,"standby":0,"extra":1}`},
		{"wrong version", `{"version":2,"stack":"ipv6","desired":2,"standby":0}`},
		{"foreign stack", `{"version":1,"stack":"wireguard","desired":2,"standby":0}`},
		{"zero desired", `{"version":1,"stack":"ipv6","desired":0,"standby":0}`},
		{"desired too high", `{"version":1,"stack":"ipv6","desired":65,"standby":0}`},
		{"trailing garbage", `{"version":1,"stack":"ipv6","desired":2,"standby":0} {}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "membership.json")
			if err := os.WriteFile(path, []byte(tc.body), 0o644); err != nil {
				t.Fatal(err)
			}
			s := NewFileMembershipStore(path, "ipv6")
			if got, ok := s.Load(); ok {
				t.Fatalf("Load = (%d, true), want ok=false for %s", got, tc.name)
			}
		})
	}
}

func TestMembershipLoadAbsentFileIsNotOk(t *testing.T) {
	s := NewFileMembershipStore(filepath.Join(t.TempDir(), "missing.json"), "ipv6")
	if _, ok := s.Load(); ok {
		t.Fatal("Load on an absent file returned ok=true")
	}
}

func TestMembershipSaveFailsOutsideExistingDirectory(t *testing.T) {
	s := NewFileMembershipStore(filepath.Join(t.TempDir(), "nope", "membership.json"), "ipv6")
	if err := s.Save(2); err == nil {
		t.Fatal("Save into a missing directory returned nil, want error")
	}
}
