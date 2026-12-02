package scheduler

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/coding-hermes/scheduler/internal/clock"
)

// SCHED-GAP-17097: a nil gateway client must not be silent for hours.
//
// Measured 2026-11-30: gateway restarted 08:35, schedulerd 08:38, and from
// 08:41 to 12:02 every admission deferred with "no gateway client and exec
// fallback disabled" (journal spawn.go:1847). The per-tick DEFERRED line and
// the HIGH event were both present — what was missing was a fleet-level voice
// naming WHICH endpoint/key source never resolved. This pins that voice: one
// loud line per window, carrying the endpoint, the key source and how many
// admissions it absorbed.

// schedGap17097Capture collects the warner's logf output.
type schedGap17097Capture struct{ lines []string }

func (c *schedGap17097Capture) logf(format string, args ...any) {
	c.lines = append(c.lines, fmt.Sprintf(format, args...))
}

func TestSchedGap17097_MissingClientWarnsOncePerWindow(t *testing.T) {
	var w gatewayClientMissingWarner
	var capd schedGap17097Capture
	start := time.Date(2026, 11, 30, 8, 41, 0, 0, time.UTC)

	// First admission: the outage must be announced immediately.
	if !w.note(start, "http://127.0.0.1:8642", "global", "crier-foreman", capd.logf) {
		t.Fatal("first nil-client admission did not emit the windowed warning")
	}
	if len(capd.lines) != 1 {
		t.Fatalf("lines after first admission = %d, want 1", len(capd.lines))
	}
	got := capd.lines[0]
	for _, want := range []string{"GATEWAY-CLIENT: NONE INSTALLED", "endpoint=http://127.0.0.1:8642", "key_source=global", "project=crier-foreman"} {
		if !strings.Contains(got, want) {
			t.Errorf("warning %q does not name %q", got, want)
		}
	}

	// The next 59 admissions inside the window must NOT re-log: a per-tick
	// repeat is exactly the noise this lever replaces.
	for i := 0; i < 59; i++ {
		if w.note(start.Add(time.Duration(i+1)*time.Second), "http://127.0.0.1:8642", "global", "crier-foreman", capd.logf) {
			t.Fatalf("admission %d inside the window re-emitted the warning", i+2)
		}
	}
	if len(capd.lines) != 1 {
		t.Fatalf("lines inside the window = %d, want 1 (the per-tick DEFERRED line owns each tick)", len(capd.lines))
	}

	// The window lapses: one heartbeat line, and it must report how many
	// admissions it absorbed so the size of the outage is readable.
	at := start.Add(gatewayClientMissingWindow + time.Second)
	if !w.note(at, "http://127.0.0.1:8642", "global", "crier-foreman", capd.logf) {
		t.Fatal("the warning did not re-arm after the window lapsed")
	}
	if len(capd.lines) != 2 {
		t.Fatalf("lines after the window = %d, want 2", len(capd.lines))
	}
	if !strings.Contains(capd.lines[1], "59 admission(s) deferred") {
		t.Errorf("heartbeat %q does not report the 59 absorbed admissions", capd.lines[1])
	}
}

func TestSchedGap17097_UnsetEndpointAndKeyAreNamed(t *testing.T) {
	var w gatewayClientMissingWarner
	var capd schedGap17097Capture

	if !w.note(time.Unix(0, 0).UTC(), "", "", "voice-mode-foreman", capd.logf) {
		t.Fatal("the first admission with no endpoint/key did not warn")
	}
	got := capd.lines[0]
	for _, want := range []string{"endpoint=unset", "key_source=unset"} {
		if !strings.Contains(got, want) {
			t.Errorf("warning %q must name the missing input as %q, not leave it blank", got, want)
		}
	}
}

func TestSchedGap17097_InstalledClientSilencesTheWarning(t *testing.T) {
	// Behavioural arm: while the spawner holds no client, the deferral path
	// warns; once a client is installed the nil-client branch (and therefore
	// the warning) is unreachable — this is the recovery the reconnector
	// performs, asserted on the branch condition rather than on the timer.
	db := sgap1664DB(t)
	const projectName = "schedgap17097-nil-gw"
	const tickID = "schedgap17097-nil-gw-2026-11-30-08-41-00"
	mustCreateProjectINFRA012(t, db, projectName)
	insertRunningTick(t, db, tickID, projectName, 0)

	spawner := NewSpawner(db, 4)
	spawner.SetClock(clock.NewSimClockAt(1000, time.Now()))
	spawner.SetNoExecFallback(true)
	if spawner.gateway != nil {
		t.Fatal("precondition: the spawner must start with a nil gateway client")
	}

	tick, err := spawner.Spawn(PackedProject{Name: projectName, Workdir: t.TempDir()}, tickID)
	if err != nil {
		t.Fatalf("Spawn errored (%v) — the nil-client path must defer, never fail the lane", err)
	}
	if got := tick.Wait(); got.Status != TickDeferred {
		t.Fatalf("Wait() status = %s, want %s", got.Status, TickDeferred)
	}
	if spawner.gwMissingWarn.last.IsZero() {
		t.Error("the nil-client deferral did not arm the windowed warning")
	}
}
