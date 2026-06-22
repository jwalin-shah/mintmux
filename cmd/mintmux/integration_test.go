//go:build integration

// Integration test for cmd/mintmux. Boots the real binary, dials the unix
// socket as a real client, and exercises the full wire path: hello →
// new_session → subscribe → send → see "out" + "send_ack" → kill_session.
//
// Build tag "integration" keeps this off plain `go test ./...`. Run with:
//
//	make test-integration
//	# or: go test -race -tags integration ./cmd/mintmux/...
package main_test

import (
	"bytes"
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"mintmux/internal/proto"
)

func TestMintmux_EndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test; skipped in -short mode")
	}

	// 1. Build the binary from source so we are exercising the same code
	//    the user runs, not a stale copy checked into the working tree.
	bin := buildBinary(t)
	sock := filepath.Join(t.TempDir(), "mintmux.sock")

	// 2. Boot the server. Capture stderr so failures are visible from the
	//    test log without the test swallowing the process output.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-sock", sock)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start mintmux: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		_ = cmd.Wait()
	})

	if err := waitForSocket(sock, 5*time.Second); err != nil {
		t.Fatalf("server never opened %q: %v", sock, err)
	}

	// 3. Dial the unix socket. We use a short-deadline read deadline for
	//    each step so a stuck server surfaces as a test failure within
	//    seconds rather than hanging the run.
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("dial %q: %v", sock, err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	fr := proto.NewFrame(conn)

	// 4. hello — sanity check that the server is actually mintmux and
	//    framing round-trips before we exercise the heavier paths.
	mustSendCmd(t, fr, &proto.Cmd{V: proto.Version, Kind: "hello"})
	ack := mustReadEvent(t, fr, 2*time.Second)
	if ack.Kind != "ctrl_ack" || ack.Result != proto.ResultOK {
		t.Fatalf("hello ack: kind=%q result=%q", ack.Kind, ack.Result)
	}

	// 5. new_session — spawn /bin/cat so the pane echoes our send back
	//    to us, which lets us assert on an "out" event later.
	const sessName = "itest"
	mustSendCmd(t, fr, &proto.Cmd{
		V:       proto.Version,
		Kind:    "new_session",
		Session: sessName,
		Cmd:     "/bin/cat",
	})
	ack = mustReadEvent(t, fr, 5*time.Second)
	if ack.Kind != "ctrl_ack" || ack.Result != proto.ResultOK {
		t.Fatalf("new_session ack: kind=%q result=%q", ack.Kind, ack.Result)
	}

	// 6. subscribe pane 1. Pane ID is 1 because the server's nextPane
	//    counter starts at 0 and Add(1) is the first new_session pane.
	const paneID uint64 = 1
	mustSendCmd(t, fr, &proto.Cmd{
		V:    proto.Version,
		Kind: "subscribe",
		Pane: paneID,
	})
	ack = mustReadEvent(t, fr, 2*time.Second)
	if ack.Kind != "ctrl_ack" || ack.Result != proto.ResultOK {
		t.Fatalf("subscribe ack: kind=%q result=%q", ack.Kind, ack.Result)
	}

	// 7. send "ping\n" → expect ctrl_ack OK + out("ping\n") + send_ack.
	mustSendCmd(t, fr, &proto.Cmd{
		V:    proto.Version,
		Kind: "send",
		Pane: paneID,
		Data: []byte("ping\n"),
	})
	ack = mustReadEvent(t, fr, 2*time.Second)
	if ack.Kind != "ctrl_ack" || ack.Result != proto.ResultOK {
		t.Fatalf("send ack: kind=%q result=%q", ack.Kind, ack.Result)
	}

	// 8. Read events until we see at least one "out" event carrying our
	//    "ping" bytes. /bin/cat also generates a send_ack for our send;
	//    we don't gate on send_ack because per-pane send_ack ordering vs
	//    "out" is not guaranteed (depends on the writer goroutine), but
	//    we will see one within the deadline or fail.
	sawOut, sawAck := false, false
	deadline := time.Now().Add(5 * time.Second)
	for !(sawOut && sawAck) {
		if time.Now().After(deadline) {
			t.Fatalf("did not see required events: sawOut=%v sawAck=%v", sawOut, sawAck)
		}
		ev, err := readEventDeadline(fr, time.Until(deadline))
		if err != nil {
			t.Fatalf("read event: %v", err)
		}
		switch ev.Kind {
		case "out":
			if bytes.Contains(ev.Data, []byte("ping")) {
				sawOut = true
			}
		case "send_ack":
			if ev.Pane == paneID {
				sawAck = true
			}
		}
	}

	// 9. kill_session — proves the session lifecycle works end-to-end.
	mustSendCmd(t, fr, &proto.Cmd{
		V:       proto.Version,
		Kind:    "kill_session",
		Session: sessName,
	})
	ack = mustReadEvent(t, fr, 3*time.Second)
	if ack.Kind != "ctrl_ack" || ack.Result != proto.ResultOK {
		t.Fatalf("kill_session ack: kind=%q result=%q", ack.Kind, ack.Result)
	}
}

// buildBinary compiles cmd/mintmux into a temp file and returns its path.
// Building from source — rather than reusing the working-tree binary —
// guarantees the test exercises the same code as the current commit.
func buildBinary(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "mintmux")
	// Run go build from the module root (parent of cmd/). The test file
	// lives in cmd/mintmux/, so "." would refer to that directory and
	// miss the package's dependencies.
	cmd := exec.Command("go", "build", "-o", bin, ".")
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("go build: %v", err)
	}
	return bin
}

// waitForSocket polls for the unix socket to appear. The server creates
// the socket in Listen before Serve accepts, so the file existing means
// the binary is far enough along that net.Dial will succeed.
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

// mustSendCmd encodes c as a JSONL frame and flushes it. Test fails on
// write error — at that point the server is dead and we can't recover.
func mustSendCmd(t *testing.T, fr *proto.Frame, c *proto.Cmd) {
	t.Helper()
	if err := fr.WriteCmd(c); err != nil {
		t.Fatalf("write cmd %q: %v", c.Kind, err)
	}
}

// mustReadEvent reads one event from fr, failing the test if the deadline
// elapses or the wire returns an error. Used for the synchronous ack
// replies to control commands.
func mustReadEvent(t *testing.T, fr *proto.Frame, timeout time.Duration) *proto.Event {
	t.Helper()
	ev, err := readEventDeadline(fr, timeout)
	if err != nil {
		t.Fatalf("read event: %v", err)
	}
	return ev
}

// readEventDeadline is readEvent with a per-call deadline set on the
// underlying conn. The deadline is cleared on return so the connection is
// reusable for subsequent reads.
func readEventDeadline(fr *proto.Frame, timeout time.Duration) (*proto.Event, error) {
	if timeout <= 0 {
		return nil, context.DeadlineExceeded
	}
	if err := fr.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return nil, err
	}
	defer fr.SetReadDeadline(time.Time{})
	return fr.ReadEvent()
}
