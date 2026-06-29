package lua

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	lua "github.com/yuin/gopher-lua"

	"mintmux/internal/metrics"
)

// fakeServer is a hand-rolled LuaServer used by tests. All call records are
// captured into slices the test asserts on.
type fakeServer struct {
	mu sync.Mutex

	// Per-method last-call arguments.
	lastSend    *fakeSend
	lastResize  *fakeResize
	lastSignal  *fakeSignal
	listPanesR  []PaneInfo
	listErr     error
	sendErr     error
	resizeErr   error
	signalErr   error
	newSessRet  string
	newSessErr  error
	killSessErr error

	// capture_pane stub fields.
	captureRet []byte
	captureErr error

	// capture_screen stub fields.
	captureScreenRet string
	captureScreenErr error

	// Counters so tests can assert the binding really invoked the right path.
	sendCalls, resizeCalls, signalCalls, listCalls, newCalls, killCalls, captureCalls, captureScreenCalls atomic.Uint64
}

type fakeSend struct {
	Pane uint64
	From uint64
	Data []byte
}
type fakeResize struct {
	Pane uint64
	Cols uint16
	Rows uint16
}
type fakeSignal struct {
	Pane uint64
	Sig  int
}

func (f *fakeServer) SendPane(paneID, from uint64, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sendCalls.Add(1)
	f.lastSend = &fakeSend{Pane: paneID, From: from, Data: append([]byte(nil), data...)}
	return f.sendErr
}

func (f *fakeServer) ResizePane(paneID uint64, cols, rows uint16) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resizeCalls.Add(1)
	f.lastResize = &fakeResize{Pane: paneID, Cols: cols, Rows: rows}
	return f.resizeErr
}

func (f *fakeServer) SignalPane(paneID uint64, sig int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.signalCalls.Add(1)
	f.lastSignal = &fakeSignal{Pane: paneID, Sig: sig}
	return f.signalErr
}

func (f *fakeServer) ListPanes() []PaneInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls.Add(1)
	if f.listErr != nil {
		return nil
	}
	out := make([]PaneInfo, len(f.listPanesR))
	copy(out, f.listPanesR)
	return out
}

func (f *fakeServer) NewSession(name, cmd string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.newCalls.Add(1)
	if f.newSessErr != nil {
		return "", f.newSessErr
	}
	if f.newSessRet != "" {
		return f.newSessRet, nil
	}
	return name, nil
}

func (f *fakeServer) KillSession(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.killCalls.Add(1)
	return f.killSessErr
}

func (f *fakeServer) CapturePane(paneID uint64, maxBytes int) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.captureCalls.Add(1)
	return f.captureRet, f.captureErr
}

func (f *fakeServer) CaptureScreen(paneID uint64, cols, rows int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.captureScreenCalls.Add(1)
	return f.captureScreenRet, f.captureScreenErr
}

// TestNew_TableRegistered verifies that New installs the mm global table and
// that its top-level functions are invokable without error.
func TestNew_TableRegistered(t *testing.T) {
	svr := &fakeServer{}
	r := New(svr, metrics.New())
	defer r.Close()

	if err := r.LoadString("return mm.ping()"); err != nil {
		t.Fatalf("ping: %v", err)
	}
	v := r.L.Get(-1)
	r.L.Pop(1)
	if got, want := v.String(), "pong"; got != want {
		t.Fatalf("ping() = %q, want %q", got, want)
	}
}

// TestMM_BasicCalls verifies the Go-to-Lua bindings for send/resize/signal/
// list_panes propagate arguments and return result strings.
func TestMM_BasicCalls(t *testing.T) {
	svr := &fakeServer{
		listPanesR: []PaneInfo{
			{ID: 1, Session: "s1", Command: "bash"},
			{ID: 2, Session: "s1", Command: "vim"},
		},
	}
	r := New(svr, metrics.New())
	defer r.Close()

	src := `
		local s1 = mm.send(42, "hello")
		local s2 = mm.resize(42, 80, 24)
		local s3 = mm.signal(42, 15)
		local ps = mm.list_panes()
		local sess = mm.new_session("alpha", "bash")
		local kill = mm.kill_session("alpha")
		return s1, s2, s3, #ps, sess, kill
	`
	if err := r.LoadString(src); err != nil {
		t.Fatalf("load: %v", err)
	}
	defer r.L.Pop(6)

	if got := r.L.Get(-6).String(); got != "OK" {
		t.Errorf("send result = %q, want OK", got)
	}
	if got := r.L.Get(-5).String(); got != "OK" {
		t.Errorf("resize result = %q, want OK", got)
	}
	if got := r.L.Get(-4).String(); got != "OK" {
		t.Errorf("signal result = %q, want OK", got)
	}
	if got := r.L.Get(-3); luaAsInt(t, r, got) != 2 {
		t.Errorf("list_panes length = %v, want 2", got)
	}
	if got := r.L.Get(-2).String(); got != "alpha" {
		t.Errorf("new_session = %q, want alpha", got)
	}
	if got := r.L.Get(-1).String(); got != "OK" {
		t.Errorf("kill_session = %q, want OK", got)
	}

	if svr.sendCalls.Load() != 1 {
		t.Errorf("send calls = %d, want 1", svr.sendCalls.Load())
	}
	if svr.lastSend == nil || svr.lastSend.Pane != 42 || string(svr.lastSend.Data) != "hello" {
		t.Errorf("lastSend = %+v, want pane=42 data=hello", svr.lastSend)
	}
	if svr.resizeCalls.Load() != 1 || svr.lastResize == nil || svr.lastResize.Cols != 80 || svr.lastResize.Rows != 24 {
		t.Errorf("lastResize = %+v", svr.lastResize)
	}
	if svr.signalCalls.Load() != 1 || svr.lastSignal == nil || svr.lastSignal.Sig != 15 {
		t.Errorf("lastSignal = %+v", svr.lastSignal)
	}
	if svr.listCalls.Load() != 1 {
		t.Errorf("list calls = %d, want 1", svr.listCalls.Load())
	}
	if svr.newCalls.Load() != 1 {
		t.Errorf("new_session calls = %d, want 1", svr.newCalls.Load())
	}
	if svr.killCalls.Load() != 1 {
		t.Errorf("kill_session calls = %d, want 1", svr.killCalls.Load())
	}
}

// TestOnEvent_DispatchRunsCallback is the AX-009/AX-010 wiring test. We load a
// script that registers an on_event handler, then dispatch a synthetic event
// and assert the callback ran (LuaCallbacksRun > 0, duration > 0).
func TestOnEvent_DispatchRunsCallback(t *testing.T) {
	svr := &fakeServer{}
	c := metrics.New()
	r := New(svr, c)
	defer r.Close()

	src := `
		counter = 0
		mm.on_event(function(ev)
			if ev.kind == "out" and ev.pane == 7 then
				counter = counter + 1
			end
		end)
		mm.send(1, "hello")
	`
	if err := r.LoadString(src); err != nil {
		t.Fatalf("load: %v", err)
	}

	// Drive Run() in a goroutine; cancel via ctx to stop it cleanly.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		r.Run(ctx)
		close(done)
	}()

	r.Dispatch(&CallbackMsg{Kind: "out", Pane: 7, Data: []byte("hi")})

	// Poll up to 2s for the callback counter (Lua is async w.r.t. Dispatch).
	deadline := time.Now().Add(2 * time.Second)
	var counterVal lua.LValue
	for time.Now().Before(deadline) {
		v := r.LookupGlobal("counter")
		if n, ok := v.(lua.LNumber); ok && float64(n) == 1 {
			counterVal = n
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	cancel()
	r.Close()
	<-done

	got, ok := counterVal.(lua.LNumber)
	if !ok {
		t.Fatalf("counter not numeric: %T", counterVal)
	}
	if float64(got) != 1 {
		t.Fatalf("counter = %v, want 1", got)
	}
	if got := c.LuaCallbacksRun.Load(); got != 1 {
		t.Errorf("LuaCallbacksRun = %d, want 1 (AX-009/AX-010 wiring)", got)
	}
	if got := c.LuaCallbackDuration.Load(); got <= 0 {
		t.Errorf("LuaCallbackDuration = %d, want > 0 (AX-009/AX-010 wiring)", got)
	}
}

// TestDispatch_OverflowDropsWithoutBlocking is the I6 isolation test: a
// blocked Run goroutine + a flood of Dispatch calls must NOT block Dispatch.
// We assert the dropped counter increments past zero. We use a coroutine-
// yielding infinite loop so the LState stays well-behaved (yielding releases
// the goroutine that drives the VM back to Run, which is what we want).
func TestDispatch_OverflowDropsWithoutBlocking(t *testing.T) {
	svr := &fakeServer{}
	c := metrics.New()
	r := New(svr, c)
	defer r.Close()

	// Register a callback that yields forever. Each yield lets Run pick up
	// the next event from cbCh; that's exactly the path we want to flood.
	if err := r.LoadString(`
		mm.on_event(function(ev)
			while true do coroutine.yield() end
		end)
	`); err != nil {
		t.Fatalf("load: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		r.Run(ctx)
		close(done)
	}()

	// Push a sentinel event to ensure Run has called into the handler.
	r.Dispatch(&CallbackMsg{Kind: "out", Pane: 1, Data: []byte("x")})

	// Give Run a moment to invoke the handler.
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if c.LuaCallbacksRun.Load() >= 1 {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}

	// Now flood Dispatch — the test fails if this blocks.
	doneFlood := make(chan struct{})
	go func() {
		for i := 0; i < CallbackChanCap*4; i++ {
			r.Dispatch(&CallbackMsg{Kind: "out", Pane: uint64(i), Data: []byte("y")})
		}
		close(doneFlood)
	}()
	select {
	case <-doneFlood:
	case <-time.After(2 * time.Second):
		cancel()
		r.Close()
		<-done
		t.Fatal("Dispatch blocked (I6 isolation violated)")
	}

	if got := c.LuaCallbackDropped.Load(); got == 0 {
		cancel()
		r.Close()
		<-done
		t.Errorf("LuaCallbackDropped = 0, want > 0 (AX-009/AX-010 wiring)")
	}

	cancel()
	r.Close()
	<-done
}

// TestSendBlocking_Timeout verifies ETIMEDOUT is returned when no ack arrives
// within the deadline. AX-004: timeouts must be honored, not silently
// unbounded.
func TestSendBlocking_Timeout(t *testing.T) {
	svr := &fakeServer{}
	r := New(svr, metrics.New())
	defer r.Close()

	src := `
		local r = mm.send_blocking(7, "x", 50)
		return r
	`
	if err := r.LoadString(src); err != nil {
		t.Fatalf("load: %v", err)
	}
	v := r.L.Get(-1)
	r.L.Pop(1)

	if got, want := v.String(), "ETIMEDOUT"; got != want {
		t.Fatalf("send_blocking result = %q, want %q", got, want)
	}
	if svr.sendCalls.Load() != 1 {
		t.Errorf("send calls = %d, want 1", svr.sendCalls.Load())
	}
}

// TestOnEvent_OffUnregisters verifies that off_event removes a registration.
func TestOnEvent_OffUnregisters(t *testing.T) {
	svr := &fakeServer{}
	c := metrics.New()
	r := New(svr, c)
	defer r.Close()

	src := `
		counter = 0
		id = mm.on_event(function(ev) counter = counter + 1 end)
		mm.off_event(id)
	`
	if err := r.LoadString(src); err != nil {
		t.Fatalf("load: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		r.Run(ctx)
		close(done)
	}()

	r.Dispatch(&CallbackMsg{Kind: "out", Pane: 1, Data: []byte("a")})

	// Wait briefly for the message to traverse the channel; counter should
	// stay 0 because the registration was removed.
	time.Sleep(100 * time.Millisecond)

	// Snapshot counter BEFORE Close — after Close the LState stack is freed.
	counterVal := r.LookupGlobal("counter")

	cancel()
	r.Close()
	<-done

	got, ok := counterVal.(lua.LNumber)
	if !ok {
		t.Fatalf("counter not numeric: %T", counterVal)
	}
	if float64(got) != 0 {
		t.Errorf("counter = %v, want 0 (off_event should unregister)", got)
	}
	if got := c.LuaCallbacksRun.Load(); got != 0 {
		t.Errorf("LuaCallbacksRun = %d, want 0 (no callbacks should fire)", got)
	}
}

// luaAsInt coerces an LValue to int64 (best-effort for test assertions).
func luaAsInt(t *testing.T, r *Runtime, v interface{}) int64 {
	t.Helper()
	switch n := v.(type) {
	case lua.LNumber:
		return int64(n)
	case lua.LString:
		f, _ := strconv.ParseFloat(string(n), 64)
		return int64(f)
	}
	t.Fatalf("not numeric: %T", v)
	return 0
}
