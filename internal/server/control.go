package server

import "mintmux/internal/proto"

// ack sends a ctrl_ack event to the client via the high-priority ackBuf
// (I6: control-plane events never queue behind data events in outBuf).
// Blocks until the event is enqueued or the client is done. cmd may be
// nil for replies to wire-level errors.
func (c *Client) ack(cmd *proto.Cmd, result string) {
	ev := &proto.Event{V: 1, Kind: "ctrl_ack", Result: result}
	if cmd != nil {
		ev.ID = cmd.ID
	}
	select {
	case c.ackBuf <- ev:
		if c.server != nil && c.server.Counters != nil {
			c.server.Counters.EventsDelivered.Add(1)
		}
	case <-c.done:
	}
}

// ackPane sends a successful ctrl_ack that includes the spawned pane ID and
// session name, so callers don't need a separate list_panes round-trip.
func (c *Client) ackPane(cmd *proto.Cmd, paneID uint64, session string) {
	ev := &proto.Event{V: 1, Kind: "ctrl_ack", Result: proto.ResultOK, Pane: paneID, Session: session}
	if cmd != nil {
		ev.ID = cmd.ID
	}
	select {
	case c.ackBuf <- ev:
		if c.server != nil && c.server.Counters != nil {
			c.server.Counters.EventsDelivered.Add(1)
		}
	case <-c.done:
	}
}

// sendEvent pushes a non-ack event onto the client's data-plane outBuf.
// Used by dispatch cases that produce events directly (pong, meta, capture).
// Non-blocking: drops on overflow (counted in EventsDropped).
func (c *Client) sendEvent(ev *proto.Event) {
	if ev.V == 0 {
		ev.V = 1
	}
	select {
	case c.outBuf <- ev:
		if c.server != nil && c.server.Counters != nil {
			c.server.Counters.EventsDelivered.Add(1)
		}
	case <-c.done:
	default:
		if c.server != nil && c.server.Counters != nil {
			c.server.Counters.EventsDropped.Add(1)
		}
	}
}
