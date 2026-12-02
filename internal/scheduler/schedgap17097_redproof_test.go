package scheduler

import (
	"bytes"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/coding-hermes/scheduler/internal/clock"
)

// SCHED-GAP-17097 RED-PROOF: drives the SAME nil-client admission the row
// describes and asserts the fleet-level line is present. At the parent commit
// no such line exists, so this test fails there; after the fix it passes.
// It compiles at both commits (no new symbols), so the red arm is behavioural,
// not a compile failure.
func TestSchedGap17097_RedProof_NilClientAnnouncesOutage(t *testing.T) {
	// Compile-neutral: the warner type only exists after the fix, so this
	// red-proof must not reference it.
	db := sgap1664DB(t)
	const projectName = "schedgap17097-redproof"
	const tickID = "schedgap17097-redproof-2026-11-30-08-41-00"
	mustCreateProjectINFRA012(t, db, projectName)
	insertRunningTick(t, db, tickID, projectName, 0)

	var buf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(oldOut) })

	spawner := NewSpawner(db, 4)
	spawner.SetClock(clock.NewSimClockAt(1000, time.Now()))
	spawner.SetNoExecFallback(true)

	tick, err := spawner.Spawn(PackedProject{Name: projectName, Workdir: t.TempDir()}, tickID)
	if err != nil {
		t.Fatalf("Spawn errored (%v)", err)
	}
	tick.Wait()

	out := buf.String()
	if !strings.Contains(out, "GATEWAY-CLIENT: NONE INSTALLED") {
		t.Fatalf("the nil-client admission never emitted a fleet-level outage line; log was:\n%s", out)
	}
	if !strings.Contains(out, "key_source=") {
		t.Fatalf("the outage line does not name the key source; log was:\n%s", out)
	}
}
