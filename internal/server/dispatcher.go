package server

import (
	"errors"
	"fmt"
	"strings"

	"mintmux/internal/pane"
	"mintmux/internal/proto"
)

// dispatch handles a single command. Each case replies with a ctrl_ack
// (via c.ack) using the proto.Result* constants.
func dispatch(c *Client, cmd *proto.Cmd) {
	s := c.server
	switch cmd.Kind {
	case "hello":
		c.ack(cmd, proto.ResultOK)

	case "new_session":
		sess, ok, errStr := s.allocSession(cmd.Session)
		if !ok {
			c.ack(cmd, errStr)
			return
		}
		cols, rows := cmd.Cols, cmd.Rows
		if cols == 0 {
			cols = 80
		}
		if rows == 0 {
			rows = 24
		}
		p, err := pane.Spawn(pane.Config{
			ID:       s.nextPane.Add(1),
			Session:  sess.Name,
			Command:  cmd.Cmd,
			Dir:      cmd.Dir,
			Env:      cmd.Env,
			Cols:     cols,
			Rows:     rows,
			Restart:  cmd.Restart,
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
		c.ackPane(cmd, p.ID, sess.Name)

	case "kill_session":
		sess, ok := s.sessionByName(cmd.Session)
		if !ok {
			c.ack(cmd, proto.ResultENOENT)
			return
		}
		toClose := sess.Panes()
		for _, p := range toClose {
			// MarkExplicitKill prevents respawn for Restart panes
			// during explicit session kill.
			p.MarkExplicitKill()
			s.stopForwardersForPane(p.ID)
			s.unregisterPane(p.ID)
		}
		s.unregisterSession(sess.Name)
		// Do not acknowledge until every pane has completed its bounded
		// SIGTERM/SIGKILL close path. Bridge treats this acknowledgement as
		// the cleanup boundary and must not record success while a worker
		// descendant is still running.
		for _, p := range toClose {
			p.Close()
		}
		c.ack(cmd, proto.ResultOK)

	case "attach":
		sess, ok := s.sessionByName(cmd.Session)
		if !ok {
			c.ack(cmd, proto.ResultENOENT)
			return
		}
		var targets []*pane.Pane
		var panesMeta []map[string]any
		sess.eachPane(func(p *pane.Pane, wid uint64) {
			targets = append(targets, p)
			panesMeta = append(panesMeta, map[string]any{
				"id":     p.ID,
				"window": wid,
			})
		})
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
			if errors.Is(err, pane.ErrPaneNotFound) {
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
			if errors.Is(err, pane.ErrPaneNotFound) {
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
			if errors.Is(err, pane.ErrPaneNotFound) {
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
		cols, rows := cmd.Cols, cmd.Rows
		if cols == 0 {
			cols = 80
		}
		if rows == 0 {
			rows = 24
		}
		p, err := pane.Spawn(pane.Config{
			ID:       s.nextPane.Add(1),
			Session:  sess.Name,
			Command:  cmd.Cmd,
			Dir:      cmd.Dir,
			Env:      cmd.Env,
			Cols:     cols,
			Rows:     rows,
			Restart:  cmd.Restart,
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
		c.ackPane(cmd, p.ID, sess.Name)

	case "split_pane":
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
		cols, rows := cmd.Cols, cmd.Rows
		if cols == 0 {
			cols = 80
		}
		if rows == 0 {
			rows = 24
		}
		p, err := pane.Spawn(pane.Config{
			ID:       s.nextPane.Add(1),
			Session:  sess.Name,
			Command:  "", // pane.Spawn defaults to SHELL
			Cols:     cols,
			Rows:     rows,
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
		// MarkExplicitKill prevents handlePaneExit from auto-restarting
		// a Restart pane that was explicitly killed. Must be called
		// before Close() so the reader goroutine sees it.
		p.MarkExplicitKill()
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
		var panesMeta []map[string]any
		sess.eachPane(func(p *pane.Pane, wid uint64) {
			panesMeta = append(panesMeta, map[string]any{
				"id":     p.ID,
				"window": wid,
			})
		})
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
		c.ack(cmd, proto.ResultEINVAL)
	}
}

// validateSessionName rejects names that would corrupt JSONL logs or are
// impractically long.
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

// findWindowContainingPane locates the window that owns paneID.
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
