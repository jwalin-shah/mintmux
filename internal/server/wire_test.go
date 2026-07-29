// Package server_test exercises the full wire protocol over a real Unix socket.
// These tests are the closest thing to "a real agent talking to mintmux" —
// they go through net.Dial, JSON encoding, and the dispatcher, not internal Go
// calls. If something breaks at the protocol boundary, these catch it.
package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"mintmux/internal/metrics"
	"mintmux/internal/proto"
	"mintmux/internal/server"
)

var sockCounter atomic.Uint64

// dial connects to srv over its Unix socket and returns a ready Frame.
func dial(t *testing.T, srv *server.Server) *proto.Frame {
	t.Helper()
	var conn net.Conn
	var err error
	pidDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(pidDeadline) {
		conn, err = net.Dial("unix", srv.Sock)
		if err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("dial %s: %v", srv.Sock, err)
	}
	t.Cleanup(func() { conn.Close() })
	return proto.NewFrame(conn)
}

// handshake sends hello and returns the client ID.
func handshake(t *testing.T, fr *proto.Frame) uint64 {
	t.Helper()
	if err := fr.WriteCmd(&proto.Cmd{V: 1, Kind: "hello"}); err != nil {
		t.Fatalf("hello: %v", err)
	}
	ev, err := fr.ReadEvent()
	if err != nil {
		t.Fatalf("hello ack: %v", err)
	}
	if ev.Result != "" && ev.Result != proto.ResultOK {
		t.Fatalf("hello rejected: %s", ev.Result)
	}
	return ev.Client
}

// shortSock returns a short socket path under /tmp to stay within macOS's
// 104-byte unix socket path limit. t.TempDir() paths under /var/folders/...
// are too long and cause bind: invalid argument.
func shortSock(t *testing.T) string {
	t.Helper()
	path := fmt.Sprintf("/tmp/mmw%d.sock", sockCounter.Add(1))
	t.Cleanup(func() { os.Remove(path) })
	return path
}

// startServer boots a Server with Listen+Serve and returns it ready for connections.
func startServer(t *testing.T) *server.Server {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("requires unix socket + pty")
	}
	srv := server.New(shortSock(t), metrics.New())
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		srv.Close()
	})
	if err := srv.Listen(ctx); err != nil {
		t.Fatalf("listen: %v", err)
	}
	go srv.Serve(ctx) //nolint:errcheck
	return srv
}

// TestWire_NewSessionAndSubscribe: create a session over the wire, subscribe to
// its pane, read out events, verify we get output.
func TestWire_NewSessionAndSubscribe(t *testing.T) {
	srv := startServer(t)
	fr := dial(t, srv)
	handshake(t, fr)

	// new_session with a command that prints immediately.
	if err := fr.WriteCmd(&proto.Cmd{V: 1, Kind: "new_session", Session: "wire1",
		Cmd: `sh -c "echo WIRE_HELLO"`}); err != nil {
		t.Fatal(err)
	}
	ack, err := fr.ReadEvent()
	if err != nil || ack.Result != proto.ResultOK {
		t.Fatalf("new_session ack: %v %s", err, ack.Result)
	}

	// Subscribe to pane 1.
	if err := fr.WriteCmd(&proto.Cmd{V: 1, Kind: "subscribe", Pane: 1}); err != nil {
		t.Fatal(err)
	}
	ack, err = fr.ReadEvent()
	if err != nil || ack.Result != proto.ResultOK {
		t.Fatalf("subscribe ack: %v %s", err, ack.Result)
	}

	// Drain events until we see "WIRE_HELLO" in an out event or timeout.
	found := false
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ev, err := fr.ReadEvent()
		if err != nil {
			break
		}
		if ev.Kind == "out" && strings.Contains(string(ev.Data), "WIRE_HELLO") {
			found = true
			break
		}
	}
	if !found {
		t.Error("never received WIRE_HELLO in out events")
	}
}

// TestWire_CapturePane: create a pane, wait for it to produce output, then
// issue capture_pane over the wire and verify the scrollback comes back.
func TestWire_CapturePane(t *testing.T) {
	srv := startServer(t)
	fr := dial(t, srv)
	handshake(t, fr)

	if err := fr.WriteCmd(&proto.Cmd{V: 1, Kind: "new_session", Session: "cap1",
		Cmd: `sh -c "echo CAP_TARGET && echo LINE2"`}); err != nil {
		t.Fatal(err)
	}
	if _, err := fr.ReadEvent(); err != nil {
		t.Fatalf("new_session ack: %v", err)
	}

	// Give the pane time to run and fill the scrollback ring.
	time.Sleep(300 * time.Millisecond)

	// capture_pane: ask for the scrollback.
	if err := fr.WriteCmd(&proto.Cmd{V: 1, Kind: "capture_pane", Pane: 1}); err != nil {
		t.Fatal(err)
	}

	// Expect: first a "capture" event, then a ctrl_ack OK.
	var captureData []byte
	for i := 0; i < 5; i++ {
		ev, err := fr.ReadEvent()
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if ev.Kind == "capture" {
			captureData = ev.Data
		}
		if ev.Kind == "ctrl_ack" {
			break
		}
	}

	got := string(captureData)
	t.Logf("capture_pane wire response: %d bytes: %q", len(got), got)
	if !strings.Contains(got, "CAP_TARGET") {
		t.Errorf("missing CAP_TARGET in wire capture: %q", got)
	}
}

// TestWire_Ping: basic round-trip latency check.
func TestWire_Ping(t *testing.T) {
	srv := startServer(t)
	fr := dial(t, srv)
	handshake(t, fr)

	start := time.Now()
	if err := fr.WriteCmd(&proto.Cmd{V: 1, Kind: "ping", ID: 42}); err != nil {
		t.Fatal(err)
	}
	ev, err := fr.ReadEvent()
	if err != nil || ev.Kind != "pong" {
		t.Fatalf("pong: %v %+v", err, ev)
	}
	t.Logf("ping RTT: %v", time.Since(start))
}

// TestWire_MultiClient: two clients both subscribe to the same pane and both
// receive the out events — fanout invariant I1.
func TestWire_MultiClient(t *testing.T) {
	srv := startServer(t)

	// Client A creates the session.
	frA := dial(t, srv)
	handshake(t, frA)
	if err := frA.WriteCmd(&proto.Cmd{V: 1, Kind: "new_session", Session: "multi",
		Cmd: `sh -c "sleep 0.1 && echo FANOUT_MSG"`}); err != nil {
		t.Fatal(err)
	}
	if _, err := frA.ReadEvent(); err != nil {
		t.Fatalf("new_session ack: %v", err)
	}
	if err := frA.WriteCmd(&proto.Cmd{V: 1, Kind: "subscribe", Pane: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := frA.ReadEvent(); err != nil {
		t.Fatalf("subscribe A ack: %v", err)
	}

	// Client B subscribes independently.
	frB := dial(t, srv)
	handshake(t, frB)
	if err := frB.WriteCmd(&proto.Cmd{V: 1, Kind: "subscribe", Pane: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := frB.ReadEvent(); err != nil {
		t.Fatalf("subscribe B ack: %v", err)
	}

	// Both should receive FANOUT_MSG.
	recv := func(label string, fr *proto.Frame) bool {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			ev, err := fr.ReadEvent()
			if err != nil {
				return false
			}
			if ev.Kind == "out" && strings.Contains(string(ev.Data), "FANOUT_MSG") {
				return true
			}
		}
		return false
	}

	gotA := make(chan bool, 1)
	gotB := make(chan bool, 1)
	go func() { gotA <- recv("A", frA) }()
	go func() { gotB <- recv("B", frB) }()

	if !<-gotA {
		t.Error("client A did not receive FANOUT_MSG")
	}
	if !<-gotB {
		t.Error("client B did not receive FANOUT_MSG")
	}
}

// TestWire_SendAndReceive: send bytes into a pane over the wire, read them
// back from the echo (via /bin/cat), verify the round-trip.
func TestWire_SendAndReceive(t *testing.T) {
	srv := startServer(t)
	fr := dial(t, srv)
	handshake(t, fr)

	if err := fr.WriteCmd(&proto.Cmd{V: 1, Kind: "new_session", Session: "echo1",
		Cmd: "/bin/cat"}); err != nil {
		t.Fatal(err)
	}
	if _, err := fr.ReadEvent(); err != nil {
		t.Fatalf("new_session ack: %v", err)
	}
	if err := fr.WriteCmd(&proto.Cmd{V: 1, Kind: "subscribe", Pane: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := fr.ReadEvent(); err != nil {
		t.Fatalf("subscribe ack: %v", err)
	}

	// Send a payload.
	payload := []byte("ECHO_TEST\n")
	if err := fr.WriteCmd(&proto.Cmd{V: 1, Kind: "send", Pane: 1, Data: payload}); err != nil {
		t.Fatal(err)
	}

	// Drain events until we see the echo or send_ack.
	found := false
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ev, err := fr.ReadEvent()
		if err != nil {
			break
		}
		if ev.Kind == "out" && strings.Contains(string(ev.Data), "ECHO_TEST") {
			found = true
			break
		}
	}
	if !found {
		t.Error("ECHO_TEST not echoed back")
	}
}

// TestWire_RestartKeepsSessionAlive verifies that a pane created with
// Restart=true is automatically respawned when its process exits, and that
// connected clients are re-subscribed to the replacement pane. Without this,
// the session would become an empty husk and clients would lose their
// connection — the exact bug reported for orchestrators like gnhf.
func TestWire_RestartKeepsSessionAlive(t *testing.T) {
	srv := startServer(t)

	fr := dial(t, srv)
	handshake(t, fr)

	// Use a short sleep so the subscribe happens before the pane exits.
	if err := fr.WriteCmd(&proto.Cmd{
		V: 1, Kind: "new_session", Session: "rst",
		Cmd: `sh -c "sleep 0.3 && echo RESTART_DONE"`, Restart: true,
	}); err != nil {
		t.Fatal(err)
	}
	ack, err := fr.ReadEvent()
	if err != nil || ack.Result != proto.ResultOK {
		t.Fatalf("new_session: %v %s", err, ack.Result)
	}
	initPane := ack.Pane

	// Subscribe immediately so we're subscribed before the pane exits.
	if err := fr.WriteCmd(&proto.Cmd{V: 1, Kind: "subscribe", Pane: initPane}); err != nil {
		t.Fatal(err)
	}
	if _, err := fr.ReadEvent(); err != nil {
		t.Fatalf("subscribe ack: %v", err)
	}

	// Drain events: we expect out from the initial pane, then exit.
	// After exit, the auto-resubscribe should connect us to the replacement
	// pane — look for out/capture events with a different pane ID.
	foundExit := false
	foundReplacement := false
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) && !foundReplacement {
		ev, err := fr.ReadEvent()
		if err != nil {
			break
		}
		if ev.Kind == "exit" && ev.Pane == initPane {
			foundExit = true
			t.Logf("initial pane %d exited", initPane)
			continue
		}
		// After exit, watch for output from a replacement pane. The
		// replacement pane also runs "sleep 0.3 && echo RESTART_DONE",
		// so expect events ~300ms after the exit.
		if foundExit && ev.Pane != 0 && ev.Pane != initPane {
			if ev.Kind == "out" || ev.Kind == "capture" {
				t.Logf("replacement pane %d: kind=%s", ev.Pane, ev.Kind)
				foundReplacement = true
			}
		}
	}
	if !foundExit {
		t.Error("initial pane never exited")
	}
	if !foundReplacement {
		t.Error("never received replacement pane events after restart — auto-resubscribe may be broken")
	}

	// Verify session still has panes via a second connection.
	frB := dial(t, srv)
	handshake(t, frB)
	if err := frB.WriteCmd(&proto.Cmd{V: 1, Kind: "list_panes", Session: "rst"}); err != nil {
		t.Fatal(err)
	}

	hasPanes := false
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ev, err := frB.ReadEvent()
		if err != nil {
			break
		}
		if ev.Kind == "meta" {
			if meta, ok := ev.Meta.(map[string]any); ok {
				if panes, ok := meta["panes"].([]any); ok && len(panes) > 0 {
					hasPanes = true
					for _, p := range panes {
						if pm, ok := p.(map[string]any); ok {
							t.Logf("session pane after restart: id=%v window=%v", pm["id"], pm["window"])
						}
					}
				}
			}
		}
		if ev.Kind == "ctrl_ack" {
			break
		}
	}
	if !hasPanes {
		t.Error("session has no panes after restart — replacePaneAt may have failed")
	}

	// Kill the session to stop the restart loop.
	_ = frB.WriteCmd(&proto.Cmd{V: 1, Kind: "kill_session", Session: "rst"})
}

// TestWire_KillPaneSuppressesRestart verifies that kill_pane on a
// Restart=true pane does NOT trigger auto-restart. Without this fix
// (the MarkExplicitKill / IsExplicitKill guard in handlePaneExit),
// the reader goroutine OnExit callback races with Close() and
// spawns an orphaned replacement pane.
func TestWire_KillPaneSuppressesRestart(t *testing.T) {
	srv := startServer(t)
	fr := dial(t, srv)
	handshake(t, fr)

	// Create a Restart session with a long-running command.
	if err := fr.WriteCmd(&proto.Cmd{
		V: 1, Kind: "new_session", Session: "kp",
		Cmd: `sleep 10`, Restart: true,
	}); err != nil {
		t.Fatal(err)
	}
	ack, err := fr.ReadEvent()
	if err != nil || ack.Result != proto.ResultOK {
		t.Fatalf("new_session: %v %s", err, ack.Result)
	}
	paneID := ack.Pane

	// Kill the Restart pane. Must succeed without racing.
	if err := fr.WriteCmd(&proto.Cmd{V: 1, Kind: "kill_pane", Pane: paneID}); err != nil {
		t.Fatal(err)
	}
	ack, err = fr.ReadEvent()
	if err != nil || ack.Result != proto.ResultOK {
		t.Fatalf("kill_pane ack: %v %s", err, ack.Result)
	}

	// Second kill on the same pane ID must return ENOENT (pane was
	// unregistered — no replacement spawned with the same ID).
	if err := fr.WriteCmd(&proto.Cmd{V: 1, Kind: "kill_pane", Pane: paneID}); err != nil {
		t.Fatal(err)
	}
	ack, err = fr.ReadEvent()
	if err != nil || ack.Result != proto.ResultENOENT {
		t.Errorf("second kill_pane: expected ENOENT, got %s", ack.Result)
	}

	// list_panes on a fresh connection: session should have no panes.
	frB := dial(t, srv)
	handshake(t, frB)
	if err := frB.WriteCmd(&proto.Cmd{V: 1, Kind: "list_panes", Session: "kp"}); err != nil {
		t.Fatal(err)
	}
	foundEmpty := false
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ev, err := frB.ReadEvent()
		if err != nil {
			break
		}
		if ev.Kind == "meta" {
			meta, ok := ev.Meta.(map[string]any)
			if ok {
				// An empty pane list serialises as JSON null (nil
				// slice). Accept nil or empty array.
				if panes, ok := meta["panes"].([]interface{}); ok {
					if len(panes) == 0 {
						foundEmpty = true
					}
				} else if meta["panes"] == nil {
					foundEmpty = true
				}
			}
		}
		if ev.Kind == "ctrl_ack" {
			break
		}
	}
	if !foundEmpty {
		t.Error("list_panes did not return empty pane list after kill_pane")
	}

	// Clean up.
	_ = frB.WriteCmd(&proto.Cmd{V: 1, Kind: "kill_session", Session: "kp"})
}

// TestWire_KillSessionSuppressesRestart verifies that kill_session on a
// Restart=true session does NOT spawn orphaned replacement panes. Without
// the MarkExplicitKill guard in kill_session, each pane's OnExit callback
// fires asynchronously after Close() and respawnPane registers a new orphaned
// pane that is in s.panes but attached to a now-deleted session.
func TestWire_KillSessionSuppressesRestart(t *testing.T) {
	srv := startServer(t)
	fr := dial(t, srv)
	handshake(t, fr)

	// Create a Restart session.
	pidPath := filepath.Join(t.TempDir(), "worker.pid")
	command := fmt.Sprintf(`echo $$ > %q; trap 'exit 0' TERM; while :; do sleep 1; done`, pidPath)
	if err := fr.WriteCmd(&proto.Cmd{
		V: 1, Kind: "new_session", Session: "ks",
		Cmd: command, Restart: true,
	}); err != nil {
		t.Fatal(err)
	}
	ack, err := fr.ReadEvent()
	if err != nil || ack.Result != proto.ResultOK {
		t.Fatalf("new_session: %v %s", err, ack.Result)
	}
	var pid int
	pidDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(pidDeadline) {
		body, readErr := os.ReadFile(pidPath)
		if readErr == nil {
			pid, readErr = strconv.Atoi(strings.TrimSpace(string(body)))
			if readErr == nil && pid > 0 {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if pid <= 0 {
		t.Fatalf("worker PID was not recorded at %q", pidPath)
	}

	// Kill the entire session.
	if err := fr.WriteCmd(&proto.Cmd{V: 1, Kind: "kill_session", Session: "ks"}); err != nil {
		t.Fatal(err)
	}
	ack, err = fr.ReadEvent()
	if err != nil || ack.Result != proto.ResultOK {
		t.Fatalf("kill_session ack: %v %s", err, ack.Result)
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("kill_session acknowledged while worker pid %d still exists: %v", pid, err)
	}

	// Wait long enough for any orphaned restart to fire (if the guard is
	// broken, respawnPane would create a replacement ~instantly).
	time.Sleep(500 * time.Millisecond)

	// Verify the session is gone — list_panes must return ENOENT. If an
	// orphaned restart had fired, the session would be re-registered.
	frB := dial(t, srv)
	handshake(t, frB)
	if err := frB.WriteCmd(&proto.Cmd{V: 1, Kind: "list_panes", Session: "ks"}); err != nil {
		t.Fatal(err)
	}
	gotENOENT := false
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ev, err := frB.ReadEvent()
		if err != nil {
			break
		}
		if ev.Kind == "ctrl_ack" && ev.Result == proto.ResultENOENT {
			gotENOENT = true
			break
		}
	}
	if !gotENOENT {
		t.Error("list_panes on killed Restart session did not return ENOENT — orphaned restart may have resurrected the session")
	}
}

// TestWire_KillSessionViaInternalSuppressesRestart is the Lua-bridge-path
// counterpart to TestWire_KillSessionSuppressesRestart. The previous test
// exercises the wire dispatcher's kill_session handler; this one calls
// server.KillSession() directly — the same entry point used by the Lua
// bridge (mm.kill_session). Without the MarkExplicitKill guard in
// apply.go's KillSession, the pane's OnExit handler fires during Close()
// and respawnPane creates an orphaned replacement pane.
func TestWire_KillSessionViaInternalSuppressesRestart(t *testing.T) {
	srv := startServer(t)
	fr := dial(t, srv)
	handshake(t, fr)

	// Create a Restart session via wire protocol so the pane has
	// Restart=true AND OnExit=handlePaneExit set (the Lua NewSession path
	// does not set OnExit, so it can't trigger the orphaned-restart bug on
	// its own — only wire-created panes hitting the Lua KillSession path
	// exercise this).
	if err := fr.WriteCmd(&proto.Cmd{
		V: 1, Kind: "new_session", Session: "lks",
		Cmd: `sleep 10`, Restart: true,
	}); err != nil {
		t.Fatal(err)
	}
	ack, err := fr.ReadEvent()
	if err != nil || ack.Result != proto.ResultOK {
		t.Fatalf("new_session: %v %s", err, ack.Result)
	}

	// Kill via the internal path — same entry point Lua's mm.kill_session
	// calls. This is the code path that was missing MarkExplicitKill.
	if err := srv.KillSession("lks"); err != nil {
		t.Fatalf("KillSession(internal): %v", err)
	}

	// Wait for any orphaned restart to fire. If MarkExplicitKill is
	// missing, respawnPane creates a replacement ~instantly on the reader
	// goroutine, re-registering the session.
	time.Sleep(500 * time.Millisecond)

	// Verify the session is truly gone — if an orphaned restart had fired,
	// list_panes would succeed because the replacement pane re-registered
	// with the same session name.
	frB := dial(t, srv)
	handshake(t, frB)
	if err := frB.WriteCmd(&proto.Cmd{V: 1, Kind: "list_panes", Session: "lks"}); err != nil {
		t.Fatal(err)
	}
	gotENOENT := false
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ev, err := frB.ReadEvent()
		if err != nil {
			break
		}
		if ev.Kind == "ctrl_ack" && ev.Result == proto.ResultENOENT {
			gotENOENT = true
			break
		}
	}
	if !gotENOENT {
		t.Error("list_panes on internally-killed Restart session did not return ENOENT — orphaned restart may have resurrected the session (missing MarkExplicitKill in apply.go KillSession)")
	}
}

func TestWire_ProtoRoundTrip(t *testing.T) {
	cmd := &proto.Cmd{V: 1, Kind: "send", Pane: 3, Data: []byte("hello\n")}
	b, err := json.Marshal(cmd)
	if err != nil {
		t.Fatal(err)
	}
	var out proto.Cmd
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if out.Pane != 3 || string(out.Data) != "hello\n" {
		t.Errorf("round-trip mismatch: %+v", out)
	}
}
