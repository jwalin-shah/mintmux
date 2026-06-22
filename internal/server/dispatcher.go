package server

import (
	"errors"
	"fmt"
	"os"
	"strings"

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
		if err := validateSessionName(name); err != nil {
			c.ack(cmd, proto.ResultEINVAL)
			return
		}
		if _, exists := s.sessionByName(name); exists {
			c.ack(cmd, proto.ResultEACCES)
			return
		}
		sess := &Session{
			ID:   s.nextSession.Add(1),
			Name: name,
		}
		shellCmd := cmd.Cmd
		if shellCmd == "" {
			shellCmd = defaultShell()
		}
		p, err := pane.Spawn(pane.Config{
			ID:       s.nextPane.Add(1),
			Session:  name,
			Command:  shellCmd,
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
		s.registerSession(sess)
		c.ack(cmd, proto.ResultOK)

	case "kill_session":
		sess, ok := s.sessionByName(cmd.Session)
		if !ok {
			c.ack(cmd, proto.ResultENOENT)
			return
		}
		// Snapshot panes, stop forwarders and unregister synchronously so the
		// session disappears immediately. Close the panes in a background
		// goroutine: p.Close() may block up to 5s waiting for SIGTERM → SIGKILL
		// escalation, and holding the dispatch loop that long is unacceptable.
		sess.mu.RLock()
		var toClose []*pane.Pane
		for _, w := range sess.Windows {
			toClose = append(toClose, w.Panes...)
		}
		sess.mu.RUnlock()
		for _, p := range toClose {
			s.stopForwardersForPane(p.ID)
			s.unregisterPane(p.ID)
		}
		s.unregisterSession(sess.Name)
		c.ack(cmd, proto.ResultOK)
		go func() {
			for _, p := range toClose {
				p.Close()
			}
		}()

	case "attach":
		// attach subscribes the client to every pane in the session. We do
		// the bookkeeping synchronously so the ctrl_ack is meaningful (the
		// client knows the subscriptions are wired before it starts reading
		// events). c.ack goes through c.outBuf which is drained by the
		// writeLoop, so the dispatcher is never blocked by a slow reader.
		//
		// After the ctrl_ack we send a meta event with pane ids so that
		// mm-attach can discover which panes to subscribe to without a
		// separate list_panes round-trip.
		sess, ok := s.sessionByName(cmd.Session)
		if !ok {
			c.ack(cmd, proto.ResultENOENT)
			return
		}
		sess.mu.RLock()
		var targets []*pane.Pane
		var panesMeta []map[string]any
		for _, w := range sess.Windows {
			for _, p := range w.Panes {
				targets = append(targets, p)
				panesMeta = append(panesMeta, map[string]any{
					"id":     p.ID,
					"window": w.ID,
				})
			}
		}
		sess.mu.RUnlock()
		for _, p := range targets {
			c.subscribePane(p)
		}
		c.ack(cmd, proto.ResultOK)
		c.sendEvent(&proto.Event{
			V:    1,
			Kind: "meta",
			Meta: map[string]any{
				"session": sess.Name,
				"panes":   panesMeta,
			},
		})

	case "subscribe":
		p, ok := s.paneByID(cmd.Pane)
		if !ok {
			c.ack(cmd, proto.ResultENOENT)
			return
		}
		c.subscribePane(p)
		c.ack(cmd, proto.ResultOK)

	case "unsubscribe":
		// pane=0 means "unsubscribe from all subscribed panes" (global detach).
		if cmd.Pane == 0 {
			c.unsubscribeAll()
		} else {
			c.unsubscribePane(cmd.Pane)
		}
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

	case "capture_pane":
		p, ok := s.paneByID(cmd.Pane)
		if !ok {
			c.ack(cmd, proto.ResultENOENT)
			return
		}
		data := p.ScrollbackBytes()
		if cmd.Bytes > 0 && uint64(len(data)) > cmd.Bytes {
			data = data[len(data)-int(cmd.Bytes):]
		}
		c.sendEvent(&proto.Event{
			V:    1,
			Kind: "capture",
			Pane: cmd.Pane,
			Data: data,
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

// validateSessionName rejects names that would corrupt JSONL logs or are
// impractically long. Returns a non-nil error on rejection.
func validateSessionName(name string) error {
	const maxLen = 256
	if len(name) > maxLen {
		return fmt.Errorf("session name too long (%d > %d)", len(name), maxLen)
	}
	if strings.ContainsAny(name, "\x00\n\r") {
		return fmt.Errorf("session name contains illegal character")
	}
	return nil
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
