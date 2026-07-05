// apply.go centralizes pane mutation for the server. The wire dispatcher
// (dispatcher.go) and the Lua scripting surface (internal/lua/server_iface.go)
// both call applyPane so there is exactly one place that turns a "send",
// "resize", or "signal" into a *pane.Send call — preventing drift between
// the two ingress paths.
package server

import (
	"errors"
	"fmt"

	"mintmux/internal/lua"
	"mintmux/internal/pane"
	"mintmux/internal/proto"
	"mintmux/internal/screen"
)

// applyPane looks up paneID and enqueues msg on its in_chan. Returns
// (true, nil) on enqueue; (false, err) otherwise.
func (s *Server) applyPane(paneID uint64, msg pane.Send) (bool, error) {
	p, ok := s.paneByID(paneID)
	if !ok {
		return false, pane.ErrPaneNotFound
	}
	if err := p.Send(msg); err != nil {
		return false, err
	}
	return true, nil
}

// SendPane is the Lua-bound entry for mm.send / mm.send_blocking.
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

// SignalPane is the Lua-bound entry for mm.signal.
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

// ListPanes returns a snapshot of every live pane in every session.
func (s *Server) ListPanes() []lua.PaneInfo {
	s.mu.RLock()
	sessions := make([]*Session, 0, len(s.Sessions))
	for _, sess := range s.Sessions {
		sessions = append(sessions, sess)
	}
	s.mu.RUnlock()

	var out []lua.PaneInfo
	for _, sess := range sessions {
		sess.eachPane(func(p *pane.Pane, _ uint64) {
			out = append(out, lua.PaneInfo{
				ID:      p.ID,
				Session: sess.Name,
				Command: p.Command,
			})
		})
	}
	return out
}

// allocSession reserves a session, generating an anon name if name is empty.
// Returns (session, ok, errorReason). Caller must registerSession and add panes.
//
// Note: the wire path (dispatcher.go new_session) always spawns a pane even
// when cmd is empty (pane.Spawn defaults to SHELL). The Lua path (NewSession)
// skips spawning when cmd is "" — the session exists with zero panes so scripts
// can add panes lazily. Both paths call allocSession and differ only in the
// spawn decision.
func (s *Server) allocSession(name string) (*Session, bool, string) {
	if name == "" {
		name = "anon"
		for i := uint64(1); ; i++ {
			if i > 1 {
				name = fmt.Sprintf("anon-%d", i)
			}
			if _, exists := s.sessionByName(name); !exists {
				break
			}
		}
	}
	if err := validateSessionName(name); err != nil {
		return nil, false, proto.ResultEINVAL
	}
	if _, exists := s.sessionByName(name); exists {
		return nil, false, proto.ResultEACCES
	}
	return &Session{ID: s.nextSession.Add(1), Name: name}, true, ""
}

// NewSession is the Lua-bound entry for mm.new_session. It mirrors
// dispatcher.go's "new_session" case but does NOT send a ctrl_ack — the
// Lua caller awaits the result directly.
//
// When cmd is "" the session is created with no panes (unlike the wire path
// which always spawns a shell). This lets Lua scripts build sessions lazily.
func (s *Server) NewSession(name, cmd string) (string, error) {
	sess, ok, errStr := s.allocSession(name)
	if !ok {
		return "", errors.New("EACCES: " + errStr)
	}
	if cmd != "" {
		p, err := pane.Spawn(pane.Config{
			ID:       s.nextPane.Add(1),
			Session:  sess.Name,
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
	return sess.Name, nil
}

// CapturePane is the Lua-bound entry for mm.capture_pane.
func (s *Server) CapturePane(paneID uint64, maxBytes int) ([]byte, error) {
	p, ok := s.paneByID(paneID)
	if !ok {
		return nil, pane.ErrPaneNotFound
	}
	data := p.ScrollbackBytes()
	if maxBytes > 0 && len(data) > maxBytes {
		data = data[len(data)-maxBytes:]
	}
	return data, nil
}

// CaptureScreen is the Lua-bound entry for mm.capture_screen.
func (s *Server) CaptureScreen(paneID uint64, cols, rows int) (string, error) {
	p, ok := s.paneByID(paneID)
	if !ok {
		return "", pane.ErrPaneNotFound
	}
	data := p.ScrollbackBytes()
	return screen.Render(data, cols, rows), nil
}

// KillSession is the Lua-bound entry for mm.kill_session.
func (s *Server) KillSession(name string) error {
	sess, ok := s.sessionByName(name)
	if !ok {
		return pane.ErrPaneNotFound
	}
	toClose := sess.Panes()
	// MarkExplicitKill prevents handlePaneExit from auto-restarting
	// Restart panes that were explicitly killed via Lua. Must be called
	// before Close() so the reader goroutine sees it. Mirrors the wire
	// dispatcher's kill_session handler.
	for _, p := range toClose {
		p.MarkExplicitKill()
	}
	for _, p := range toClose {
		s.stopForwardersForPane(p.ID)
		p.Close()
		s.unregisterPane(p.ID)
	}
	s.unregisterSession(sess.Name)
	return nil
}

// Compile-time guard: *Server must satisfy lua.LuaServer.
var _ lua.LuaServer = (*Server)(nil)
