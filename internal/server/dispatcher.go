package server

import (
	"errors"
	"fmt"
	"os"

	"mintmux/internal/errs"
	"mintmux/internal/pane"
	"mintmux/internal/proto"
)

// dispatch handles a single command. Each case replies with a ctrl_ack
// (via c.ack) using the proto.Result* constants. Underlying pane errors
// (e.g. EBUSY from a full in_chan) surface as ResultEBUSY.
//
// Wire errors do NOT terminate the client (handled in readLoop before
// reaching here). Protocol violations DO terminate (also handled in
// readLoop before reaching here). Anything reaching dispatch is a
// well-formed, validated command.
func dispatch(c *Client, cmd *proto.Cmd) {
	s := c.server
	switch cmd.Kind {
	case "hello":
		// hello carries no server state change; reply OK with client id.
		c.ack(cmd, proto.ResultOK)

	case "new_session":
		name := cmd.Session
		if name == "" {
			name = fmt.Sprintf("anon-%d", s.nextSession.Add(1))
		}
		if _, exists := s.sessionByName(name); exists {
			c.ack(cmd, proto.ResultEACCES)
			return
		}
		sess := &Session{
			ID:   s.nextSession.Add(1),
			Name: name,
		}
		if cmd.Cmd != "" {
			p, err := pane.Spawn(pane.Config{
				ID:       s.nextPane.Add(1),
				Session:  name,
				Command:  cmd.Cmd,
				Dir:      cmd.Dir,
				Env:      cmd.Env,
				Cols:     80,
				Rows:     24,
				Counters: s.Counters,
			})
			if err != nil {
				c.ack(cmd, proto.ResultEACCES)
				return
			}
			w := &Window{ID: 1, Panes: []*pane.Pane{p}}
			sess.addWindow(w)
			s.registerPane(p)
		}
		s.registerSession(sess)
		c.ack(cmd, proto.ResultOK)

	case "kill_session":
		sess, ok := s.sessionByName(cmd.Session)
		if !ok {
			c.ack(cmd, proto.ResultENOENT)
			return
		}
		// Detach every client from every pane in the session, then close
		// the panes, then drop the session from the map.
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
		c.ack(cmd, proto.ResultOK)

	case "attach":
		// attach subscribes the client to every pane in the session. We do
		// the bookkeeping synchronously so the ctrl_ack is meaningful (the
		// client knows the subscriptions are wired before it starts reading
		// events). c.ack goes through c.outBuf which is drained by the
		// writeLoop, so the dispatcher is never blocked by a slow reader.
		sess, ok := s.sessionByName(cmd.Session)
		if !ok {
			c.ack(cmd, proto.ResultENOENT)
			return
		}
		sess.mu.RLock()
		var targets []*pane.Pane
		for _, w := range sess.Windows {
			targets = append(targets, w.Panes...)
		}
		sess.mu.RUnlock()
		for _, p := range targets {
			c.subscribePane(p)
		}
		c.ack(cmd, proto.ResultOK)

	case "subscribe":
		p, ok := s.paneByID(cmd.Pane)
		if !ok {
			c.ack(cmd, proto.ResultENOENT)
			return
		}
		c.subscribePane(p)
		c.ack(cmd, proto.ResultOK)

	case "unsubscribe":
		c.unsubscribePane(cmd.Pane)
		c.ack(cmd, proto.ResultOK)

	case "send":
		seq := c.nextSeq.Add(1)
		ok, err := s.applyPane(cmd.Pane, pane.Send{
			Kind: "send",
			From: c.ID,
			Seq:  seq,
			Data: cmd.Data,
		})
		if !ok {
			if errors.Is(err, errs.ErrPaneNotFound) {
				c.ack(cmd, proto.ResultENOENT)
				return
			}
			c.ack(cmd, proto.ResultEBUSY)
			return
		}
		c.ack(cmd, proto.ResultOK)

	case "resize":
		ok, err := s.applyPane(cmd.Pane, pane.Send{
			Kind: "resize",
			Cols: cmd.Cols,
			Rows: cmd.Rows,
		})
		if !ok {
			if errors.Is(err, errs.ErrPaneNotFound) {
				c.ack(cmd, proto.ResultENOENT)
				return
			}
			c.ack(cmd, proto.ResultEBUSY)
			return
		}
		c.ack(cmd, proto.ResultOK)

	case "signal":
		ok, err := s.applyPane(cmd.Pane, pane.Send{
			Kind: "signal",
			Sig:  cmd.Sig,
		})
		if !ok {
			if errors.Is(err, errs.ErrPaneNotFound) {
				c.ack(cmd, proto.ResultENOENT)
				return
			}
			c.ack(cmd, proto.ResultEBUSY)
			return
		}
		c.ack(cmd, proto.ResultOK)

	case "new_window":
		sess, ok := s.sessionByName(cmd.Session)
		if !ok {
			c.ack(cmd, proto.ResultENOENT)
			return
		}
		if cmd.Cmd == "" {
			c.ack(cmd, proto.ResultEINVAL)
			return
		}
		p, err := pane.Spawn(pane.Config{
			ID:       s.nextPane.Add(1),
			Session:  sess.Name,
			Command:  cmd.Cmd,
			Dir:      cmd.Dir,
			Env:      cmd.Env,
			Cols:     80,
			Rows:     24,
			Counters: s.Counters,
		})
		if err != nil {
			c.ack(cmd, proto.ResultEACCES)
			return
		}
		sess.mu.Lock()
		wid := uint64(len(sess.Windows) + 1)
		sess.Windows = append(sess.Windows, &Window{
			ID: wid, Panes: []*pane.Pane{p},
		})
		sess.mu.Unlock()
		s.registerPane(p)
		c.ack(cmd, proto.ResultOK)

	case "split_pane":
		// Spec: "creates a sibling pane in the same window; both stay
		// alive." No command/Dir/Env is propagated from cmd — the
		// sibling starts a default shell. We intentionally keep this
		// simple per the spec.
		src, ok := s.paneByID(cmd.Pane)
		if !ok {
			c.ack(cmd, proto.ResultENOENT)
			return
		}
		sess, w, found := s.findWindowContainingPane(src.ID)
		if !found {
			c.ack(cmd, proto.ResultENOENT)
			return
		}
		p, err := pane.Spawn(pane.Config{
			ID:       s.nextPane.Add(1),
			Session:  sess.Name,
			Command:  defaultShell(),
			Cols:     80,
			Rows:     24,
			Counters: s.Counters,
		})
		if err != nil {
			c.ack(cmd, proto.ResultEACCES)
			return
		}
		sess.addPane(w, p)
		s.registerPane(p)
		c.ack(cmd, proto.ResultOK)

	case "kill_pane":
		p, ok := s.paneByID(cmd.Pane)
		if !ok {
			c.ack(cmd, proto.ResultENOENT)
			return
		}
		// Stop forwarders across all clients first so they don't try to
		// deliver more events from a pane that's about to close.
		s.stopForwardersForPane(p.ID)
		if sess, w, idx, found := s.findPaneLocation(p.ID); found {
			sess.removePaneAt(w, idx)
		}
		p.Close()
		s.unregisterPane(p.ID)
		c.ack(cmd, proto.ResultOK)

	case "list_panes":
		sess, ok := s.sessionByName(cmd.Session)
		if !ok {
			c.ack(cmd, proto.ResultENOENT)
			return
		}
		sess.mu.RLock()
		var panesMeta []map[string]any
		for _, w := range sess.Windows {
			for _, p := range w.Panes {
				panesMeta = append(panesMeta, map[string]any{
					"id":     p.ID,
					"window": w.ID,
				})
			}
		}
		sess.mu.RUnlock()
		c.sendEvent(&proto.Event{
			V:    1,
			Kind: "meta",
			Meta: map[string]any{
				"session": sess.Name,
				"panes":   panesMeta,
			},
		})
		c.ack(cmd, proto.ResultOK)

	case "ping":
		c.sendEvent(&proto.Event{V: 1, Kind: "pong", ID: cmd.ID})

	default:
		// ValidateCmd should have rejected anything not in the known set.
		// Defensive: respond EINVAL.
		c.ack(cmd, proto.ResultEINVAL)
	}
}

// defaultShell picks a shell. Mirrors pane.defaultShell without reaching
// into package internals.
func defaultShell() string {
	if sh := os.Getenv("SHELL"); sh != "" {
		return sh
	}
	return "/bin/sh"
}

// findWindowContainingPane locates the window that owns paneID. Returns
// (session, window, true) on hit. Caller must not rely on the pointers
// across other lock acquisitions.
func (s *Server) findWindowContainingPane(paneID uint64) (*Session, *Window, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, sess := range s.Sessions {
		for _, w := range sess.Windows {
			for _, p := range w.Panes {
				if p.ID == paneID {
					return sess, w, true
				}
			}
		}
	}
	return nil, nil, false
}
