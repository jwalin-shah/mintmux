package server

import "mintmux/internal/proto"

// ack sends a ctrl_ack event back to the client. Non-blocking: drops
// with a counter increment when outBuf is full. cmd may be nil for
// replies to wire-level errors where we could not parse a command id.
//
// Spec deviated from: the task text shows `c.outBuf <- ev // blocks if
// buffer full`, but the CRITICAL RULES section mandates "Never block on
// a slow client's outBuf; drop with counter increment" and I6. ack uses
// a select-with-default (and a <-c.done arm) so a slow or closed client
// never wedges the dispatcher.
func (c *Client) ack(cmd *proto.Cmd, result string) {
	ev := &proto.Event{V: 1, Kind: "ctrl_ack", Result: result}
	if cmd != nil {
		ev.ID = cmd.ID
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

// sendEvent pushes a non-ack event onto the client's outBuf. Used by
// dispatch cases that produce events directly (pong, list_panes meta).
// Same non-blocking contract as ack.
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
