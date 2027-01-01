package warp

import (
	"strings"
	"testing"
)

// TestTunnelProfileMatchesAnycastModel pins the W4 audit result: conservative
// MTU 1280, 15s WireGuard keepalive, and no CheckAlive in the tunnel profile.
func TestTunnelProfileMatchesAnycastModel(t *testing.T) {
	if tunnelMTU != 1280 {
		t.Fatalf("tunnelMTU = %d, want 1280", tunnelMTU)
	}
	if keepAliveInterval != 15 {
		t.Fatalf("keepAliveInterval = %d, want 15", keepAliveInterval)
	}
	ipc := wgIPCConfig("priv", "peer", "162.159.193.10:2408")
	if !strings.Contains(ipc, "persistent_keepalive_interval=15") {
		t.Fatalf("wireguard profile lacks the 15s keepalive: %q", ipc)
	}
	if strings.Contains(strings.ToLower(ipc), "checkalive") {
		t.Fatalf("wireguard profile must not carry CheckAlive: %q", ipc)
	}
}
