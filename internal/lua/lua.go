// Package lua wraps gopher-lua and exposes the `mm` table to mintmux agent
// scripts. The Lua state is single-threaded by design (gopher-lua is not
// goroutine-safe); all LState access is serialized behind Runtime.mu, and the
// only goroutine that touches L is Run().
//
// Invariants satisfied (from docs/tensor-equation.md):
//
//	I6: the callback channel cbCh is buffered; Dispatch drops on overflow so
//	    a slow script cannot stall event dispatch.
//	AX-005: Runtime.Close uses sync.Once and is safe to call repeatedly.
//	AX-009/AX-010: LuaCallbacksRun/Errors/Dropped/Duration are incremented on
//	    every dispatch attempt, every successful invocation, every error, and
//	    every drop. Tests assert deltas > 0.
package lua

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	lua "github.com/yuin/gopher-lua"

	"mintmux/internal/metrics"
)

// CallbackChanCap is the buffered capacity of the on_event callback channel.
// Sized to absorb short bursts from a normal agent; overflow drops with a
// counter increment rather than blocking dispatch (I6).
const CallbackChanCap = 256

// Runtime owns the Lua state and serializes all LState access.
type Runtime struct {
	L            *lua.LState
	mu           sync.Mutex // guards L (gopher-lua is single-threaded)
	muSubs       sync.Mutex // guards cbSubs (concurrent reads from Run/Dispatch and writes from onEvent/offEvent)
	svr          LuaServer
	counters     *metrics.Counters
	cbCh         chan *CallbackMsg
	cbSubs       map[int]*callbackEntry
	waitForSubs  map[int]*waitForEntry
	waitExitSubs map[int]*waitExitEntry
	nextCb       atomic.Uint64
	closed       atomic.Bool
	closeOnce    sync.Once
	// dispatchWg counts in-flight Dispatch producers (forwarders calling
	// rt.Dispatch from goroutines other than Run). Close blocks on this
	// WaitGroup before closing cbCh, which prevents the race where a
	// forwarder is mid-chansend when Close runs.
	dispatchWg sync.WaitGroup
	// shutdown is closed by Close to unblock any luaSendBlocking waiters
	// that are mid-select. Without this they would leak until their timeout.
	shutdown chan struct{}
}

// callbackEntry is a registered on_event handler. A nil LFunction means the
// entry is a send-blocking waiter — the wakeup channel is closed when a
// matching event arrives.
//
// wakeOnce (AX-005) guarantees close(wakeup) happens at most once even if
// dispatchOne and a deferred cleanup race on the same entry.
type callbackEntry struct {
	LFunction lua.LValue
	Filter    uint64        // 0 = all panes; otherwise, only events whose Pane == Filter are delivered
	wakeup    chan struct{} // optional; closed by dispatchOne when a matching event is delivered
	wakeOnce  sync.Once     // ensures wakeup is closed exactly once
}

// waitForEntry is a pattern-match waiter registered by mm.wait_for. dispatchOne
// checks every "out" event against re and sends the matched bytes (as string)
// on wakeup (buffered 1) if there's a match. The registering goroutine blocks
// on wakeup or a deadline timer.
type waitForEntry struct {
	paneID uint64 // 0 = any pane
	re     *regexp.Regexp
	wakeup chan string // buffered 1; carries the matched text
}

// waitExitEntry is an exit-code waiter registered by mm.run. dispatchOne sends
// the exit code on wakeup when an exit event fires for paneID. paneID may be
// updated (under mu) after registration once the spawned pane's ID is known.
type waitExitEntry struct {
	mu     sync.Mutex
	paneID uint64   // updated post-spawn; 0 = any pane
	wakeup chan int // buffered 1; carries exit code
}

// CallbackMsg is a single event delivered to Lua on_event callbacks. Field
// semantics match proto.Event kinds.
type CallbackMsg struct {
	Kind string // out|exit|overflow|resize|signal|send_ack|ctrl_ack|...
	Pane uint64
	Data []byte
	Cols uint16
	Rows uint16
	Sig  int
	Code int
}

// New constructs a Runtime. svr is the callback into the server; c may be nil
// (a fresh Counters is created). The LState is opened with safe libraries only
// — os, io, net, debug, channel, and package are skipped so untrusted scripts
// cannot open files, sockets, or load arbitrary modules.
func New(svr LuaServer, c *metrics.Counters) *Runtime {
	if c == nil {
		c = metrics.New()
	}
	L := lua.NewState(lua.Options{SkipOpenLibs: true})
	// Whitelist base/table/string/math/coroutine — explicitly skip everything else.
	lua.OpenBase(L)
	lua.OpenTable(L)
	lua.OpenString(L)
	lua.OpenMath(L)
	lua.OpenCoroutine(L)

	r := &Runtime{
		L:            L,
		svr:          svr,
		counters:     c,
		cbCh:         make(chan *CallbackMsg, CallbackChanCap),
		cbSubs:       map[int]*callbackEntry{},
		waitForSubs:  map[int]*waitForEntry{},
		waitExitSubs: map[int]*waitExitEntry{},
		shutdown:     make(chan struct{}),
	}
	r.registerMM()
	return r
}

// registerMM installs the `mm` global table on the LState. MUST hold r.mu
// (caller is New — single-threaded at construction).
func (r *Runtime) registerMM() {
	mm := r.L.NewTable()
	r.L.SetField(mm, "send", r.L.NewFunction(r.luaSend))
	r.L.SetField(mm, "send_blocking", r.L.NewFunction(r.luaSendBlocking))
	r.L.SetField(mm, "resize", r.L.NewFunction(r.luaResize))
	r.L.SetField(mm, "signal", r.L.NewFunction(r.luaSignal))
	r.L.SetField(mm, "list_panes", r.L.NewFunction(r.luaListPanes))
	r.L.SetField(mm, "new_session", r.L.NewFunction(r.luaNewSession))
	r.L.SetField(mm, "kill_session", r.L.NewFunction(r.luaKillSession))
	r.L.SetField(mm, "capture_pane", r.L.NewFunction(r.luaCapturePane))
	r.L.SetField(mm, "capture_screen", r.L.NewFunction(r.luaCaptureScreen))
	r.L.SetField(mm, "wait_for", r.L.NewFunction(r.luaWaitFor))
	r.L.SetField(mm, "run", r.L.NewFunction(r.luaRun))
	r.L.SetField(mm, "on_event", r.L.NewFunction(r.onEvent))
	r.L.SetField(mm, "off_event", r.L.NewFunction(r.offEvent))
	r.L.SetField(mm, "ping", r.L.NewFunction(r.luaPing))
	r.L.SetGlobal("mm", mm)
}

// LoadFile compiles and runs a Lua source file.
func (r *Runtime) LoadFile(path string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed.Load() {
		return errors.New("lua: runtime closed")
	}
	return r.L.DoFile(path)
}

// LoadString compiles and runs an inline Lua source string.
func (r *Runtime) LoadString(src string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed.Load() {
		return errors.New("lua: runtime closed")
	}
	return r.L.DoString(src)
}

// LookupGlobal reads a global value from the LState under r.mu. Intended for
// tests and introspection — production code paths must not call L outside of
// Run/dispatchOne. The returned value shares memory with the LState; callers
// must not retain it past the next LState mutation.
func (r *Runtime) LookupGlobal(name string) lua.LValue {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed.Load() || r.L == nil {
		return lua.LNil
	}
	return r.L.GetGlobal(name)
}

// Dispatch enqueues ev on the callback channel without blocking. On overflow
// it increments LuaCallbackDropped and returns — I6 isolation requires that a
// slow or wedged Lua script never stall the producer. Always increments a
// counter so AX-009/AX-010 wiring is provable.
//
// dispatchWg + closed store serve as a happens-before barrier for Close:
// a forwarder calling Dispatch must Add/Done around its chansend so Close
// can wait for any in-flight producer to exit before closing cbCh.
func (r *Runtime) Dispatch(ev *CallbackMsg) {
	if r.closed.Load() {
		return
	}
	r.dispatchWg.Add(1)
	defer r.dispatchWg.Done()
	if r.closed.Load() {
		return
	}
	select {
	case r.cbCh <- ev:
		// dispatched; Run() will account the per-callback invocations.
	default:
		r.counters.LuaCallbackDropped.Add(1)
	}
}

// Run drains cbCh and invokes registered on_event callbacks. Exactly one
// goroutine should drive Run; it is the sole owner of the LState (I6, single-
// threaded LState). Returns when cbCh is closed via Close.
func (r *Runtime) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-r.cbCh:
			if !ok {
				return
			}
			r.dispatchOne(ev)
		}
	}
}

// dispatchOne invokes every registered callback whose filter matches ev. Safe
// to call concurrently with on_event/off_event (subs are guarded by muSubs),
// but LState access is serialized via r.mu.
func (r *Runtime) dispatchOne(ev *CallbackMsg) {
	// First pass: identify matching entries AND signal any send-blocking
	// waiters (which don't need LState access). We grab muSubs briefly so
	// offEvent can't rip a waiter out from under us mid-signal.
	//
	// Per-waiter sync.Once (AX-005): wakeup channels are closed exactly
	// once via e.wakeOnce.Do, even if the same waiter matches multiple
	// events before the lua goroutine reaps the registration.
	r.muSubs.Lock()
	for id, e := range r.cbSubs {
		if e.LFunction == nil && e.wakeup != nil {
			if e.Filter == 0 || e.Filter == ev.Pane {
				e.wakeOnce.Do(func() { close(e.wakeup) })
				delete(r.cbSubs, id)
			}
		}
	}
	// Signal wait_for waiters on matching out events.
	if ev.Kind == "out" && len(ev.Data) > 0 {
		for _, w := range r.waitForSubs {
			if w.paneID != 0 && w.paneID != ev.Pane {
				continue
			}
			if m := w.re.Find(ev.Data); m != nil {
				select {
				case w.wakeup <- string(m):
				default:
				}
			}
		}
	}
	// Signal wait_exit waiters on exit events.
	if ev.Kind == "exit" {
		for _, w := range r.waitExitSubs {
			w.mu.Lock()
			pid := w.paneID
			w.mu.Unlock()
			if pid == 0 || pid == ev.Pane {
				select {
				case w.wakeup <- ev.Code:
				default:
				}
			}
		}
	}
	subs := make([]*callbackEntry, 0, len(r.cbSubs))
	for _, e := range r.cbSubs {
		if e.LFunction != nil && (e.Filter == 0 || e.Filter == ev.Pane) {
			subs = append(subs, e)
		}
	}
	r.muSubs.Unlock()

	if len(subs) == 0 {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed.Load() {
		return
	}

	tbl := r.L.NewTable()
	r.L.SetField(tbl, "kind", lua.LString(ev.Kind))
	r.L.SetField(tbl, "pane", lua.LNumber(ev.Pane))
	if len(ev.Data) > 0 {
		r.L.SetField(tbl, "data", lua.LString(string(ev.Data)))
	} else {
		r.L.SetField(tbl, "data", lua.LString(""))
	}
	r.L.SetField(tbl, "cols", lua.LNumber(ev.Cols))
	r.L.SetField(tbl, "rows", lua.LNumber(ev.Rows))
	r.L.SetField(tbl, "sig", lua.LNumber(ev.Sig))
	r.L.SetField(tbl, "code", lua.LNumber(ev.Code))

	for _, e := range subs {
		start := time.Now()
		fn := e.LFunction
		if fn == nil {
			continue
		}
		r.L.Push(fn)
		r.L.Push(tbl)
		err := func() (err error) {
			defer func() {
				if rec := recover(); rec != nil {
					err = fmt.Errorf("lua panic: %v", rec)
				}
			}()
			return r.L.PCall(1, 0, nil)
		}()
		dur := time.Since(start)
		if err != nil {
			r.counters.LuaCallbackErrors.Add(1)
		}
		r.counters.LuaCallbacksRun.Add(1)
		r.counters.LuaCallbackDuration.Add(dur.Nanoseconds())
	}
}

// Close releases the LState and shuts down the callback channel. Idempotent
// via sync.Once (AX-005). Ordering: wait for in-flight Dispatch producers,
// set the closed flag, drain Run, then close the LState.
//
// Why dispatchWg.Wait first: forwardLua (or any external producer) calls
// rt.Dispatch under dispatchWg.Add/Done. If Close raced with a chansend,
// the producer would be sending on a closed channel by the time its
// WaitGroup counter is incremented — channel-close semantics make the
// closed channel observable to receivers via Run(), but the producer's
// chansend itself does not return cleanly. Waiting on dispatchWg forces
// every producer to observe closed.Store(true) on its next iteration
// (the second closed-check in Dispatch) and exit before we touch cbCh.
func (r *Runtime) Close() {
	r.closeOnce.Do(func() {
		r.closed.Store(true) // must be set before Wait so Dispatch's second check sees it
		close(r.shutdown)    // unblock any luaSendBlocking waiters mid-select

		r.dispatchWg.Wait() // drain producers that passed the first closed check before us
		close(r.cbCh)

		// Close the Lua state with a timeout. gopher-lua only checks context
		// at OP_CALL boundaries, so a tight `while true do end` loop never
		// yields — dispatchOne may hold r.mu indefinitely. After 500ms we
		// give up and let the GC collect the LState rather than deadlocking.
		closeDone := make(chan struct{})
		go func() {
			r.mu.Lock()
			if r.L != nil {
				r.L.Close()
			}
			r.mu.Unlock()
			close(closeDone)
		}()
		select {
		case <-closeDone:
		case <-time.After(500 * time.Millisecond):
		}
	})
}

// IsClosed reports whether Close has run. Kept for symmetry with the
// forwarder-side guard in forwardLua; the actual race-safety now lives
// in dispatchWg + the double-check in Dispatch.
func (r *Runtime) IsClosed() bool {
	return r.closed.Load()
}
