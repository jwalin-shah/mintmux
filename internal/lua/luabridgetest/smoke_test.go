package luabridgetest

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"

	"mintmux/internal/lua"
	"mintmux/internal/metrics"
	"mintmux/internal/server"
)

func TestSmoke_CapturePane(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires pty")
	}
	counters := metrics.New()
	srv := server.New(t.TempDir()+"/m.sock", counters)
	t.Cleanup(srv.Close)

	if _, err := srv.NewSession("cap-test", `sh -c "echo HELLO_MINTMUX && echo LINE2"`); err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	rt := lua.New(srv, counters)
	srv.BridgeLua(rt)
	t.Cleanup(rt.Close)

	ctx, cancel := context.WithCancel(context.Background())
	go rt.Run(ctx)
	t.Cleanup(cancel)

	time.Sleep(300 * time.Millisecond)

	if err := rt.LoadString(`captured = mm.capture_pane(1)`); err != nil {
		t.Fatalf("LoadString: %v", err)
	}
	got := rt.LookupGlobal("captured").String()
	t.Logf("capture_pane: %d bytes: %q", len(got), got)

	if !strings.Contains(got, "HELLO_MINTMUX") {
		t.Errorf("missing HELLO_MINTMUX in %q", got)
	}
	if !strings.Contains(got, "LINE2") {
		t.Errorf("missing LINE2 in %q", got)
	}
}

func TestSmoke_WaitFor(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires pty")
	}
	counters := metrics.New()
	srv := server.New(t.TempDir()+"/m.sock", counters)
	t.Cleanup(srv.Close)

	if _, err := srv.NewSession("wf-test", `sh -c "sleep 0.15 && echo MARKER_OK"`); err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	rt := lua.New(srv, counters)
	srv.BridgeLua(rt)
	t.Cleanup(rt.Close)

	ctx, cancel := context.WithCancel(context.Background())
	go rt.Run(ctx)
	t.Cleanup(cancel)

	if err := rt.LoadString(`result = mm.wait_for(1, "MARKER_OK", 5000)`); err != nil {
		t.Fatalf("LoadString: %v", err)
	}
	got := rt.LookupGlobal("result").String()
	t.Logf("wait_for: %q", got)
	if got != "MARKER_OK" {
		t.Errorf("got %q, want MARKER_OK", got)
	}
}

func TestSmoke_WaitForThenCapture(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires pty")
	}
	counters := metrics.New()
	srv := server.New(t.TempDir()+"/m.sock", counters)
	t.Cleanup(srv.Close)

	if _, err := srv.NewSession("combo", `sh -c "echo STEP1 && sleep 0.1 && echo STEP2 && sleep 0.1 && echo STEP3"`); err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	rt := lua.New(srv, counters)
	srv.BridgeLua(rt)
	t.Cleanup(rt.Close)

	ctx, cancel := context.WithCancel(context.Background())
	go rt.Run(ctx)
	t.Cleanup(cancel)

	if err := rt.LoadString(`wf = mm.wait_for(1, "STEP2", 5000)`); err != nil {
		t.Fatalf("wait_for LoadString: %v", err)
	}
	wf := rt.LookupGlobal("wf").String()
	t.Logf("wait_for STEP2 = %q", wf)
	if wf != "STEP2" {
		t.Errorf("wait_for STEP2 = %q, want STEP2", wf)
	}

	time.Sleep(200 * time.Millisecond)

	if err := rt.LoadString(`cap = mm.capture_pane(1)`); err != nil {
		t.Fatalf("capture LoadString: %v", err)
	}
	cap := rt.LookupGlobal("cap").String()
	t.Logf("capture after wait_for: %q", cap)
	if !strings.Contains(cap, "STEP1") || !strings.Contains(cap, "STEP3") {
		t.Errorf("capture missing steps; got %q", cap)
	}
}

func TestSmoke_Run(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires pty")
	}
	counters := metrics.New()
	srv := server.New(t.TempDir()+"/m.sock", counters)
	t.Cleanup(srv.Close)

	rt := lua.New(srv, counters)
	srv.BridgeLua(rt)
	t.Cleanup(rt.Close)

	ctx, cancel := context.WithCancel(context.Background())
	go rt.Run(ctx)
	t.Cleanup(cancel)

	// Run a simple command and check output + exit code.
	if err := rt.LoadString(`out, code = mm.run("echo RUN_OK", 5000)`); err != nil {
		t.Fatalf("LoadString: %v", err)
	}
	out := rt.LookupGlobal("out").String()
	code := rt.LookupGlobal("code").String()
	t.Logf("mm.run output=%q code=%s", out, code)
	if !strings.Contains(out, "RUN_OK") {
		t.Errorf("output missing RUN_OK: %q", out)
	}
	if code != "0" {
		t.Errorf("exit code = %s, want 0", code)
	}
}

func TestSmoke_RunExitCode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires pty")
	}
	srv := server.New(t.TempDir()+"/m.sock", nil)
	t.Cleanup(srv.Close)

	rt := lua.New(srv, nil)
	srv.BridgeLua(rt)
	t.Cleanup(rt.Close)

	ctx, cancel := context.WithCancel(context.Background())
	go rt.Run(ctx)
	t.Cleanup(cancel)

	// exit 42 should propagate.
	if err := rt.LoadString(`out, code = mm.run("sh -c 'exit 42'", 5000)`); err != nil {
		t.Fatalf("LoadString: %v", err)
	}
	code := rt.LookupGlobal("code").String()
	t.Logf("exit code = %s", code)
	if code != "42" {
		t.Errorf("exit code = %s, want 42", code)
	}
}

func TestSmoke_RunMultiLine(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires pty")
	}
	srv := server.New(t.TempDir()+"/m.sock", nil)
	t.Cleanup(srv.Close)

	rt := lua.New(srv, nil)
	srv.BridgeLua(rt)
	t.Cleanup(rt.Close)

	ctx, cancel := context.WithCancel(context.Background())
	go rt.Run(ctx)
	t.Cleanup(cancel)

	src := `out, code = mm.run("sh -c 'echo A && echo B && echo C'", 5000)`
	if err := rt.LoadString(src); err != nil {
		t.Fatalf("LoadString: %v", err)
	}
	out := rt.LookupGlobal("out").String()
	code := rt.LookupGlobal("code").String()
	t.Logf("output=%q code=%s", out, code)
	if !strings.Contains(out, "A") || !strings.Contains(out, "B") || !strings.Contains(out, "C") {
		t.Errorf("missing lines in %q", out)
	}
	if code != "0" {
		t.Errorf("exit code = %s, want 0", code)
	}
}

func TestSmoke_WaitForTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires pty")
	}
	counters := metrics.New()
	srv := server.New(t.TempDir()+"/m.sock", counters)
	t.Cleanup(srv.Close)

	if _, err := srv.NewSession("idle", "/bin/cat"); err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	rt := lua.New(srv, counters)
	srv.BridgeLua(rt)
	t.Cleanup(rt.Close)

	ctx, cancel := context.WithCancel(context.Background())
	go rt.Run(ctx)
	t.Cleanup(cancel)

	if err := rt.LoadString(`r = mm.wait_for(1, "WILLNEVERAPPEAR", 250)`); err != nil {
		t.Fatalf("LoadString: %v", err)
	}
	got := rt.LookupGlobal("r").String()
	t.Logf("timeout: %q", got)
	if got != "ETIMEDOUT" {
		t.Errorf("got %q, want ETIMEDOUT", got)
	}
}
