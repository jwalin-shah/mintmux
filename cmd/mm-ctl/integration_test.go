//go:build integration

// Integration test for cmd/mm-ctl. Boots the real mintmux server, then
// shells out to the real mm-ctl binary to exercise the CLI surface end
// to end. Complements the in-process wire tests by proving the CLI
// wrappers (flag parsing, exit codes, stdout payload) actually work.
//
// Build tag "integration" keeps this off plain `go test ./...`. Run with:
//
//	go test -race -tags integration ./cmd/mm-ctl/...
package main_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestMMCtl_CaptureCLI: end-to-end check that `mm-ctl capture` returns
// the pane's scrollback on stdout and exits 0. The server is the real
// mintmux binary, the client is the real mm-ctl binary — nothing is
// mocked. Guards the `capture` subcommand against CLI plumbing
// regressions.
func TestMMCtl_CaptureCLI(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test; skipped in -short mode")
	}

	root := moduleRoot(t)
	server := buildBinary(t, root, "./cmd/mintmux")
	client := buildBinary(t, root, "./cmd/mm-ctl")
	sock := filepath.Join(t.TempDir(), "mintmux.sock")

	// Boot the server. Its stderr is forwarded so fatal events show up
	// in the test log instead of being swallowed.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := exec.CommandContext(ctx, server, "-sock", sock)
	srv.Stderr = os.Stderr
	if err := srv.Start(); err != nil {
		t.Fatalf("start mintmux: %v", err)
	}
	t.Cleanup(func() {
		_ = srv.Process.Signal(syscall.SIGTERM)
		_ = srv.Wait()
	})

	if err := waitForSocket(sock, 5*time.Second); err != nil {
		t.Fatalf("server never opened %q: %v", sock, err)
	}

	// Spawn a pane whose output is deterministic and easy to grep for.
	out, err := runCmd(client, "new-session", "--sock", sock, "--cmd",
		`sh -c "echo CAP_TARGET && echo LINE2"`, "capsess")
	if err != nil {
		t.Fatalf("new-session: %v\n%s", err, out)
	}
	if !strings.Contains(out, "OK") {
		t.Fatalf("new-session output: %q (want OK)", out)
	}

	// Give the spawned shell time to write into the pane ring before
	// we ask for the capture. 300ms matches the wire test.
	time.Sleep(300 * time.Millisecond)

	// Pane IDs start at 1 — this is the first new_session pane.
	capOut, err := runCmd(client, "capture", "--sock", sock, "1")
	if err != nil {
		t.Fatalf("capture: %v\n%s", err, capOut)
	}
	if !strings.Contains(capOut, "CAP_TARGET") {
		t.Fatalf("capture stdout missing CAP_TARGET: %q", capOut)
	}
	if !strings.Contains(capOut, "LINE2") {
		t.Fatalf("capture stdout missing LINE2: %q", capOut)
	}
}

// moduleRoot returns the repo root, two parents above this test file.
func moduleRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	return filepath.Join(wd, "..", "..")
}

// buildBinary compiles `pkg` (a Go import path) from `root` into a
// fresh temp file and returns the absolute binary path.
func buildBinary(t *testing.T, root, pkg string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "out")
	cmd := exec.Command("go", "build", "-o", bin, pkg)
	cmd.Dir = root
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("go build %s: %v", pkg, err)
	}
	return bin
}

// waitForSocket polls until the server's unix socket appears. The
// server creates the socket in Listen() before Serve() accepts, so
// existence implies net.Dial will succeed.
func waitForSocket(sock string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(sock); err == nil {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return os.ErrNotExist
}

// runCmd runs a binary with args and returns combined stdout+stderr.
func runCmd(bin string, args ...string) (string, error) {
	out, err := exec.Command(bin, args...).CombinedOutput()
	return string(out), err
}
