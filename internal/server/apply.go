// apply.go centralizes pane mutation for the server. The wire dispatcher
// (dispatcher.go) and the Lua scripting surface (internal/lua/server_iface.go)
// both call applyPane so there is exactly one place that turns a "send",
// "resize", or "signal" into a *pane.Send call — preventing drift between
// the two ingress paths.
package server

import (
	"errors"

	"mintmux/internal/errs"
	"mintmux/internal/lua"
	"mintmux/internal/pane"
)

// applyPane looks up paneID and enqueues msg on its in_chan. Returns
// (true, nil) on enqueue; (false, err) otherwise. err is one of:
//
//	errs.ErrPaneNotFound  — unknown pane id
//	"errors.New(...EBUSY: pane in_chan full)" — backpressure
//	"errors.New(\"pane closed\")" — pane already torn down
func (s *Server) applyPane(paneID uint64, msg pane.Send) (bool, error) {
	p, ok := s.paneByID(paneID)
	if !ok {
		return false, errs.ErrPaneNotFound
	}
	if err := p.Send(msg); err != nil {
		return false, err
	}
	return true, nil
}

// SendPane is the Lua-bound entry for mm.send / mm.send_blocking. The Lua
// origin (from == 0) is recorded on the pane.Send so observers see From=0
// in the resulting send_ack event.
func (s *Server) SendPane(paneID, from uint64, data []byte) error {
	ok, err := s.applyPane(paneID, pane.Send{
		Kind: "send",
		From: from,
		Data: data,
	})
	if !ok {
		return err
	}
	return nil
}

// ResizePane is the Lua-bound entry for mm.resize.
func (s *Server) ResizePane(paneID uint64, cols, rows uint16) error {
	ok, err := s.applyPane(paneID, pane.Send{
		Kind: "resize",
		Cols: cols,
		Rows: rows,
	})
	if !ok {
		return err
	}
	return nil
}

// SignalPane is the Lua-bound entry for mm.signal. The actual signal
// dispatch is in pane.writer; here we just enqueue the request.
func (s *Server) SignalPane(paneID uint64, sig int) error {
	ok, err := s.applyPane(paneID, pane.Send{
		Kind: "signal",
		Sig:  sig,
	})
	if !ok {
		return err
	}
	return nil
}

// ListPanes returns a snapshot of every live pane in every session. The
// snapshot is read under Server.mu + per-session mu in stable order; the
// returned slice is safe to retain but the underlying *pane.Pane is live.
func (s *Server) ListPanes() []lua.PaneInfo {
	s.mu.RLock()
	sessions := make([]*Session, 0, len(s.Sessions))
	for _, sess := range s.Sessions {
		sessions = append(sessions, sess)
	}
	s.mu.RUnlock()

	var out []lua.PaneInfo
	for _, sess := range sessions {
		sess.mu.RLock()
		for _, w := range sess.Windows {
			for _, p := range w.Panes {
				out = append(out, lua.PaneInfo{
					ID:      p.ID,
					Session: sess.Name,
					Command: p.Command,
				})
			}
		}
		sess.mu.RUnlock()
	}
	return out
}

// NewSession is the Lua-bound entry for mm.new_session. It mirrors
// dispatcher.go's "new_session" case but does NOT send a ctrl_ack — the
// Lua caller awaits the result directly from the returned (name, error).
//
// Counter wiring (AX-009/AX-010): every successful Spawn increments
// PanesCreated inside pane.Spawn; failed Spawn increments PaneSpawnFailures.
// The duplicate-name check uses sessionByName which is the same source of
// truth the wire path uses, so wire and Lua paths cannot disagree.
func (s *Server) NewSession(name, cmd string) (string, error) {
	if name == "" {
		name = "anon"
		for i := uint64(1); ; i++ {
			candidate := "anon"
			// first collision: "anon"; subsequent: "anon-2", "anon-3", ...
			if i == 1 {
				candidate = "anon"
			} else {
				// build manually; fmt.Sprintf allocates per call which is
				// fine — these are rare.
				candidate = anonName(i)
			}
			if _, exists := s.sessionByName(candidate); !exists {
				name = candidate
				break
			}
		}
	}
	if _, exists := s.sessionByName(name); exists {
		return "", errors.New("EACCES: session already exists")
	}
	sess := &Session{
		ID:   s.nextSession.Add(1),
		Name: name,
	}
	if cmd != "" {
		p, err := pane.Spawn(pane.Config{
			ID:       s.nextPane.Add(1),
			Session:  name,
			Command:  cmd,
			Cols:     80,
			Rows:     24,
			Counters: s.Counters,
		})
		if err != nil {
			return "", errors.New("EACCES: pane spawn failed")
		}
		w := &Window{ID: 1, Panes: []*pane.Pane{p}}
		sess.addWindow(w)
		s.registerPane(p)
	}
	s.registerSession(sess)
	return name, nil
}

// anonName produces "anon-N" for N >= 2, "anon" for N == 1.
func anonName(n uint64) string {
	if n == 1 {
		return "anon"
	}
	// decimal representation without fmt to keep this tiny
	const digits = "0123456789"
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = digits[n%10]
		n /= 10
	}
	return "anon-" + string(buf[i:])
}

// CapturePane is the Lua-bound entry for mm.capture_pane. Returns the pane's
// recent scrollback bytes; maxBytes <= 0 returns the full ring, otherwise
// the last maxBytes bytes (matching tmux's capture-pane -E semantics).
//
// The wire path (dispatcher.go "capture_pane") uses p.ScrollbackBytes
// directly without going through this method, but they share the same
// underlying buffer so the two ingress paths cannot disagree.
func (s *Server) CapturePane(paneID uint64, maxBytes int) ([]byte, error) {
	p, ok := s.paneByID(paneID)
	if !ok {
		return nil, errs.ErrPaneNotFound
	}
	data := p.ScrollbackBytes()
	if maxBytes > 0 && len(data) > maxBytes {
		data = data[len(data)-maxBytes:]
	}
	return data, nil
}

// KillSession is the Lua-bound entry for mm.kill_session. Mirrors
// dispatcher.go's "kill_session" case without ctrl_ack.
func (s *Server) KillSession(name string) error {
	sess, ok := s.sessionByName(name)
	if !ok {
		return errs.ErrPaneNotFound
	}
	sess.mu.RLock()
	var toClose []*pane.Pane
	for _, w := range sess.Windows {
		toClose = append(toClose, w.Panes...)
	}
	sess.mu.RUnlock()
	for _, p := range toClose {
		s.stopForwardersForPane(p.ID)
		p.Close()
		s.unregisterPane(p.ID)
	}
	s.unregisterSession(sess.Name)
	return nil
}

// Compile-time guard: *Server must satisfy lua.LuaServer. If a method is
// removed or its signature changes, this line fails to compile.
var _ lua.LuaServer = (*Server)(nil)
