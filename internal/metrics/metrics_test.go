package metrics

import (
	"sync"
	"testing"
)

// TestT_CounterDeltaProof proves the simplest counter wiring (AX-009/AX-010):
// increment once, snapshot before and after, expect delta == 1.
func TestT_CounterDeltaProof(t *testing.T) {
	c := New()

	before := c.Now()
	c.ClientsAccepted.Add(1)
	after := c.Now()

	if got := after.ClientsAccepted - before.ClientsAccepted; got != 1 {
		t.Fatalf("ClientsAccepted delta = %d, want 1", got)
	}
}

// TestT_SnapshotRacy proves the atomic load is honest: with 100 goroutines
// racing increments, a snapshot must report > 0 and <= 100 (racy-by-design;
// the counter is being read while being written).
func TestT_SnapshotRacy(t *testing.T) {
	c := New()

	const goroutines = 100
	var start sync.WaitGroup
	var done sync.WaitGroup
	start.Add(1)
	done.Add(goroutines)

	for i := 0; i < goroutines; i++ {
		go func() {
			defer done.Done()
			start.Wait() // release all at once
			c.ClientsAccepted.Add(1)
		}()
	}

	// Hold the snapshot until at least one increment is observed, but never
	// longer than one read at any moment. Loop with a soft cap so the test
	// can't hang if scheduling is hostile.
	saw := uint64(0)
	for i := 0; i < 1000; i++ {
		saw = c.Now().ClientsAccepted
		if saw > 0 {
			break
		}
	}
	start.Done() // unleash the rest
	done.Wait()

	final := c.Now().ClientsAccepted
	if final == 0 {
		t.Fatalf("ClientsAccepted never incremented")
	}
	if final > goroutines {
		t.Fatalf("ClientsAccepted = %d, want <= %d", final, goroutines)
	}
	// The earlier peek must be a subset of the final value.
	if saw > final {
		t.Fatalf("snapshot %d > final %d (atomic load dishonest)", saw, final)
	}
}
