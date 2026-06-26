// lua_bridge.go is the live link from pane events to lua.Runtime. Without
// it, mm.send_blocking's wakeup channel would never close — nothing in
// production dispatches CallbackMsg into the runtime. With it, every pane
// event flows into every registered runtime.
//
// Architecture:
//   - luaBridge tracks registered runtimes and per-runtime, per-pane
//     subscriptions.
//   - BridgeLua adds a runtime to the bridge and subscribes to every
//     currently-live pane. New panes are subscribed on registerPane.
//   - subscribeLua is the per-pane forwarder goroutine: drain sub.Out
//     and call rt.Dispatch for every event.
//
// Threading: registerPane/unregisterPane are called under s.mu (they
// mutate s.panes), but the luaBridge mutex only guards the runtimes
// slice and the per-pane subscription map. Subscription setup releases
// s.mu before calling rt-callbacks, so a slow runtime cannot stall pane
// creation.
package server

import (
	"sync"

	"mintmux/internal/lua"
	"mintmux/internal/pane"
)

// luaSubscriberID is a reserved client id used by the Lua bridge. It is
// chosen so it never collides with s.nextClient (which uses Add(1) from
// 1, so any value above 1<<62 is safe for a realistic session length).
const luaSubscriberID uint64 = 1 << 62

// luaBridge holds the live bindings between *Server panes and registered
// *lua.Runtime instances.
type luaBridge struct {
	mu       sync.Mutex
	runtimes []*lua.Runtime
	// paneID -> per-runtime forwarder done channels. We track one
	// done-channel-per-(paneID, runtime-index) so each runtime has its own
	// goroutine that we can stop independently.
	subs map[uint64]map[int]chan struct{}
}

func newLuaBridge() *luaBridge {
	return &luaBridge{subs: map[uint64]map[int]chan struct{}{}}
}

// BridgeLua adds rt to the bridge. It subscribes rt to every currently-
// live pane. New panes will be subscribed automatically as they are
// registered (see Server.registerPane). The runtime is fed via its
// callback channel — no LState access happens here.
func (s *Server) BridgeLua(rt *lua.Runtime) {
	if rt == nil {
		return
	}
	s.luaB.mu.Lock()
	s.luaB.runtimes = append(s.luaB.runtimes, rt)
	runtimes := append([]*lua.Runtime(nil), s.luaB.runtimes...)
	s.luaB.mu.Unlock()

	s.mu.RLock()
	panes := make([]*pane.Pane, 0, len(s.panes))
	for _, p := range s.panes {
		panes = append(panes, p)
	}
	s.mu.RUnlock()

	rtIdx := len(runtimes) - 1
	for _, p := range panes {
		s.subscribeLua(p, rtIdx)
	}
}

// subscribeLua registers a per-pane subscriber for runtime index rtIdx and
// starts a forwarder goroutine that converts proto.Event → lua.CallbackMsg
// and calls rt.Dispatch. The forwarder exits on:
//
//   - the per-forwarder done channel (closed by unregisterPane or
//     BridgeLua removal),
//   - a Kind == "exit" event (the pane is gone),
//   - sub.Dead (the pane's per-sub channel is fully wedged).
func (s *Server) subscribeLua(p *pane.Pane, rtIdx int) {
	if p == nil {
		return
	}
	s.luaB.mu.Lock()
	defer s.luaB.mu.Unlock()
	runtimes := s.luaB.runtimes
	if rtIdx < 0 || rtIdx >= len(runtimes) {
		return
	}
	rt := runtimes[rtIdx]
	perPane, ok := s.luaB.subs[p.ID]
	if !ok {
		perPane = map[int]chan struct{}{}
		s.luaB.subs[p.ID] = perPane
	}
	if _, dup := perPane[rtIdx]; dup {
		return
	}
	sub := p.Subscribe(luaSubscriberID)
	done := make(chan struct{})
	perPane[rtIdx] = done
	go s.forwardLua(p, rt, sub, done)
}

// forwardLua drains sub.Out and forwards each event into rt. It is the
// single ingress that turns proto.Event into lua.CallbackMsg. We map fields
// 1:1; events the Lua runtime does not currently surface (e.g. "overflow")
// are still delivered so user scripts can observe them via on_event.
func (s *Server) forwardLua(p *pane.Pane, rt *lua.Runtime, sub *pane.Sub, done <-chan struct{}) {
	for {
		if sub.Dead.Load() {
			return
		}
		select {
		case <-done:
			return
		case ev, ok := <-sub.Out:
			if !ok || ev == nil {
				return
			}
			rt.Dispatch(&lua.CallbackMsg{
				Kind: ev.Kind,
				Pane: ev.Pane,
				Data: append([]byte(nil), ev.Data...),
				Cols: ev.Cols,
				Rows: ev.Rows,
				Sig:  ev.Sig,
				Code: ev.Code,
			})
			if ev.Kind == "exit" {
				return
			}
		}
	}
}

// onPaneRegistered is called from Server.registerPane to subscribe any
// already-registered runtimes to the new pane. Safe to call when no
// runtimes are registered (no-op fast path).
func (s *Server) onPaneRegistered(p *pane.Pane) {
	s.luaB.mu.Lock()
	n := len(s.luaB.runtimes)
	s.luaB.mu.Unlock()
	if n == 0 {
		return
	}
	for i := 0; i < n; i++ {
		s.subscribeLua(p, i)
	}
}

// onPaneUnregistered is called from Server.unregisterPane to stop every
// forwarder for that pane across all runtimes. Idempotent.
func (s *Server) onPaneUnregistered(id uint64) {
	s.luaB.mu.Lock()
	perPane, ok := s.luaB.subs[id]
	if ok {
		delete(s.luaB.subs, id)
	}
	s.luaB.mu.Unlock()
	if !ok {
		return
	}
	for _, done := range perPane {
		close(done)
	}
}
