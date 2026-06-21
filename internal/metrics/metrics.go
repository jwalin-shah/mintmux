// Package metrics provides process-wide atomic counters. Per AX-009/AX-010,
// every counter here MUST be exercised by a test that observes delta > 0 —
// a counter that reads 0 after N>0 calls is NOT wired.
//
// Counters are accessed via atomic loads. Snapshots are racy-by-design
// (a snapshot may interleave with concurrent increments); tests assert
// deltas, not absolute values.
package metrics

import (
	"sync/atomic"
	"time"
)

// Counters is the process-wide counter set. Construct once at server start
// and pass pointers to subsystems.
type Counters struct {
	// Connection lifecycle
	ClientsAccepted atomic.Uint64
	ClientsClosed   atomic.Uint64

	// Pane lifecycle
	PanesCreated atomic.Uint64
	PanesExited  atomic.Uint64
	BytesRead    atomic.Uint64 // sum of n returned by Read
	BytesWritten atomic.Uint64 // sum of n written to PTY master

	// Event dispatch
	EventsEmitted   atomic.Uint64
	EventsDropped   atomic.Uint64 // backpressure overflow
	EventsDelivered atomic.Uint64 // successfully written to a client

	// Send path
	SendsAccepted atomic.Uint64
	SendsRejected atomic.Uint64 // in_chan full → EBUSY to client

	// Pane error paths
	PaneResizesRejected atomic.Uint64 // Setsize failure
	PtyReadErrors       atomic.Uint64 // non-EOF from pty.Read
	PaneSpawnFailures   atomic.Uint64 // pty.StartWithSize failed

	// Lua integration
	LuaCallbacksRun     atomic.Uint64
	LuaCallbackErrors   atomic.Uint64
	LuaCallbackDropped  atomic.Uint64 // overflow in callback dispatch
	LuaCallbackDuration atomic.Int64  // nanoseconds, summed

	// Server lifecycle
	StartTime time.Time
}

// New constructs an initialized Counters.
func New() *Counters {
	return &Counters{StartTime: time.Now()}
}

// Snapshot is a point-in-time view. Racy-by-design.
type Snapshot struct {
	ClientsAccepted     uint64
	ClientsClosed       uint64
	PanesCreated        uint64
	PanesExited         uint64
	BytesRead           uint64
	BytesWritten        uint64
	EventsEmitted       uint64
	EventsDropped       uint64
	EventsDelivered     uint64
	SendsAccepted       uint64
	SendsRejected       uint64
	PaneResizesRejected uint64
	PtyReadErrors       uint64
	PaneSpawnFailures   uint64
	LuaCallbacksRun     uint64
	LuaCallbackErrors   uint64
	LuaCallbackDropped  uint64
	LuaCallbackDuration int64
	UptimeSeconds       float64
}

// Now returns a racy snapshot of current values.
func (c *Counters) Now() Snapshot {
	return Snapshot{
		ClientsAccepted:     c.ClientsAccepted.Load(),
		ClientsClosed:       c.ClientsClosed.Load(),
		PanesCreated:        c.PanesCreated.Load(),
		PanesExited:         c.PanesExited.Load(),
		BytesRead:           c.BytesRead.Load(),
		BytesWritten:        c.BytesWritten.Load(),
		EventsEmitted:       c.EventsEmitted.Load(),
		EventsDropped:       c.EventsDropped.Load(),
		EventsDelivered:     c.EventsDelivered.Load(),
		SendsAccepted:       c.SendsAccepted.Load(),
		SendsRejected:       c.SendsRejected.Load(),
		PaneResizesRejected: c.PaneResizesRejected.Load(),
		PtyReadErrors:       c.PtyReadErrors.Load(),
		PaneSpawnFailures:   c.PaneSpawnFailures.Load(),
		LuaCallbacksRun:     c.LuaCallbacksRun.Load(),
		LuaCallbackErrors:   c.LuaCallbackErrors.Load(),
		LuaCallbackDropped:  c.LuaCallbackDropped.Load(),
		LuaCallbackDuration: c.LuaCallbackDuration.Load(),
		UptimeSeconds:       time.Since(c.StartTime).Seconds(),
	}
}
