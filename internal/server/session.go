package server

import (
	"sync"

	"mintmux/internal/pane"
)

// Session is a named bag of windows. mu protects Windows and the panes
// inside each window. The Session pointer itself is added/removed from
// Server.Sessions under Server.mu.
type Session struct {
	ID      uint64
	Name    string
	Windows []*Window
	mu      sync.RWMutex
}

// Window is a set of panes with a focused index. Panes is owned by the
// parent Session; mutation goes through Session.mu.
type Window struct {
	ID      uint64
	Panes   []*pane.Pane
	focused int
}

// addWindow appends a window. Caller does not need to hold any lock.
func (sess *Session) addWindow(w *Window) {
	sess.mu.Lock()
	sess.Windows = append(sess.Windows, w)
	sess.mu.Unlock()
}

// addPane appends a pane to the given window. Caller does not need to
// hold any lock; the window pointer must still be valid (i.e., not yet
// removed from sess.Windows).
func (sess *Session) addPane(w *Window, p *pane.Pane) {
	sess.mu.Lock()
	w.Panes = append(w.Panes, p)
	sess.mu.Unlock()
}

// removePaneAt removes the pane at index idx from window w. The caller
// must verify idx is still valid (the slice may have changed).
func (sess *Session) removePaneAt(w *Window, idx int) bool {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if idx < 0 || idx >= len(w.Panes) {
		return false
	}
	// swap-with-last for O(1) removal
	last := len(w.Panes) - 1
	w.Panes[idx] = w.Panes[last]
	w.Panes[last] = nil
	w.Panes = w.Panes[:last]
	return true
}

// replacePaneAt replaces the pane at index idx in window w with newPane.
// Used by auto-restart to swap in a respawned pane without changing the
// window layout.
func (sess *Session) replacePaneAt(w *Window, idx int, newPane *pane.Pane) bool {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if idx < 0 || idx >= len(w.Panes) {
		return false
	}
	w.Panes[idx] = newPane
	return true
}

// eachPane calls fn for every (pane, windowID) in the session, holding
// sess.mu.RLock for the duration.
func (sess *Session) eachPane(fn func(*pane.Pane, uint64)) {
	sess.mu.RLock()
	defer sess.mu.RUnlock()
	for _, w := range sess.Windows {
		for _, p := range w.Panes {
			fn(p, w.ID)
		}
	}
}

// Panes returns a flat list of every pane in the session. Holds
// sess.mu.RLock during collection.
func (sess *Session) Panes() []*pane.Pane {
	sess.mu.RLock()
	defer sess.mu.RUnlock()
	var out []*pane.Pane
	for _, w := range sess.Windows {
		out = append(out, w.Panes...)
	}
	return out
}
