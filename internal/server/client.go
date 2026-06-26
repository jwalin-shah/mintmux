package server

import (
	"bufio"
	"encoding/json"
	"net"
	"sync"
	"sync/atomic"

	"mintmux/internal/pane"
	"mintmux/internal/proto"
)

// Per-client channel capacities.
const (
	outBufCap = 1024
	ctrlInCap = 64
)

// Client is one connected mintmux client over a Unix socket. Three
// goroutines cooperate: readLoop decodes JSONL cmds from the conn and
// feeds them to ctrlIn; dispatcherLoop drains ctrlIn and calls
// dispatch(); writeLoop drains outBuf back to the conn. Per-pane
// forwarder goroutines pull from each subscribed pane's sub.Out and
// push into outBuf.
type Client struct {
	ID     uint64
	conn   net.Conn
	reader *bufio.Reader
	frame  *proto.Frame // write path; mutex-guarded inside Frame
	server *Server

	outBuf chan *proto.Event // buffered 1024 (data plane only, I6)
	ackBuf chan *proto.Event // buffered 16 (control plane priority, I6)
	ctrlIn chan *proto.Cmd   // buffered 64 (control plane only, I6)

	subsMu       sync.Mutex
	subs         map[uint64]*pane.Sub
	forwarders   map[uint64]chan struct{} // paneID -> per-forwarder done
	forwardersWg sync.WaitGroup

	nextSeq atomic.Uint64 // monotonic seq assigned by this client for sends

	closed    atomic.Bool
	closeOnce sync.Once
	done      chan struct{} // closed on Close; read/write/dispatch select on it

	wg sync.WaitGroup // tracks readLoop, writeLoop, dispatcherLoop
}

// newClient constructs a Client. Does NOT start goroutines — call Run.
func newClient(s *Server, conn net.Conn) *Client {
	c := &Client{
		ID:         s.nextClient.Add(1),
		conn:       conn,
		reader:     bufio.NewReader(conn),
		frame:      proto.NewFrame(conn),
		server:     s,
		outBuf:     make(chan *proto.Event, outBufCap),
		ackBuf:     make(chan *proto.Event, 16),
		ctrlIn:     make(chan *proto.Cmd, ctrlInCap),
		subs:       map[uint64]*pane.Sub{},
		forwarders: map[uint64]chan struct{}{},
		done:       make(chan struct{}),
	}
	if s.Counters != nil {
		s.Counters.ClientsAccepted.Add(1)
	}
	return c
}

// Run starts the three main goroutines and blocks until they have all
// exited. After they exit, Run stops and waits for any remaining
// forwarder goroutines before returning.
func (c *Client) Run() {
	c.wg.Add(3)
	go func() { defer c.wg.Done(); c.readLoop() }()
	go func() { defer c.wg.Done(); c.writeLoop() }()
	go func() { defer c.wg.Done(); c.dispatcherLoop() }()
	c.wg.Wait()

	// All three main loops have exited. Stop forwarders (their done
	// channels have not yet been closed), then wait for them.
	c.stopAllForwarders()
	c.forwardersWg.Wait()

	if c.server != nil && c.server.Counters != nil {
		c.server.Counters.ClientsClosed.Add(1)
	}
}

// Close shuts the client down. Safe to call multiple times — sync.Once
// (AX-005). Closes done and the conn; the main loops observe this and
// exit, then Run stops the forwarders.
func (c *Client) Close() {
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		close(c.done)
		if c.conn != nil {
			_ = c.conn.Close()
		}
	})
}

// readLoop decodes JSONL cmds from the conn and feeds them to ctrlIn.
// Wire-level errors (malformed JSON) are reported via ctrl_ack but do
// NOT close the connection. Protocol violations (ValidateCmd fails)
// close the connection after sending EPROTO.
func (c *Client) readLoop() {
	for {
		line, err := c.reader.ReadBytes('\n')
		if err != nil {
			return
		}
		var cmd proto.Cmd
		if err := json.Unmarshal(line, &cmd); err != nil {
			// Wire error: reply EPROTO with no cmd id, continue.
			c.ack(nil, proto.ResultEPROTO)
			continue
		}
		if err := proto.ValidateCmd(&cmd); err != nil {
			// Protocol violation: reply with cmd id, then close.
			c.ack(&cmd, proto.ResultEPROTO)
			return
		}
		select {
		case c.ctrlIn <- &cmd:
		case <-c.done:
			return
		}
	}
}

// writeLoop drains ackBuf (priority, I6) then outBuf to the conn.
// ackBuf is checked non-blockingly before every outBuf read so control
// acks never queue behind data events.
func (c *Client) writeLoop() {
	for {
		// I6: drain any pending acks before reading data events.
		select {
		case ev := <-c.ackBuf:
			if ev != nil {
				if err := c.frame.WriteEvent(ev); err != nil {
					return
				}
			}
			continue
		default:
		}
		// Block on both channels; ackBuf gets priority when both are ready.
		select {
		case ev := <-c.ackBuf:
			if ev != nil {
				if err := c.frame.WriteEvent(ev); err != nil {
					return
				}
			}
		case ev := <-c.outBuf:
			if ev == nil {
				continue
			}
			if err := c.frame.WriteEvent(ev); err != nil {
				return
			}
		case <-c.done:
			return
		}
	}
}

// dispatcherLoop drains ctrlIn and dispatches each command.
func (c *Client) dispatcherLoop() {
	for {
		select {
		case cmd := <-c.ctrlIn:
			if cmd != nil {
				dispatch(c, cmd)
			}
		case <-c.done:
			return
		}
	}
}

// forwardEvents drains sub.Out and pushes onto c.outBuf, never blocking.
// Exits when:
//   - sub.Dead is true (the sub is fully wedged),
//   - an "exit" event is observed (the pane has terminated; no further
//     events will arrive on this sub.Out),
//   - done is closed (the client is shutting down or unsubscribed).
//
// P1 fix — event leak after unsubscribe: Go's select is fair between
// ready cases, so when done closes while sub.Out has buffered events,
// select can pick sub.Out and deliver a stray event after the
// unsubscribe ctrl_ack. Two guards close this window:
//
//  1. Priority check at the top of every iteration: if done is already
//     closed, return before reading another event.
//  2. After dequeuing from sub.Out, re-check done before delivery: if
//     done closed while we were blocked in the select, discard the event
//     rather than delivering it after the ack.
func (c *Client) forwardEvents(paneID uint64, sub *pane.Sub, done <-chan struct{}) {
	defer c.forwardersWg.Done()
	for {
		// Priority check: if done is already closed, stop before
		// pulling another event off sub.Out.
		select {
		case <-done:
			return
		default:
		}
		if sub.Dead.Load() {
			return
		}
		select {
		case <-done:
			return
		case ev := <-sub.Out:
			if ev == nil {
				return
			}
			// Re-check done: done may have closed while we were blocked
			// above. Discard rather than deliver after the unsubscribe ack.
			select {
			case <-done:
				return
			default:
			}
			c.deliverPaneEvent(sub, ev)
			if ev.Kind == "exit" {
				// No further events from this pane. Stop the forwarder.
				return
			}
		}
	}
}

// deliverPaneEvent pushes a proto.Event to outBuf. Non-blocking: on
// overflow, increments EventsDropped and best-effort enqueues an overflow
// event. Marks sub.Dead if even the overflow cannot be enqueued.
func (c *Client) deliverPaneEvent(sub *pane.Sub, ev *proto.Event) {
	select {
	case c.outBuf <- ev:
		if c.server.Counters != nil {
			c.server.Counters.EventsDelivered.Add(1)
		}
	default:
		if c.server.Counters != nil {
			c.server.Counters.EventsDropped.Add(1)
		}
		overflow := &proto.Event{
			V: 1, Kind: "overflow", Pane: ev.Pane, Dropped: 1,
		}
		select {
		case c.outBuf <- overflow:
		default:
			sub.Dead.Store(true)
		}
	}
}

// subscribePane adds the client to a pane's subscriber list and starts a
// forwarder goroutine. Idempotent: returns true if already subscribed.
// On first subscribe, replays current scrollback as a capture event so the
// client immediately sees existing pane content without a separate capture_pane.
func (c *Client) subscribePane(p *pane.Pane) bool {
	c.subsMu.Lock()
	if _, ok := c.subs[p.ID]; ok {
		c.subsMu.Unlock()
		return true
	}
	sub := p.Subscribe(c.ID)
	c.subs[p.ID] = sub
	done := make(chan struct{})
	c.forwarders[p.ID] = done
	c.forwardersWg.Add(1)
	go c.forwardEvents(p.ID, sub, done)
	c.subsMu.Unlock()

	// Replay existing scrollback to the new subscriber. sendEvent is
	// non-blocking so this is safe to call without subsMu.
	if data := p.ScrollbackBytes(); len(data) > 0 {
		c.sendEvent(&proto.Event{
			V:    1,
			Kind: "capture",
			Pane: p.ID,
			Data: data,
		})
	}
	return true
}

// stopForwarder closes the done channel for a single pane's forwarder.
// Used by Server.stopForwardersForPane (kill_pane, kill_session).
func (c *Client) stopForwarder(paneID uint64) {
	c.subsMu.Lock()
	defer c.subsMu.Unlock()
	if done, ok := c.forwarders[paneID]; ok {
		close(done)
		delete(c.forwarders, paneID)
	}
}

// stopAllForwarders closes every per-forwarder done channel. Called by
// Run after the three main loops have exited.
func (c *Client) stopAllForwarders() {
	c.subsMu.Lock()
	defer c.subsMu.Unlock()
	for id, done := range c.forwarders {
		close(done)
		delete(c.forwarders, id)
	}
}

// unsubscribePane detaches the client from a pane. Idempotent.
//
// P1 fix: after closing done we drain sub.Out so the forwarder goroutine
// cannot pick up a buffered event and deliver it to outBuf after the
// ctrl_ack for the unsubscribe command. Combined with the re-check inside
// forwardEvents, this eliminates the stray-events-after-ack race.
func (c *Client) unsubscribePane(paneID uint64) {
	c.subsMu.Lock()
	done, hadFwd := c.forwarders[paneID]
	if hadFwd {
		delete(c.forwarders, paneID)
	}
	sub, hadSub := c.subs[paneID]
	if hadSub {
		delete(c.subs, paneID)
	}
	c.subsMu.Unlock()

	if hadFwd && done != nil {
		close(done)
	}
	// Drain any events buffered in sub.Out so they cannot be picked up by
	// the forwarder goroutine after done is closed.
	if sub != nil {
		for {
			select {
			case <-sub.Out:
			default:
				goto drained
			}
		}
	drained:
	}
	if hadSub && c.server != nil {
		if pp, ok := c.server.paneByID(paneID); ok {
			pp.Unsubscribe(c.ID)
		}
	}
}

// unsubscribeAll detaches the client from every currently subscribed pane.
// Used by the pane=0 unsubscribe command (global detach).
func (c *Client) unsubscribeAll() {
	c.subsMu.Lock()
	paneIDs := make([]uint64, 0, len(c.subs))
	for id := range c.subs {
		paneIDs = append(paneIDs, id)
	}
	c.subsMu.Unlock()
	for _, id := range paneIDs {
		c.unsubscribePane(id)
	}
}
