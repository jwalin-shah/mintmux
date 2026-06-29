package lua

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	lua "github.com/yuin/gopher-lua"

	"mintmux/internal/pane"
)

// mapErr classifies a server error into the result-string vocabulary the Lua
// surface exposes. We deliberately return plain strings so the Lua API stays
// stable across error wrapping changes on the Go side. Recognition is by
// errors.Is against the shared sentinel pane.ErrPaneNotFound
// heuristics.
func mapErr(err error) string {
	if err == nil {
		return "OK"
	}
	if errors.Is(err, pane.ErrPaneNotFound) {
		return "ENOENT"
	}
	// Pane-side error string for in_chan full. Recognized by exact match
	// (not substring) to keep mapErr's contract tight.
	if err.Error() == "EBUSY: pane in_chan full" {
		return "EBUSY"
	}
	return "EIO"
}

// pushResult pushes a Lua string result and returns 1.
func pushResult(L *lua.LState, s string) int {
	L.Push(lua.LString(s))
	return 1
}

// luaSend: mm.send(pane_id, data) -> "OK"|"EBUSY"|"ENOENT"|"EIO"
func (r *Runtime) luaSend(L *lua.LState) int {
	paneID := uint64(L.CheckInt64(1))
	data := []byte(L.CheckString(2))
	err := r.svr.SendPane(paneID, 0, data)
	return pushResult(L, mapErr(err))
}

// luaSendBlocking: mm.send_blocking(pane_id, data, timeout_ms) -> "OK"|"ETIMEDOUT"|...
//
// Blocks the calling Go goroutine (not the Lua VM) on a per-pane waiter
// channel that dispatchOne closes when a matching send_ack arrives. We do
// NOT freeze the LState — gopher-lua is single-threaded, so freezing it
// would freeze every other on_event handler. Instead we hold the
// dispatcher goroutine via select+timeout and return the result as a Lua
// string when the goroutine is resumed by Run().
//
// sync.Once per waiter (AX-005): dispatchOne may observe the same wakeup
// channel multiple times across concurrent sends; the close-with-default
// in dispatchOne ensures we never close twice.
func (r *Runtime) luaSendBlocking(L *lua.LState) int {
	paneID := uint64(L.CheckInt64(1))
	data := []byte(L.CheckString(2))
	timeoutMS := L.CheckInt(3)

	// Fast path: if the send fails synchronously, return immediately.
	if err := r.svr.SendPane(paneID, 0, data); err != nil {
		return pushResult(L, mapErr(err))
	}

	// Register a one-shot filter for this pane and wait for an ack event.
	waiter := make(chan struct{}, 1)
	id := int(r.nextCb.Add(1))
	r.muSubs.Lock()
	r.cbSubs[id] = &callbackEntry{
		LFunction: nil, // sentinel — we only use it as a registration token
		Filter:    paneID,
		wakeup:    waiter,
	}
	r.muSubs.Unlock()
	defer func() {
		r.muSubs.Lock()
		delete(r.cbSubs, id)
		r.muSubs.Unlock()
	}()

	deadline := time.NewTimer(time.Duration(timeoutMS) * time.Millisecond)
	defer deadline.Stop()
	select {
	case <-waiter:
		return pushResult(L, "OK")
	case <-deadline.C:
		return pushResult(L, "ETIMEDOUT")
	case <-r.shutdown:
		return pushResult(L, "ENODEV")
	}
}

// luaResize: mm.resize(pane_id, cols, rows) -> "OK"|"EINVAL"|"ENOENT"|"EIO"
func (r *Runtime) luaResize(L *lua.LState) int {
	paneID := uint64(L.CheckInt64(1))
	cols := uint16(L.CheckInt(2))
	rows := uint16(L.CheckInt(3))
	err := r.svr.ResizePane(paneID, cols, rows)
	return pushResult(L, mapErr(err))
}

// luaSignal: mm.signal(pane_id, sig) -> "OK"|"EINVAL"|"ENOENT"|"EIO"
func (r *Runtime) luaSignal(L *lua.LState) int {
	paneID := uint64(L.CheckInt64(1))
	sig := L.CheckInt(2)
	err := r.svr.SignalPane(paneID, sig)
	return pushResult(L, mapErr(err))
}

// luaListPanes: mm.list_panes() -> { {id, session, command}, ... }
func (r *Runtime) luaListPanes(L *lua.LState) int {
	panes := r.svr.ListPanes()
	tbl := L.NewTable()
	for i, p := range panes {
		row := L.NewTable()
		L.SetField(row, "id", lua.LNumber(p.ID))
		L.SetField(row, "session", lua.LString(p.Session))
		L.SetField(row, "command", lua.LString(p.Command))
		tbl.RawSetInt(i+1, row)
	}
	L.Push(tbl)
	return 1
}

// luaNewSession: mm.new_session(name, cmd) -> session_name | "EINVAL"|"EIO"
func (r *Runtime) luaNewSession(L *lua.LState) int {
	name := L.CheckString(1)
	cmd := L.CheckString(2)
	s, err := r.svr.NewSession(name, cmd)
	if err != nil {
		return pushResult(L, mapErr(err))
	}
	return pushResult(L, s)
}

// luaKillSession: mm.kill_session(name) -> "OK"|"ENOENT"|"EIO"
func (r *Runtime) luaKillSession(L *lua.LState) int {
	name := L.CheckString(1)
	err := r.svr.KillSession(name)
	return pushResult(L, mapErr(err))
}

// luaCapturePane: mm.capture_pane(pane_id) -> string | "ENOENT"|"EIO"
// luaCapturePane: mm.capture_pane(pane_id, max_bytes) -> string | ...
//
// Returns the pane's recent scrollback as a Lua string. max_bytes is an
// optional truncation hint — only the last N bytes are returned when > 0.
// Errors are returned as result strings so the Lua API matches the rest of
// the mm.* surface; the actual byte payload is on the success path.
func (r *Runtime) luaCapturePane(L *lua.LState) int {
	paneID := uint64(L.CheckInt64(1))
	maxBytes := 0
	if L.GetTop() >= 2 {
		maxBytes = L.CheckInt(2)
	}
	data, err := r.svr.CapturePane(paneID, maxBytes)
	if err != nil {
		return pushResult(L, mapErr(err))
	}
	// Strip \r from PTY output — the PTY line discipline emits \r\n for every
	// \n (ONLCR). Agents want clean text; raw bytes stay in the ring for
	// potential future terminal emulation.
	clean := strings.ReplaceAll(string(data), "\r\n", "\n")
	clean = strings.ReplaceAll(clean, "\r", "")
	L.Push(lua.LString(clean))
	return 1
}

// luaCaptureScreen: mm.capture_screen(pane_id, cols, rows) -> rendered_text | "ENOENT"
//
// Returns the pane's recent scrollback rendered through the VT parser as clean
// screen text (all ANSI/VT sequences stripped). cols/rows define the terminal
// viewport for rendering; defaults to 80x24 if 0.
func (r *Runtime) luaCaptureScreen(L *lua.LState) int {
	paneID := uint64(L.CheckInt64(1))
	cols := L.CheckInt(2)
	rows := L.CheckInt(3)
	if cols <= 0 {
		cols = 80
	}
	if rows <= 0 {
		rows = 24
	}
	text, err := r.svr.CaptureScreen(paneID, cols, rows)
	if err != nil {
		return pushResult(L, mapErr(err))
	}
	L.Push(lua.LString(text))
	return 1
}

// luaWaitFor: mm.wait_for(pane_id, pattern, timeout_ms) -> matched_text | "ETIMEDOUT" | "EINVAL"
//
// Blocks until pane output matches the Go regex pattern or the deadline fires.
// On match returns the matched bytes as a Lua string. On timeout returns "ETIMEDOUT".
// Bad regex returns "EINVAL". Uses the same muSubs lock as cbSubs (no second mutex).
func (r *Runtime) luaWaitFor(L *lua.LState) int {
	paneID := uint64(L.CheckInt64(1))
	pattern := L.CheckString(2)
	timeoutMS := L.CheckInt(3)

	re, err := regexp.Compile(pattern)
	if err != nil {
		return pushResult(L, "EINVAL")
	}

	wakeup := make(chan string, 1)
	id := int(r.nextCb.Add(1))
	entry := &waitForEntry{paneID: paneID, re: re, wakeup: wakeup}

	r.muSubs.Lock()
	r.waitForSubs[id] = entry
	r.muSubs.Unlock()

	defer func() {
		r.muSubs.Lock()
		delete(r.waitForSubs, id)
		r.muSubs.Unlock()
	}()

	deadline := time.NewTimer(time.Duration(timeoutMS) * time.Millisecond)
	defer deadline.Stop()

	select {
	case text := <-wakeup:
		L.Push(lua.LString(text))
		return 1
	case <-deadline.C:
		return pushResult(L, "ETIMEDOUT")
	}
}

// luaRun: mm.run(cmd, timeout_ms) -> output, exit_code
//
// High-level helper: spawns a session running cmd, waits for the process to
// exit, captures the scrollback, kills the session, and returns clean output
// plus the exit code. Blocks for up to timeout_ms milliseconds.
//
// On timeout returns ("", -1). On spawn error returns (err_string, -1).
// Output has \r stripped (PTY ONLCR artefact).
func (r *Runtime) luaRun(L *lua.LState) int {
	cmd := L.CheckString(1)
	timeoutMS := L.CheckInt(2)

	// Register an exit waiter with paneID=0 (any pane) BEFORE spawning so we
	// can't miss the exit event if the process is very fast.
	wakeup := make(chan int, 1)
	id := int(r.nextCb.Add(1))
	entry := &waitExitEntry{wakeup: wakeup}
	r.muSubs.Lock()
	r.waitExitSubs[id] = entry
	r.muSubs.Unlock()
	defer func() {
		r.muSubs.Lock()
		delete(r.waitExitSubs, id)
		r.muSubs.Unlock()
	}()

	// Spawn a uniquely-named session.
	sessName := fmt.Sprintf("mm-run-%d", r.nextCb.Add(1))
	if _, err := r.svr.NewSession(sessName, cmd); err != nil {
		L.Push(lua.LString(mapErr(err)))
		L.Push(lua.LNumber(-1))
		return 2
	}

	// Find the new pane ID and narrow the exit waiter to it.
	var paneID uint64
	for _, p := range r.svr.ListPanes() {
		if p.Session == sessName {
			paneID = p.ID
			break
		}
	}
	if paneID != 0 {
		entry.mu.Lock()
		entry.paneID = paneID
		entry.mu.Unlock()
	}

	// Wait for exit.
	deadline := time.NewTimer(time.Duration(timeoutMS) * time.Millisecond)
	defer deadline.Stop()

	var code int
	select {
	case code = <-wakeup:
	case <-deadline.C:
		_ = r.svr.KillSession(sessName)
		L.Push(lua.LString(""))
		L.Push(lua.LNumber(-1))
		return 2
	}

	// Capture scrollback and clean up.
	data, _ := r.svr.CapturePane(paneID, 0)
	clean := strings.ReplaceAll(string(data), "\r\n", "\n")
	clean = strings.ReplaceAll(clean, "\r", "")
	_ = r.svr.KillSession(sessName)

	L.Push(lua.LString(clean))
	L.Push(lua.LNumber(code))
	return 2
}

// luaPing: mm.ping() -> "pong"
func (r *Runtime) luaPing(L *lua.LState) int {
	return pushResult(L, "pong")
}
