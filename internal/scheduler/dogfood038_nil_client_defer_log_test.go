package scheduler

import (
	"fmt"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/coding-hermes/scheduler/internal/clock"
)

// DOGFOOD-038: a boot with NO gateway key configured (gateway client nil,
// noExecFallback set) plus a resumed lane must produce exactly ONE
// "DEFERRED:" log line per deferred tick, and that line must name the
// nil-client cause verbatim — never the "gateway transient blip" wording,
// which belongs to genuine transient gateway errors against a CONFIGURED
// gateway (SCHED-GAP-203). Before this row the nil-client path booked
// through transientGatewayDeferral, so every deferred tick logged twice:
// its own correct line PLUS a misattributed "gateway transient blip" line
// for a gateway the daemon never had a client for.

// dogfood038CaptureLog swaps the stdlib logger for a buffer and restores it
// on cleanup. The tests drive Spawn synchronously, so buffered output is
// deterministic.
func dogfood038CaptureLog(t *testing.T) *strings.Builder {
	t.Helper()
	var buf strings.Builder
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return &buf
}

// dogfood038DeferredLines returns the buffer's DEFERRED lines.
func dogfood038DeferredLines(buf *strings.Builder) []string {
	var lines []string
	for _, ln := range strings.Split(buf.String(), "\n") {
		if strings.Contains(ln, "DEFERRED:") {
			lines = append(lines, ln)
		}
	}
	return lines
}

// TestDogfood038_NilClientSingleDeferredLog drives the nil-client shape
// directly through Spawner.Spawn and asserts the log contract: exactly one
// DEFERRED line, naming the nil-client cause, with no "transient blip"
// wording anywhere in the output.
func TestDogfood038_NilClientSingleDeferredLog(t *testing.T) {
	t.Helper()
	gap170BootState(t) // fresh, unarmed gate state (client nil; restores on cleanup)
	gap170ResetGate(t) // and no client left installed for the next test

	db := newTestDB(t)
	const projectName = "dogfood038-nil-log"
	const tickID = "dogfood038-nil-log-2026-11-28-00-00-01"
	mustCreateProjectINFRA012(t, db, projectName)
	insertRunningTick(t, db, tickID, projectName, 0)

	spawner := NewSpawner(db, 4)
	spawner.SetClock(clock.NewSimClockAt(1000, time.Now()))
	// No SetGatewayClient call: the gateway client stays NIL.
	spawner.SetNoExecFallback(true)

	buf := dogfood038CaptureLog(t)

	tick, err := spawner.Spawn(PackedProject{Name: projectName, Workdir: t.TempDir()}, tickID)
	if err != nil {
		t.Fatalf("Spawn returned an error (%v) — the nil-client residual must defer, not error", err)
	}
	if tick == nil {
		t.Fatal("Spawn returned a nil tick on the nil-gateway path")
	}
	outcome := tick.Wait()
	if outcome.Status != TickDeferred {
		t.Fatalf("Wait() status = %s, want %s", outcome.Status, TickDeferred)
	}

	deferred := dogfood038DeferredLines(buf)
	if len(deferred) != 1 {
		t.Fatalf("DEFERRED log lines = %d (%q), want exactly ONE per deferred tick — the nil-client path must not ALSO emit the transientGatewayDeferral blip line (DOGFOOD-038)", len(deferred), deferred)
	}
	if !strings.Contains(deferred[0], "no gateway client and exec fallback disabled") {
		t.Errorf("DEFERRED line = %q, want it to name the nil-client cause verbatim", deferred[0])
	}
	if !strings.Contains(deferred[0], projectName) || !strings.Contains(deferred[0], tickID) {
		t.Errorf("DEFERRED line = %q, want it to name the lane (%s) and tick (%s)", deferred[0], projectName, tickID)
	}
	if strings.Contains(buf.String(), "transient blip") {
		t.Errorf("log output = %q, must NOT contain 'transient blip' — that wording belongs to a genuine transient error against a CONFIGURED gateway, not a nil client", buf.String())
	}
}

// TestDogfood038_TransientBlipWordingSurvives is the other-direction red
// proof: a genuine transient gateway error (a refused dial against a
// CONFIGURED gateway) must still log the transient wording. This guards the
// DOGFOOD-038 fix against over-reach — the blip announcement was moved out
// of the nil-client path, not deleted.
func TestDogfood038_TransientBlipWordingSurvives(t *testing.T) {
	t.Helper()
	gap170BootState(t)
	gap170ResetGate(t)

	db := newTestDB(t)
	const projectName = "dogfood038-blip-log"
	const tickID = "dogfood038-blip-log-2026-11-28-00-00-01"
	mustCreateProjectINFRA012(t, db, projectName)
	insertRunningTick(t, db, tickID, projectName, 0)

	spawner := NewSpawner(db, 4)
	spawner.SetClock(clock.NewSimClockAt(1000, time.Now()))
	// A CONFIGURED gateway client whose dial is refused (server closed).
	spawner.SetGatewayClient(NewGatewayClient(schedGap203BClosedGatewayURL(t), "«redacted:sk-…»", 5*time.Second))
	spawner.SetNoExecFallback(true)

	buf := dogfood038CaptureLog(t)

	tick, err := spawner.Spawn(PackedProject{Name: projectName, Workdir: t.TempDir()}, tickID)
	if err != nil {
		t.Fatalf("Spawn returned an error (%v) — a refused dial is a transient blip, must defer", err)
	}
	if tick == nil {
		t.Fatal("Spawn returned a nil tick on the transient blip path")
	}
	outcome := tick.Wait()
	if outcome.Status != TickDeferred {
		t.Fatalf("Wait() status = %s, want %s", outcome.Status, TickDeferred)
	}
	if !strings.Contains(outcome.Error, "connection refused") {
		t.Errorf("outcome.Error = %q, want the gateway's own error text", outcome.Error)
	}

	deferred := dogfood038DeferredLines(buf)
	if len(deferred) != 1 {
		t.Fatalf("DEFERRED log lines = %d (%q), want exactly one for the genuine blip", len(deferred), deferred)
	}
	if !strings.Contains(deferred[0], "gateway transient blip") {
		t.Errorf("DEFERRED line = %q, want the transient wording 'gateway transient blip' — the blip announcement must survive the DOGFOOD-038 split", deferred[0])
	}
	if strings.Contains(deferred[0], "no gateway client and exec fallback disabled") {
		t.Errorf("DEFERRED line = %q, must NOT borrow the nil-client wording on a CONFIGURED gateway", deferred[0])
	}
}

// TestDogfood038_NilClientRowFailureTextExact pins the full-stack row text:
// through the slot pool → lifecycle.Complete chain, the ticks row's error
// column carries the exact SCHED-GAP-1664 wording with ONLY the lane name
// interpolated.
func TestDogfood038_NilClientRowFailureTextExact(t *testing.T) {
	t.Helper()
	gap170BootState(t)
	gap170ResetGate(t)

	db := newTestDB(t)
	const projectName = "dogfood038-row-text"
	const tickID = "dogfood038-row-text-2026-11-28-00-00-01"
	mustCreateProjectINFRA012(t, db, projectName)
	insertRunningTick(t, db, tickID, projectName, 0)

	loop := NewLoop(db, time.Minute, time.Hour, 10, 100, 5)
	loop.SetClock(clock.NewSimClockAt(1001, time.Now()))
	loop.SetNoDeliver(true)
	// No SetGatewayClient call: gateway client NIL.
	loop.SetNoExecFallback(true)
	loop.SetTickTimeout(30 * time.Second)

	fsTickID := loop.slotPool.Spawn(PackedProject{Name: projectName, Workdir: t.TempDir()}, time.Now(), true, db)
	status, ok := waitForTickTerminal(t, db, fsTickID, 20*time.Second)
	if !ok {
		t.Fatalf("tick %s never reached a terminal state", fsTickID)
	}
	if status != "deferred" {
		t.Fatalf("ticks.status = %q, want \"deferred\"", status)
	}
	var rowErr string
	if err := db.QueryRow(`SELECT error FROM ticks WHERE id = ?`, fsTickID).Scan(&rowErr); err != nil {
		t.Fatalf("read ticks.error: %v", err)
	}
	want := fmt.Sprintf("no gateway client and exec fallback disabled for %s", projectName)
	if rowErr != want {
		t.Errorf("ticks.error = %q, want exactly %q — the SCHED-GAP-1664 wording with only the lane name interpolated", rowErr, want)
	}
}
