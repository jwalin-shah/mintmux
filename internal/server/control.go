package server

import "mintmux/internal/proto"

// ack sends a ctrl_ack event back to the client. Blocks until the event
// is enqueued or the client is done. cmd may be nil for replies to
// wire-level errors where we could not parse a command id.
//
// P4 fix: the previous implementation had a `default` drop arm so ctrl_acks
// were silently lost when outBuf was full under stress. ctrl_acks are
// critical — the client cannot make forward progress without them — so we
// never drop them. Blocking here is safe: outBuf drains continuously via
// writeLoop, and the done arm prevents a closed client from wedging dispatch.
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
