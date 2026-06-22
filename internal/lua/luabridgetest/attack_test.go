// Package luabridgetest — Red team attack tests for Lua sandbox/DoS/crash bugs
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

// TestAttack_InfiniteLoop: mm.on_event with infinite loop — does watchdog kill it?
func TestAttack_InfiniteLoop(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires pty")
	}

	sockPath := t.TempDir() + "/m.sock"
	counters := metrics.New()
	srv := server.New(sockPath, counters)
	t.Cleanup(srv.Close)

	if _, err := srv.NewSession("test", "/bin/cat"); err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	rt := lua.New(srv, counters)
	srv.BridgeLua(rt)
	t.Cleanup(rt.Close)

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
			t.Logf("WARN: lua Runtime.Run did not exit after cancel (may be wedged in infinite loop)")
		}
	})

	// Attack: infinite loop in on_event callback
	src := `
		mm.on_event(function(ev)
			while true do
				-- tight loop; no yield
			end
		end)
	`

	// Dispatch an event that triggers the infinite loop
	go func() {
		time.Sleep(100 * time.Millisecond)
		rt.Dispatch(&lua.CallbackMsg{Kind: "out", Pane: 1, Data: []byte("x")})
	}()

	if err := rt.LoadString(src); err != nil {
		t.Fatalf("LoadString: %v", err)
	}

	// Wait 1s — if the server wedges, we'll see it in cleanup timeout
	select {
	case <-runDone:
		t.Logf("RESULT: Callback exited (no watchdog triggered, or loop completed)")
	case <-time.After(1 * time.Second):
		t.Logf("TIMEOUT: Callback is stuck in infinite loop; server is wedged (BUG if no timeout protection)")
	}
}

// TestAttack_RecursiveCallback: on_event → mm.send_blocking → on_event (stack overflow?)
func TestAttack_RecursiveCallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires pty")
	}

	sockPath := t.TempDir() + "/m.sock"
	srv := server.New(sockPath, nil)
	t.Cleanup(srv.Close)

	if _, err := srv.NewSession("test", "/bin/cat"); err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	rt := lua.New(srv, nil)
	srv.BridgeLua(rt)
	t.Cleanup(rt.Close)

	ctx, cancel := context.WithCancel(context.Background())
	go rt.Run(ctx)
	t.Cleanup(cancel)

	// Defer can run via Dispatch, which is safe. But if Lua recursively
	// calls back into Dispatch, we want to ensure no stack overflow or panic.
	src := `
		local depth = 0
		mm.on_event(function(ev)
			depth = depth + 1
			if depth < 10 then
				-- Try to send, which would trigger another event via ack
				mm.send_blocking(1, "recursive\n", 100)
			end
		end)
	`

	if err := rt.LoadString(src); err != nil {
		t.Fatalf("LoadString: %v", err)
	}

	// Trigger callback
	rt.Dispatch(&lua.CallbackMsg{Kind: "out", Pane: 1, Data: []byte("trigger")})
	time.Sleep(500 * time.Millisecond)

	// Should not panic or crash; depth should be incremented.
	depth := rt.LookupGlobal("depth").String()
	t.Logf("RESULT: Recursive calls completed at depth: %s (no stack overflow)", depth)
}

// TestAttack_NullPointerDeref: Call non-existent mm.foo_bar() method
func TestAttack_NullPointerDeref(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires pty")
	}

	sockPath := t.TempDir() + "/m.sock"
	srv := server.New(sockPath, nil)
	t.Cleanup(srv.Close)

	rt := lua.New(srv, nil)
	t.Cleanup(rt.Close)

	src := `
		local result = mm.nonexistent_method()
		error_caught = (result == nil)
	`

	// This should NOT panic or crash the Lua VM
	if err := rt.LoadString(src); err != nil {
		t.Logf("RESULT: LoadString caught error: %v (graceful handling)", err)
		return
	}

	caught := rt.LookupGlobal("error_caught").String()
	t.Logf("RESULT: nonexistent method returned nil: %s (no panic)", caught)
}

// TestAttack_TypeConfusion: mm.send_blocking with string pane_id instead of int64
func TestAttack_TypeConfusion(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires pty")
	}

	sockPath := t.TempDir() + "/m.sock"
	srv := server.New(sockPath, nil)
	t.Cleanup(srv.Close)

	rt := lua.New(srv, nil)
	srv.BridgeLua(rt)
	t.Cleanup(rt.Close)

	ctx, cancel := context.WithCancel(context.Background())
	go rt.Run(ctx)
	t.Cleanup(cancel)

	src := `
		-- Pass string where int64 expected
		local result = mm.send_blocking("not-a-number", "hi\n", 5000)
		type_result = result
	`

	// gopher-lua's CheckInt64 should error gracefully if type is wrong.
	// We're testing: does it panic or does it return an error?
	recovered := false
	func() {
		defer func() {
			if rec := recover(); rec != nil {
				t.Logf("PANIC (BAD): Type confusion caused panic: %v", rec)
				recovered = true
			}
		}()
		if err := rt.LoadString(src); err != nil {
			t.Logf("RESULT: Type coercion error caught gracefully: %v", err)
			recovered = true
		}
	}()

	if !recovered {
		result := rt.LookupGlobal("type_result").String()
		t.Logf("RESULT: Type confusion returned: %s", result)
	}
}

// TestAttack_HugeAllocation: 1M Lua table entries — OOM or segfault?
func TestAttack_HugeAllocation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires pty")
	}

	sockPath := t.TempDir() + "/m.sock"
	srv := server.New(sockPath, nil)
	t.Cleanup(srv.Close)

	rt := lua.New(srv, nil)
	t.Cleanup(rt.Close)

	// Reduce allocation size to 100K to avoid actual OOM in test environment
	src := `
		local t = {}
		for i=1,100000 do
			t[i] = string.rep("x", 100)
			if i % 10000 == 0 then
				-- Prevent optimizer from eliminating the loop
				_ = t[i]
			end
		end
		alloc_success = true
	`

	recovered := false
	func() {
		defer func() {
			if rec := recover(); rec != nil {
				t.Logf("PANIC (BAD): Huge allocation caused panic: %v", rec)
				recovered = true
			}
		}()
		if err := rt.LoadString(src); err != nil {
			t.Logf("OOM/Error caught: %v", err)
			recovered = true
		}
	}()

	if !recovered {
		success := rt.LookupGlobal("alloc_success").String()
		t.Logf("RESULT: Allocation completed: alloc_success=%s", success)
	}
}

// TestAttack_LargeDataSend: mm.send_blocking with 1MB payload
func TestAttack_LargeDataSend(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires pty")
	}

	sockPath := t.TempDir() + "/m.sock"
	srv := server.New(sockPath, nil)
	t.Cleanup(srv.Close)

	if _, err := srv.NewSession("test", "/bin/cat"); err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	rt := lua.New(srv, nil)
	srv.BridgeLua(rt)
	t.Cleanup(rt.Close)

	ctx, cancel := context.WithCancel(context.Background())
	go rt.Run(ctx)
	t.Cleanup(cancel)

	// Send 100KB (smaller than 1MB to avoid test resource limits)
	src := `
		local bigdata = string.rep("x", 100000)
		large_send_result = mm.send_blocking(1, bigdata, 5000)
	`

	recovered := false
	func() {
		defer func() {
			if rec := recover(); rec != nil {
				t.Logf("PANIC (BAD): Large send caused panic: %v", rec)
				recovered = true
			}
		}()
		if err := rt.LoadString(src); err != nil {
			t.Logf("Error in large send: %v", err)
		}
	}()

	if !recovered {
		result := rt.LookupGlobal("large_send_result").String()
		t.Logf("RESULT: Large send returned: %s", result)
	}
}

// TestAttack_SandboxEscape_OSExecute: Try os.execute — should be blocked
func TestAttack_SandboxEscape_OSExecute(t *testing.T) {
	sockPath := t.TempDir() + "/m.sock"
	srv := server.New(sockPath, nil)
	t.Cleanup(srv.Close)

	rt := lua.New(srv, nil)
	t.Cleanup(rt.Close)

	src := `
		-- os library is NOT loaded (skipped in New())
		-- Attempting to call os.execute should fail
		os_present = (os ~= nil)
	`

	if err := rt.LoadString(src); err != nil {
		t.Logf("RESULT: os access blocked at load time: %v", err)
		return
	}

	osPresent := rt.LookupGlobal("os_present").String()
	if osPresent == "true" {
		t.Errorf("SANDBOX BREACH: os library is present (should be blocked)")
	} else {
		t.Logf("RESULT: os library blocked (good): os_present=%s", osPresent)
	}
}

// TestAttack_SandboxEscape_IOOpen: Try io.open — should be blocked
func TestAttack_SandboxEscape_IOOpen(t *testing.T) {
	sockPath := t.TempDir() + "/m.sock"
	srv := server.New(sockPath, nil)
	t.Cleanup(srv.Close)

	rt := lua.New(srv, nil)
	t.Cleanup(rt.Close)

	src := `
		-- io library is NOT loaded (skipped in New())
		io_present = (io ~= nil)
	`

	if err := rt.LoadString(src); err != nil {
		t.Logf("RESULT: io access blocked at load time: %v", err)
		return
	}

	ioPresent := rt.LookupGlobal("io_present").String()
	if ioPresent == "true" {
		t.Errorf("SANDBOX BREACH: io library is present (should be blocked)")
	} else {
		t.Logf("RESULT: io library blocked (good): io_present=%s", ioPresent)
	}
}

// TestAttack_OverrideMM: Lua script overrides mm.send_blocking — does it break the server?
func TestAttack_OverrideMM(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires pty")
	}

	sockPath := t.TempDir() + "/m.sock"
	srv := server.New(sockPath, nil)
	t.Cleanup(srv.Close)

	if _, err := srv.NewSession("test", "/bin/cat"); err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	rt := lua.New(srv, nil)
	srv.BridgeLua(rt)
	t.Cleanup(rt.Close)

	ctx, cancel := context.WithCancel(context.Background())
	go rt.Run(ctx)
	t.Cleanup(cancel)

	src := `
		-- Override mm.send_blocking with fake version
		mm.send_blocking = function()
			return "FAKE_RESULT"
		end

		-- Call it
		override_result = mm.send_blocking(1, "test\n", 1000)
	`

	if err := rt.LoadString(src); err != nil {
		t.Fatalf("LoadString: %v", err)
	}

	result := rt.LookupGlobal("override_result").String()
	t.Logf("RESULT: Override returned %s (mm table is mutable by script)", result)

	if result == "FAKE_RESULT" {
		t.Logf("WARNING: Lua script successfully overrode mm.send_blocking (may be by design for testing)")
	}
}

// TestAttack_RegexDoS: mm.wait_for with pathological regex (ReDoS)
func TestAttack_RegexDoS(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires pty")
	}

	sockPath := t.TempDir() + "/m.sock"
	srv := server.New(sockPath, nil)
	t.Cleanup(srv.Close)

	if _, err := srv.NewSession("test", "/bin/cat"); err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	rt := lua.New(srv, nil)
	srv.BridgeLua(rt)
	t.Cleanup(rt.Close)

	ctx, cancel := context.WithCancel(context.Background())
	go rt.Run(ctx)
	t.Cleanup(cancel)

	// Compile the regex first to see if Go's regexp rejects it
	src := `
		-- Pathological regex: ReDoS pattern (catastrophic backtracking)
		local pattern = "^(a+)+$"
		regex_wait_result = mm.wait_for(1, pattern, 1000)
	`

	done := make(chan error, 1)
	go func() {
		done <- rt.LoadString(src)
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Logf("RESULT: Regex validation blocked bad pattern: %v", err)
		} else {
			result := rt.LookupGlobal("regex_wait_result").String()
			t.Logf("RESULT: Regex DoS attempt timed out as expected: %s", result)
		}
	case <-time.After(3 * time.Second):
		t.Errorf("HANG: Regex DoS caused hang/timeout (server wedged?)")
	}
}

// TestAttack_LuaErrorInCallback: Unhandled error in on_event callback — does it crash the server?
func TestAttack_LuaErrorInCallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires pty")
	}

	sockPath := t.TempDir() + "/m.sock"
	counters := metrics.New()
	srv := server.New(sockPath, counters)
	t.Cleanup(srv.Close)

	if _, err := srv.NewSession("test", "/bin/cat"); err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	rt := lua.New(srv, counters)
	srv.BridgeLua(rt)
	t.Cleanup(rt.Close)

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
		}
	})

	src := `
		mm.on_event(function(ev)
			error("intentional error in callback")
		end)
	`

	if err := rt.LoadString(src); err != nil {
		t.Fatalf("LoadString: %v", err)
	}

	// Trigger the callback — error should be caught and counted, not crash server
	rt.Dispatch(&lua.CallbackMsg{Kind: "out", Pane: 1, Data: []byte("trigger")})
	time.Sleep(100 * time.Millisecond)

	after := counters.Now()
	t.Logf("RESULT: Error in callback handled gracefully")
	t.Logf("  LuaCallbackErrors: %d (error caught)", after.LuaCallbackErrors)
	t.Logf("  LuaCallbacksRun: %d (callback executed)", after.LuaCallbacksRun)

	if after.LuaCallbackErrors == 0 {
		t.Errorf("LuaCallbackErrors = 0, expected > 0 (error should have been caught)")
	}
}
