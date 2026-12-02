package api

import (
	"testing"
	"time"
)

// TestDrainAuditsWaitsForInflight pins the teardown contract: an audit write
// already in flight must finish before DrainAudits returns, and no new audit
// may start afterwards. This is the ordering that keeps a late federation
// audit from touching the *sql.DB after the test's TempDir cleanup closes it.
func TestDrainAuditsWaitsForInflight(t *testing.T) {
	s := NewServer(nil, nil)

	if !s.beginAudit() {
		t.Fatal("beginAudit refused before any drain")
	}

	drained := make(chan struct{})
	go func() {
		s.DrainAudits()
		close(drained)
	}()

	select {
	case <-drained:
		t.Fatal("DrainAudits returned while an audit write was still in flight")
	case <-time.After(50 * time.Millisecond):
	}

	s.endAudit()

	select {
	case <-drained:
	case <-time.After(time.Second):
		t.Fatal("DrainAudits did not return after the in-flight audit ended")
	}

	if s.beginAudit() {
		t.Fatal("beginAudit accepted a new write after DrainAudits")
	}
	s.DrainAudits() // idempotent: no deadlock, no panic
}
