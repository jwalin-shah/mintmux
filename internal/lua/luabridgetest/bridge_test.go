// Package luabridgetest exercises mm.send_blocking end-to-end against a
// real *server.Server + real *pane.Pane. It lives in its own package so it
// can import internal/server and internal/pane without forming an import
// cycle (the lua package is already imported by internal/server).
//
// Wiring proof (AX-009/AX-010): the test asserts SendsAccepted > 0 (Lua→pane
// path executed), EventsEmitted > 0 (the pane's writer emitted a send_ack),
// and EventsDelivered > 0 (the lua bridge forwarder received it). The result
// string "OK" is the contract — "ETIMEDOUT" here means the bridge regressed.
package luabridgetest

import (
	"context"
	"runtime"
	"testing"
	"time"

	"mintmux/internal/lua"
	"mintmux/internal/metrics"
	"mintmux/internal/server"
)

func TestSendBlocking_RealRoundTrip(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires pty")
	}

	// 1. Real *Server (no Listen — we never connect over the socket here).
	sockPath := t.TempDir() + "/m.sock"
	counters := metrics.New()
	srv := server.New(sockPath, counters)
	t.Cleanup(srv.Close)

	// 2. Real session + pane via Server.NewSession. This is the same entry
	//    point mm.new_session (and the wire dispatcher's "new_session"
	//    case) take, so the test exercises the canonical wiring: pane is
	//    spawned, registered into s.panes (and into the lua bridge), and
	//    panics that would prevent mm.send_blocking from working in
	//    production would reproduce here. Pane ID is 1 because
	//    s.nextPane.Add(1) starts at 0 → 1.
	const paneID = 1
	if _, err := srv.NewSession("roundtrip", "/bin/cat"); err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	// 3. Real Lua runtime. BridgeLua subscribes every live pane to the
	//    runtime's on_event channel — including the one we just spawned.
	rt := lua.New(srv, counters)
	srv.BridgeLua(rt)
	t.Cleanup(rt.Close)

	// 4. Drive Run() so Dispatch can hand events to the on_event channel
	//    AND the send-blocking waiter can observe them.
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		rt.Run(ctx)
		close(runDone)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-runDone:
		case <-time.After(2 * time.Second):
			t.Errorf("lua Runtime.Run did not exit after cancel")
		}
	})

	// 5. Script under test: call mm.send_blocking and stash the result.
	src := `
		result = mm.send_blocking(1, "hi\n", 5000)
		return result
	`
	if err := rt.LoadString(src); err != nil {
		t.Fatalf("LoadString: %v", err)
	}
	v := rt.L.Get(-1)
	rt.L.Pop(1)
	got := v.String()

	// 6. The contract: result == "OK". ETIMEDOUT here means the bridge
	//    is broken (Phase B regressed); EBUSY/ENOENT here means
	//    applyPane regressed (Phase A).
	if got != "OK" {
		t.Fatalf("mm.send_blocking = %q, want %q (check lua bridge + applyPane)", got, "OK")
	}

	// 7. AX-009/AX-010 wiring proof. The Lua-bound forwarder is the
	//    per-pane subscriber that observes the send_ack event. We can't
	//    read its private counter, but the global pane counters cover
	//    the same path: SendsAccepted is incremented when the Lua→pane
	//    enqueue succeeded; EventsEmitted is incremented when the writer
	//    emits any event to subscribers; EventsDelivered is incremented
	//    when a subscriber actually consumed the event.
	after := counters.Now()
	if after.SendsAccepted == 0 {
		t.Errorf("SendsAccepted = 0, want > 0 (AX-009/AX-010 wiring: Lua→pane path executed)")
	}
	if after.EventsEmitted == 0 {
		t.Errorf("EventsEmitted = 0, want > 0 (AX-009/AX-010 wiring: pane emitted at least one event)")
	}
	if after.EventsDelivered == 0 {
		t.Errorf("EventsDelivered = 0, want > 0 (AX-009/AX-010 wiring: bridge delivered a send_ack)")
	}
}

func TestWaitFor_MatchesOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires pty")
	}

	sockPath := t.TempDir() + "/m.sock"
	counters := metrics.New()
	srv := server.New(sockPath, counters)
	t.Cleanup(srv.Close)

	// Pane that prints READY after a short delay.
	if _, err := srv.NewSession("waitfor", `sh -c "sleep 0.1 && echo READY"`); err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	rt := lua.New(srv, counters)
	srv.BridgeLua(rt)
	t.Cleanup(rt.Close)

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() { rt.Run(ctx); close(runDone) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-runDone:
		case <-time.After(2 * time.Second):
			t.Errorf("lua Runtime.Run did not exit after cancel")
		}
	})

	// mm.wait_for should match "READY" in the pane output.
	if err := rt.LoadString(`result = mm.wait_for(1, "READY", 5000)`); err != nil {
		t.Fatalf("LoadString: %v", err)
	}
	got := rt.LookupGlobal("result").String()
	if got != "READY" {
		t.Fatalf("mm.wait_for = %q, want %q", got, "READY")
	}
}

func TestWaitFor_Timeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires pty")
	}

	sockPath := t.TempDir() + "/m.sock"
	srv := server.New(sockPath, nil)
	t.Cleanup(srv.Close)

	if _, err := srv.NewSession("timeout", "/bin/cat"); err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	rt := lua.New(srv, nil)
	srv.BridgeLua(rt)
	t.Cleanup(rt.Close)

	ctx, cancel := context.WithCancel(context.Background())
	go rt.Run(ctx)
	t.Cleanup(cancel)

	if err := rt.LoadString(`result = mm.wait_for(1, "NEVERMATCHES", 200)`); err != nil {
		t.Fatalf("LoadString: %v", err)
	}
	got := rt.LookupGlobal("result").String()
	if got != "ETIMEDOUT" {
		t.Fatalf("mm.wait_for timeout = %q, want \"ETIMEDOUT\"", got)
	}
}
