// Package pane implements a single mintmux pane: a child process attached to
// a PTY, with goroutines for reading PTY output and writing client sends.
//
// Invariants (from docs/tensor-equation.md):
//
//	I2: bytes from Read are observed in order by every subscriber.
//	I3: sends are serialized FIFO across all senders; every observer sees
//	    the same send_ack ordering.
//	I4: per-subscriber ring is bounded; overflow emits overflow event.
//	I5: in_chan is closed exactly once via sync.Once (AX-005).
//	I6: data-plane dispatch never blocks on a slow subscriber; we use
//	    a buffered per-sub channel and drop on overflow.
package pane

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"github.com/creack/pty"

	"mintmux/internal/metrics"

	"mintmux/internal/proto"
)

// ErrPaneNotFound is returned when a caller references a pane id that
// the server does not currently know about. It is the canonical signal
// for "unknown pane" across the wire, Lua, and any future bridge.
var ErrPaneNotFound = errors.New("ENOENT: pane not found")

// InChanCap is the per-pane send-buffer capacity. Matches pseudocode.md.
const InChanCap = 64

// SubBufCap is the per-subscriber event-buffer capacity. Sized so a slow
// client at 32 KiB per event holds ~32 MiB blocked; server caps the total
// via MaxDispatchedBytes at the dispatcher level.
const SubBufCap = 1024

// MaxEventBytes is the hard ceiling on a single event's payload.
// Any larger PTY chunk is fragmented at this boundary.
const MaxEventBytes = 32 * 1024

// RingBytes is the per-subscriber ring buffer size (raw bytes retained).
const RingBytes = 64 * 1024

// Send is an inbound message on a pane's in_chan.
type Send struct {
	Kind string // "send" | "resize" | "signal"
	From uint64 // originating client id
	Seq  uint64 // monotonic, assigned by server
	Data []byte
	Cols uint16
	Rows uint16
	Sig  int
}

// Sub is one subscriber to a pane. Holds the subscriber id, a bounded
// event channel, and a per-sub ring of recent raw bytes (I4).
type Sub struct {
	ID   uint64
	Out  chan *proto.Event // buffered SubBufCap
	Ring Ring              // bounded ring of recent bytes
	Dead atomic.Bool       // set when dispatcher gives up on this sub
}

// Pane is a child process attached to a PTY.
type Pane struct {
	ID       uint64
	Session  string
	Command  string // original cfg.Command, retained for ListPanes / Lua introspection
	cmd      *exec.Cmd
	pty      *os.File // master fd
	inChan   chan Send
	outSeq   atomic.Uint64
	children sync.WaitGroup // reader + writer goroutines

	closed    atomic.Bool // protected by closeOnce
	closeOnce sync.Once
	closeMu   sync.Mutex // serializes Send ↔ Close TOCTOU window

	muSubs sync.RWMutex
	subs   map[uint64]*Sub

	// Scrollback is the pane-wide ring of recent PTY output, separate from
	// the per-subscriber Sub.Ring. Any caller (wire capture_pane, Lua
	// capture_pane) can read it without being subscribed from the start.
	//
	// Writer: only p.reader() (see reader comment below).
	// Reader: ScrollbackBytes() — used by the dispatcher/Lua bridge.
	// Concurrency: Ring.mu serializes Read/Write inside Ring; the writer is
	// a single goroutine so no additional pane-level lock is needed.
	Scrollback Ring

	counters *metrics.Counters

	// diagnostic — last exit status, set by reader
	exitCode atomic.Int32

	// OnExit is called once when the pane process exits naturally (EOF/EIO
	// on the PTY). It is NOT called when Close() drives the teardown. The
	// callback runs on the reader goroutine; it must not acquire pane locks.
	OnExit func(*Pane)

	// explicitKill is set by kill_pane/kill_session before Close() to
	// prevent handlePaneExit from auto-restarting a Restart pane that
	// was explicitly killed. Safe for concurrent use.
	explicitKill atomic.Bool

	// restartCfg stores the original Config for auto-restart panes.
	// Read-only after Spawn; no lock needed.
	restartCfg Config
}

// Config controls pane construction.
type Config struct {
	ID       uint64
	Session  string
	Command  string
	Dir      string
	Env      []string
	Cols     uint16
	Rows     uint16
	Restart  bool // auto-respawn when the process exits
	Counters *metrics.Counters
}

// Spawn starts a child process attached to a fresh PTY. The caller MUST
// later call (*Pane).Close to release resources.
func Spawn(cfg Config) (*Pane, error) {
	if cfg.Command == "" {
		cfg.Command = defaultShell()
	}
	if cfg.Cols == 0 {
		cfg.Cols = 80
	}
	if cfg.Rows == 0 {
		cfg.Rows = 24
	}
	if cfg.Counters == nil {
		cfg.Counters = metrics.New()
	}

	cmd := exec.Command("sh", "-c", cfg.Command)
	cmd.Dir = cfg.Dir
	if len(cfg.Env) > 0 {
		cmd.Env = append(os.Environ(), cfg.Env...)
	}

	master, err := pty.StartWithSize(cmd, &pty.Winsize{
		Rows: cfg.Rows, Cols: cfg.Cols,
	})
	if err != nil {
		cfg.Counters.PaneSpawnFailures.Add(1)
		return nil, fmt.Errorf("pty start: %w", err)
	}

	p := &Pane{
		ID:         cfg.ID,
		Session:    cfg.Session,
		Command:    cfg.Command,
		cmd:        cmd,
		pty:        master,
		inChan:     make(chan Send, InChanCap),
		subs:       map[uint64]*Sub{},
		Scrollback: NewRing(RingBytes),
		counters:   cfg.Counters,
		restartCfg: cfg,
	}
	cfg.Counters.PanesCreated.Add(1)
	p.children.Add(2)
	go p.reader()
	go p.writer()
	return p, nil
}

// defaultShell matches tmux: read $SHELL, fall back to /bin/sh.
func defaultShell() string {
	if s := os.Getenv("SHELL"); s != "" {
		return s
	}
	return "/bin/sh"
}

// Subscribe adds a client to the subscriber list. I1, I2, I4: the sub
// receives future events; older bytes are dropped (per I4 ring policy).
func (p *Pane) Subscribe(clientID uint64) *Sub {
	p.muSubs.Lock()
	defer p.muSubs.Unlock()
	if s, ok := p.subs[clientID]; ok {
		return s
	}
	s := &Sub{
		ID:   clientID,
		Out:  make(chan *proto.Event, SubBufCap),
		Ring: NewRing(RingBytes),
	}
	p.subs[clientID] = s
	return s
}

// Unsubscribe removes a client. Does not close Out — dispatcher may still
// drain pending events.
func (p *Pane) Unsubscribe(clientID uint64) {
	p.muSubs.Lock()
	defer p.muSubs.Unlock()
	delete(p.subs, clientID)
}

// Send enqueues a send/resize/signal. Returns EBUSY-style error if in_chan
// is full (backpressure surfaced to the caller, not silently dropped).
//
// TOCTOU fix vs original: the closed-check and the channel send were
// non-atomic. After Close runs, the writer closes inChan and exits; a
// racing Send would block forever on the send (closed channel sends panic
// only if the channel is fully drained). We now hold closeMu around the
// closed-check + send so Close cannot interleave between them. Races
// against Close's inChan close are serialized here.
func (p *Pane) Send(s Send) error {
	p.closeMu.Lock()
	defer p.closeMu.Unlock()
	if p.closed.Load() {
		return errors.New("pane closed")
	}
	select {
	case p.inChan <- s:
		p.counters.SendsAccepted.Add(1)
		return nil
	default:
		p.counters.SendsRejected.Add(1)
		return errors.New("EBUSY: pane in_chan full")
	}
}

// Close terminates the child, closes the master fd, and signals goroutines.
// Safe to call multiple times.
//
// closeMu serializes Send ↔ Close. Without it, a Send that already passed
// the closed.Load() check would block forever on the closed inChan.
func (p *Pane) Close() {
	p.closeOnce.Do(func() {
		p.closeMu.Lock()
		p.closed.Store(true)
		// SIGTERM the process group first; SIGKILL on reap timeout.
		if p.cmd != nil && p.cmd.Process != nil {
			pgid, err := pgidOf(p.cmd.Process.Pid)
			if err == nil {
				_ = killPg(pgid, 15)
			} else {
				_ = p.cmd.Process.Kill()
			}
		}
		if p.pty != nil {
			_ = p.pty.Close()
		}
		// Closing inChan signals writer goroutine to drain and exit.
		// Per AX-005: only one close.
		close(p.inChan)
		p.closeMu.Unlock()
		// Wait for goroutines, then reap with bounded timeout. If the
		// child ignores SIGTERM, escalate to SIGKILL.
		done := make(chan struct{})
		go func() { p.children.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			if p.cmd != nil && p.cmd.Process != nil {
				_ = p.cmd.Process.Kill()
			}
			<-done
		}
		if !exitCodeSet(p) {
			p.exitCode.Store(int32(p.reap()))
		}
		p.counters.PanesExited.Add(1)
	})
}

// ExitCode returns the last observed exit status (-1 if still running).
func (p *Pane) ExitCode() int { return int(p.exitCode.Load()) }

// RestartCfg returns a copy of the Config used to spawn this pane.
// For auto-restart panes, the caller uses this to re-spawn with the same
// parameters (but a new ID).
func (p *Pane) RestartCfg() Config { return p.restartCfg }

// MarkExplicitKill prevents auto-restart. Call this before Close() in
// kill_pane and kill_session to suppress the respawn that handlePaneExit
// would otherwise trigger for Restart panes. Safe for concurrent use.
func (p *Pane) MarkExplicitKill() { p.explicitKill.Store(true) }

// IsExplicitKill reports whether MarkExplicitKill was called before this
// pane exited. handlePaneExit uses this to skip respawn for explicitly
// killed Restart panes.
func (p *Pane) IsExplicitKill() bool { return p.explicitKill.Load() }

// exitCodeSet returns true if Close's reap fallback should run. We use the
// negative sentinel -1 == "not yet set" because exit codes are non-negative
// for actual exits and -1 is only our "still running" placeholder.
func exitCodeSet(p *Pane) bool { return p.exitCode.Load() >= 0 }

// reader copies bytes from the PTY master to all subscribers. Also reaps
// the child and emits the terminal exit event.
func (p *Pane) reader() {
	defer p.children.Done()
	buf := make([]byte, MaxEventBytes)
	for {
		n, err := p.pty.Read(buf)
		if n > 0 {
			p.counters.BytesRead.Add(uint64(n))
			// I2: single seq counter, atomic increment, monotonic per pane.
			seq := p.outSeq.Add(1)
			// MUST copy — buf is reused on next iteration.
			data := make([]byte, n)
			copy(data, buf[:n])
			ev := &proto.Event{Pane: p.ID, Kind: "out", Seq: seq, Data: data}
			p.fanout(ev)
			// Scrollback is written from the same goroutine AFTER fanout so
			// the pane-wide capture sees every byte in the same order the
			// subscribers do. No additional locking: Ring.mu serializes this
			// against ScrollbackBytes() reads.
			p.Scrollback.Write(data)
		}
		if err != nil {
			if err != io.EOF {
				p.counters.PtyReadErrors.Add(1)
			}
			// Reap child and emit terminal exit event. We must re-register
			// the natural exit so PanesExited tracks both Close-driven and
			// child-natural exits.
			waitStatus := p.reap()
			p.exitCode.Store(int32(waitStatus))
			seq := p.outSeq.Add(1)
			p.fanout(&proto.Event{
				Pane: p.ID, Kind: "exit", Seq: seq,
				Code: waitStatus,
			})
			p.counters.PanesExited.Add(1)
			if p.OnExit != nil {
				p.OnExit(p)
			}
			return
		}
	}
}

// writer drains in_chan and applies send/resize/signal to the PTY. Also
// emits send_ack/overflow/signal events to all subscribers.
func (p *Pane) writer() {
	defer p.children.Done()
	for msg := range p.inChan {
		switch msg.Kind {
		case "send":
			n, err := p.pty.Write(msg.Data)
			if n > 0 {
				p.counters.BytesWritten.Add(uint64(n))
			}
			if err != nil {
				// emit send_ack with error result so observers learn.
				seq := p.outSeq.Add(1)
				p.fanout(&proto.Event{
					Pane: p.ID, Kind: "send_ack", Seq: seq,
					Client: msg.From, Data: []byte("EIO"),
				})
				continue
			}
			seq := p.outSeq.Add(1)
			p.fanout(&proto.Event{
				Pane: p.ID, Kind: "send_ack", Seq: seq,
				Client: msg.From, Data: []byte("OK"),
			})
		case "resize":
			ws := &pty.Winsize{Rows: msg.Rows, Cols: msg.Cols}
			if err := pty.Setsize(p.pty, ws); err != nil {
				p.counters.PaneResizesRejected.Add(1)
			} else {
				seq := p.outSeq.Add(1)
				p.fanout(&proto.Event{
					Pane: p.ID, Kind: "resize", Seq: seq,
					Cols: msg.Cols, Rows: msg.Rows,
				})
			}
		case "signal":
			if p.cmd != nil && p.cmd.Process != nil {
				pgid, err := pgidOf(p.cmd.Process.Pid)
				if err == nil {
					_ = killPg(pgid, msg.Sig)
				} else {
					_ = p.cmd.Process.Signal(unixSignal(msg.Sig))
				}
			}
			seq := p.outSeq.Add(1)
			p.fanout(&proto.Event{
				Pane: p.ID, Kind: "signal", Seq: seq, Sig: msg.Sig,
			})
		}
	}
}

// fanout delivers ev to every subscriber. Per I4: if a sub's Out channel
// is full, we record overflow (Dropped) and skip; per I6, we never block.
//
// Overflow path bug fix vs original: previously the overflow branch tried
// to enqueue an overflow event AFTER marking the sub Dead, so the overflow
// event itself took the default path. We now try enqueue first and only
// mark the sub Dead if even the overflow event can't be delivered.
func (p *Pane) fanout(ev *proto.Event) {
	p.counters.EventsEmitted.Add(1)
	p.muSubs.RLock()
	defer p.muSubs.RUnlock()
	for _, s := range p.subs {
		if s.Dead.Load() {
			continue
		}
		select {
		case s.Out <- ev:
			p.counters.EventsDelivered.Add(1)
			if ev.Kind == "out" && len(ev.Data) > 0 {
				s.Ring.Write(ev.Data)
			}
		default:
			p.counters.EventsDropped.Add(1)
			dropped := uint64(1)
			overflow := &proto.Event{Pane: p.ID, Kind: "overflow", Dropped: dropped}
			select {
			case s.Out <- overflow:
				p.counters.EventsDelivered.Add(1)
			default:
				// even overflow can't fit — sub is fully wedged; mark dead.
				s.Dead.Store(true)
			}
		}
	}
}

// ScrollbackBytes returns the pane-wide scrollback contents in chronological
// order. Safe to call concurrently with reader(); Ring.mu serializes the
// access. Returns a fresh copy — the caller may retain it indefinitely.
func (p *Pane) ScrollbackBytes() []byte {
	return p.Scrollback.Bytes()
}

// reap waits on the child PID and returns its exit code.
func (p *Pane) reap() int {
	if p.cmd == nil {
		return -1
	}
	err := p.cmd.Wait()
	if err == nil {
		return 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode()
	}
	return -1
}
