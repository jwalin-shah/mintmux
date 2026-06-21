package lua

import (
	lua "github.com/yuin/gopher-lua"
)

// onEvent: mm.on_event(fn [, filter_pane_id]) -> reg_id (int)
//
// Registers fn to be invoked for every dispatched event whose Pane matches
// filter (0 means "all panes"). Returns a positive registration id that the
// caller can pass to mm.off_event to unregister.
//
// MUST be called from a Go function bound to the LState — it acquires r.muSubs
// to safely mutate cbSubs from the script execution thread.
func (r *Runtime) onEvent(L *lua.LState) int {
	fn := L.CheckFunction(1)
	var filter uint64
	if L.GetTop() >= 2 {
		filter = uint64(L.CheckInt64(2))
	}
	r.muSubs.Lock()
	defer r.muSubs.Unlock()
	id := int(r.nextCb.Add(1))
	r.cbSubs[id] = &callbackEntry{
		LFunction: fn,
		Filter:    filter,
	}
	L.Push(lua.LNumber(id))
	return 1
}

// offEvent: mm.off_event(reg_id) -> true if removed, false if no such id.
func (r *Runtime) offEvent(L *lua.LState) int {
	id := int(L.CheckInt64(1))
	r.muSubs.Lock()
	defer r.muSubs.Unlock()
	if _, ok := r.cbSubs[id]; !ok {
		L.Push(lua.LFalse)
		return 1
	}
	delete(r.cbSubs, id)
	L.Push(lua.LTrue)
	return 1
}
