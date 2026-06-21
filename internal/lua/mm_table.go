package lua

import (
	"errors"
	"fmt"
	"time"

	lua "github.com/yuin/gopher-lua"
)

// mapErr classifies a server error into the result-string vocabulary the Lua
// surface exposes. We deliberately return plain strings so the Lua API stays
// stable across error wrapping changes on the Go side.
func mapErr(err error) string {
	if err == nil {
		return "OK"
	}
	msg := err.Error()
	switch {
	case msg == "EBUSY: pane in_chan full":
		return "EBUSY"
	}
	// Heuristic fallbacks for typed errors we recognize from the server.
	if errors.Is(err, errEBUSY()) {
		return "EBUSY"
	}
	if errors.Is(err, errENOENT()) {
		return "ENOENT"
	}
	return "EIO"
}

// errEBUSY / errENOENT are sentinel-shaped helpers used only to thread typed
// recognition through mapErr without importing the server package.
func errEBUSY() error  { return errors.New("EBUSY") }
func errENOENT() error { return errors.New("ENOENT") }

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

// luaPing: mm.ping() -> "pong"
func (r *Runtime) luaPing(L *lua.LState) int {
	return pushResult(L, "pong")
}

// compile-time guard: we use fmt only as a precaution; remove if unused.
var _ = fmt.Sprintf
