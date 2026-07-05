// Package proto defines the wire protocol between mintmux clients and the
// mintmux server.
//
// Wire format v1: UTF-8 JSONL, one frame per line, '\n'-terminated.
// No embedded raw newlines in string fields (encode as \n).
// Every envelope carries {"v":1,...} so future versions can negotiate.
//
// EVENT kinds: out, exit, overflow, resize, signal, send_ack, ctrl_ack, meta, ping, pong, fatal, capture.
// CMD  kinds: hello, new_session, kill_session, attach, subscribe, unsubscribe, send,
//
//	resize, signal, new_window, split_pane, kill_pane, list_panes, ping, capture_pane.
package proto

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Version is the wire-protocol version this package implements.
const Version = 1

// DefaultSock returns the default Unix socket path shared by the mintmux
// server and all clients. Uses ~/.cache/mintmux/mintmux-<uid>.sock -- a
// user-owned directory that macOS /tmp periodic cleanup will not touch.
// TMPDIR is intentionally ignored: on macOS it is a per-boot random temp
// dir, which breaks reconnects after restart. Override via the -sock flag.
// All binaries must agree on this path.
func DefaultSock() string {
	home, err := os.UserHomeDir()
	if err != nil {
		// Extremely unlikely; fall back to /tmp so we don't panic.
		return fmt.Sprintf("/tmp/mintmux-%d.sock", os.Getuid())
	}
	dir := filepath.Join(home, ".cache", "mintmux")
	_ = os.MkdirAll(dir, 0700)
	return filepath.Join(dir, fmt.Sprintf("mintmux-%d.sock", os.Getuid()))
}

// Envelope is the outer wrapper. Every frame on the wire is one of these.
// Discriminate via Kind. The wrapper is for FUTURE format negotiation
// (e.g. nested envelopes in v2); v1 directly uses Event/Cmd. No Payload
// field — kept implicit by Kind dispatch.
type Envelope struct {
	V    int    `json:"v"`
	Kind string `json:"kind"`
	ID   uint64 `json:"id,omitempty"`
}

// Event is the server-to-client frame. Tagged-union via Kind.
type Event struct {
	V       int    `json:"v"`
	Kind    string `json:"kind"` // out|exit|overflow|resize|signal|send_ack|ctrl_ack|meta|ping|pong|fatal
	ID      uint64 `json:"id,omitempty"`
	Pane    uint64 `json:"pane,omitempty"`
	Session string `json:"session,omitempty"`
	Client  uint64 `json:"client,omitempty"`
	Seq     uint64 `json:"seq,omitempty"`
	Data    []byte `json:"data,omitempty"`    // raw PTY bytes for kind=out
	Cols    uint16 `json:"cols,omitempty"`    // resize
	Rows    uint16 `json:"rows,omitempty"`    // resize
	Sig     int    `json:"sig,omitempty"`     // signal
	Code    int    `json:"code,omitempty"`    // exit
	Dropped uint64 `json:"dropped,omitempty"` // overflow
	Result  string `json:"result,omitempty"`  // ctrl_ack (OK|EBUSY|ENOENT|...)
	Meta    any    `json:"meta,omitempty"`    // meta: opaque extension
	Fatal   string `json:"fatal,omitempty"`   // fatal: human-readable reason
}

// Cmd is the client-to-server frame. Tagged-union via Kind.
type Cmd struct {
	V            int      `json:"v"`
	Kind         string   `json:"kind"`
	ID           uint64   `json:"id,omitempty"`
	Session      string   `json:"session,omitempty"`
	Window       uint64   `json:"window,omitempty"`
	Pane         uint64   `json:"pane,omitempty"`
	Data         []byte   `json:"data,omitempty"`       // raw PTY bytes for kind=send
	Cols         uint16   `json:"cols,omitempty"`       // resize
	Rows         uint16   `json:"rows,omitempty"`       // resize
	Sig          int      `json:"sig,omitempty"`        // signal
	Cmd          string   `json:"cmd,omitempty"`        // new_session: shell command
	Dir          string   `json:"dir,omitempty"`        // new_session: working dir
	Env          []string `json:"env,omitempty"`        // new_session: extra env
	Horizontal   bool     `json:"horizontal,omitempty"` // split_pane
	SplitPercent int      `json:"pct,omitempty"`        // split_pane
	Bytes        uint64   `json:"bytes,omitempty"`      // capture_pane: max bytes hint (0 = all)
	Restart      bool     `json:"restart,omitempty"`    // new_session: auto-restart pane on exit
}

// ResultCode is the structured error code returned on ctrl_ack and meta errors.
const (
	ResultOK         = "OK"
	ResultEBUSY      = "EBUSY"
	ResultENOENT     = "ENOENT"
	ResultEACCES     = "EACCES"
	ResultEINVAL     = "EINVAL"
	ResultEPROTO     = "EPROTO"
	ResultEBACKPRESS = "EBACKPRESS"
	ResultEAGAIN     = "EAGAIN"
	ResultENODEV     = "ENODEV"
	ResultETIMEDOUT  = "ETIMEDOUT"
)

// ValidateEvent returns nil iff ev is a well-formed v1 event.
func ValidateEvent(ev *Event) error {
	if ev.V != Version {
		return fmt.Errorf("event version %d != %d", ev.V, Version)
	}
	switch ev.Kind {
	case "out":
		// Requires Pane (which PTY); Data is optional (zero-length events
		// can occur on EOF), Seq is server-assigned.
		if ev.Pane == 0 {
			return fmt.Errorf("event out: pane is required")
		}
		return nil
	case "exit":
		if ev.Pane == 0 {
			return fmt.Errorf("event exit: pane is required")
		}
		return nil
	case "overflow":
		if ev.Pane == 0 {
			return fmt.Errorf("event overflow: pane is required")
		}
		return nil
	case "resize":
		if ev.Pane == 0 {
			return fmt.Errorf("event resize: pane is required")
		}
		return nil
	case "signal":
		if ev.Pane == 0 {
			return fmt.Errorf("event signal: pane is required")
		}
		return nil
	case "send_ack":
		if ev.Pane == 0 {
			return fmt.Errorf("event send_ack: pane is required")
		}
		return nil
	case "ctrl_ack":
		if ev.Result == "" {
			return fmt.Errorf("event ctrl_ack: result is required")
		}
		return nil
	case "meta":
		// Meta is opaque; presence of Meta any is sufficient.
		return nil
	case "capture":
		// capture carries the pane's recent scrollback in Event.Data; Pane
		// is required so the client knows which pane this belongs to.
		if ev.Pane == 0 {
			return fmt.Errorf("event capture: pane is required")
		}
		return nil
	case "ping", "pong":
		return nil
	case "fatal":
		if ev.Fatal == "" {
			return fmt.Errorf("event fatal: reason is required")
		}
		return nil
	}
	return fmt.Errorf("unknown event kind %q", ev.Kind)
}

// ValidateCmd returns nil iff c is a well-formed v1 cmd.
func ValidateCmd(c *Cmd) error {
	if c.V != Version {
		return fmt.Errorf("cmd version %d != %d", c.V, Version)
	}
	if len(c.Session) > 256 {
		return fmt.Errorf("cmd session name too long")
	}
	if strings.ContainsAny(c.Session, "\x00\n\r") {
		return fmt.Errorf("cmd session name contains illegal character")
	}
	if len(c.Cmd) > 4096 {
		return fmt.Errorf("cmd too long")
	}
	if len(c.Dir) > 4096 {
		return fmt.Errorf("cmd dir too long")
	}
	for _, env := range c.Env {
		if len(env) > 4096 {
			return fmt.Errorf("cmd env too long")
		}
	}
	switch c.Kind {
	case "hello":
		return nil
	case "new_session":
		// Cmd is optional (interactive shell spawn); Session optional too.
		return nil
	case "kill_session", "attach", "list_panes":
		if c.Session == "" {
			return fmt.Errorf("cmd %s: session is required", c.Kind)
		}
		return nil
	case "subscribe", "kill_pane":
		if c.Pane == 0 {
			return fmt.Errorf("cmd %s: pane is required", c.Kind)
		}
		return nil
	case "unsubscribe":
		// pane=0 is valid and means "unsubscribe from all subscribed panes".
		return nil
	case "send":
		if c.Pane == 0 {
			return fmt.Errorf("cmd send: pane is required")
		}
		return nil
	case "resize":
		if c.Pane == 0 {
			return fmt.Errorf("cmd resize: pane is required")
		}
		if c.Cols < 2 || c.Rows < 2 {
			return fmt.Errorf("cmd resize: cols/rows must be at least 2")
		}
		return nil
	case "signal":
		if c.Pane == 0 {
			return fmt.Errorf("cmd signal: pane is required")
		}
		if c.Sig == 0 {
			return fmt.Errorf("cmd signal: sig is required")
		}
		return nil
	case "new_window":
		if c.Cmd == "" {
			return fmt.Errorf("cmd new_window: cmd is required")
		}
		return nil
	case "split_pane":
		if c.Pane == 0 {
			return fmt.Errorf("cmd split_pane: pane is required")
		}
		return nil
	case "capture_pane":
		if c.Pane == 0 {
			return fmt.Errorf("cmd capture_pane: pane is required")
		}
		// Bytes is optional; 0 means "return all bytes".
		return nil
	case "ping":
		return nil
	}
	return fmt.Errorf("unknown cmd kind %q", c.Kind)
}
