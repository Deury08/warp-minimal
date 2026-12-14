package main

import (
	"bytes"
	"errors"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// buildBinary compiles the command so a startup contract can be asserted on the
// real process instead of on a helper that main might stop calling.
func buildBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "warp-minimal-test")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	cmd := exec.Command("go", "build", "-o", bin, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

// An explicitly supplied but invalid dns value has to kill the process with a
// message naming it. The alternative — degrading to a nil resolver with no
// error — would start on the platform resolver while reporting success, which on
// a host without /etc/resolv.conf is precisely the silent failure the feature
// exists to remove.
func TestStartupFailsOnExplicitInvalidDNSValue(t *testing.T) {
	bin := buildBinary(t)

	cmd := exec.Command(bin, "-dns", "nope")
	cmd.Dir = t.TempDir() // keep the log file out of the repository
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err == nil {
		t.Fatal("process started with an invalid dns value")
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("run: %v, want an exit status", err)
	}
	if code := exitErr.ExitCode(); code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	got := stderr.String()
	if !strings.Contains(got, "config: dns:") {
		t.Fatalf("stderr does not report the dns configuration failure:\n%s", got)
	}
	if !strings.Contains(got, "nope") {
		t.Fatalf("stderr does not name the rejected value:\n%s", got)
	}
}
