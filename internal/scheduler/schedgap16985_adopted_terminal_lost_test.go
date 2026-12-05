package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/coding-hermes/scheduler/internal/database"
)

// SCHED-GAP-16985: a tick adopted at startup (adoptLiveGatewayTicksAtStartup)
// whose owner then dies before writing a durable terminal state must NOT
// vanish silently. These tests pin the three non-silent surfaces:
//
//	(a) the row is distinguishable — reason_code 'unknown:adopted_terminal_lost'
//	    instead of the bare 'lane_unavailable' every owner-gone reap used to
//	    write, plus the durable ticks.adopted_at stamp;
//	(b) an escalation event (same channel alert_escalation.go uses) carrying
//	    tick_id, adopted_at and the explicit artifact-path absence marker;
//	(c) the forced-failure path: when the durable terminal write itself fails,
//	    the alert still fires, the row stays 'running' under ordinary reaper
//	    ownership, and the throttle keeps repeat passes from spamming.

// adoptedAtOf reads the durable adoption stamp (migration v100).
func adoptedAtOf(t *testing.T, db *sql.DB, tickID string) string {
	t.Helper()
	var adoptedAt string
	if err := db.QueryRow(`SELECT adopted_at FROM ticks WHERE id = ?`, tickID).Scan(&adoptedAt); err != nil {
		t.Fatalf("read adopted_at for %s: %v", tickID, err)
	}
	return adoptedAt
}

// adoptedAlertRows returns every SCHED-GAP-16985 escalation event for a tick,
// oldest first, as decoded details payloads.
func adoptedAlertRows(t *testing.T, db *sql.DB, tickID string) []map[string]any {
	t.Helper()
	rows, err := db.Query(
		`SELECT severity, message, details FROM events
		 WHERE component = 'escalation'
		   AND message LIKE '%could not reach a durable terminal state%'
		   AND json_extract(details, '$.tick_id') = ?
		 ORDER BY created_at ASC`, tickID)
	if err != nil {
		t.Fatalf("query adopted-terminal-lost alerts: %v", err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var severity, message, details string
		if err := rows.Scan(&severity, &message, &details); err != nil {
			t.Fatalf("scan alert row: %v", err)
		}
		if severity != string(SeverityHigh) {
			t.Errorf("alert severity = %q, want HIGH", severity)
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(details), &payload); err != nil {
			t.Fatalf("alert details not JSON: %v", err)
		}
		out = append(out, payload)
	}
	return out
}

// adoptOneLiveGatewayTick seeds a live gateway tick, runs startup adoption,
// and asserts the claim AND the durable SCHED-GAP-16985 stamp landed.
func adoptOneLiveGatewayTick(t *testing.T, db *sql.DB, loop *Loop, project, tickID string) string {
	t.Helper()
	mustCreateProjectINFRA012(t, db, project)
	fresh := time.Now().UTC().Add(-time.Minute)
	insertGatewayTickState(t, db, tickID, project, fresh, &fresh)
	if got := loop.adoptLiveGatewayTicksAtStartup(); got != 1 {
		t.Fatalf("startup adoption = %d projects, want 1", got)
	}
	adoptedAt := adoptedAtOf(t, db, tickID)
	if adoptedAt == "" {
		t.Fatal("adoption left no durable adopted_at stamp — a later lost terminal state would be indistinguishable")
	}
	if _, err := time.Parse(time.RFC3339, adoptedAt); err != nil {
		t.Fatalf("adopted_at %q is not RFC3339: %v", adoptedAt, err)
	}
	return adoptedAt
}

// ageHeartbeatPastReap moves the tick's heartbeat beyond gatewayZombieMaxAge
// so both reapers select it.
func ageHeartbeatPastReap(t *testing.T, db *sql.DB, tickID string) {
	t.Helper()
	stale := time.Now().UTC().Add(-gatewayZombieMaxAge - time.Minute)
	if _, err := db.Exec(`UPDATE ticks SET heartbeat_at = ? WHERE id = ?`,
		stale.Format(time.RFC3339), tickID); err != nil {
		t.Fatalf("age heartbeat: %v", err)
	}
}

func TestSCHEDGAP16985_AdoptedReapIsDistinguishableAndAlerts(t *testing.T) {
	db := newTestDB(t)
	const project = "schedgap16985-reap"
	const tickID = "schedgap16985-reap-tick"
	loop := NewLoop(db, time.Minute, time.Hour, 10, 100, 2)
	adoptedAt := adoptOneLiveGatewayTick(t, db, loop, project, tickID)

	ageHeartbeatPastReap(t, db, tickID)
	loop.cleanDanglingOnStartup()

	if got := tickStatusOf(t, db, tickID); got != "timeout" {
		t.Fatalf("adopted reaped tick status = %q, want timeout", got)
	}
	var reason string
	if err := db.QueryRow(`SELECT COALESCE(reason_code, '') FROM ticks WHERE id = ?`, tickID).Scan(&reason); err != nil {
		t.Fatalf("read reason_code: %v", err)
	}
	if reason == database.TickReasonCodeLaneUnavailable {
		t.Fatalf("adopted tick reaped with bare reason_code %q — indistinguishable from an ordinary lane_unavailable reap", reason)
	}
	if reason != "unknown:adopted_terminal_lost" {
		t.Fatalf("adopted tick reason_code = %q, want %q", reason, "unknown:adopted_terminal_lost")
	}
	if got := adoptedAtOf(t, db, tickID); got != adoptedAt {
		t.Fatalf("adopted_at changed by reap: %q -> %q", adoptedAt, got)
	}

	alerts := adoptedAlertRows(t, db, tickID)
	if len(alerts) != 1 {
		t.Fatalf("adopted-terminal-lost alerts = %d, want exactly 1", len(alerts))
	}
	payload := alerts[0]
	if payload["tick_id"] != tickID {
		t.Errorf("alert tick_id = %v, want %q", payload["tick_id"], tickID)
	}
	if payload["project"] != project {
		t.Errorf("alert project = %v, want %q", payload["project"], project)
	}
	if payload["adopted_at"] != adoptedAt {
		t.Errorf("alert adopted_at = %v, want the durable stamp %q", payload["adopted_at"], adoptedAt)
	}
	if payload["artifact_path"] != adoptedTickArtifactPathAbsent {
		t.Errorf("alert artifact_path = %v, want explicit absence marker %q", payload["artifact_path"], adoptedTickArtifactPathAbsent)
	}
	if payload["cause"] != "owner_exited_before_terminal_write" {
		t.Errorf("alert cause = %v, want owner_exited_before_terminal_write", payload["cause"])
	}
}

func TestSCHEDGAP16985_NonAdoptedReapStaysLaneUnavailable(t *testing.T) {
	db := newTestDB(t)
	const project = "schedgap16985-plain"
	const tickID = "schedgap16985-plain-tick"
	mustCreateProjectINFRA012(t, db, project)
	now := time.Now().UTC()
	// Stale from the start and never adopted — the ordinary S-GAP-003 shape.
	insertGatewayTickState(t, db, tickID, project,
		now.Add(-30*time.Minute), timePtr(now.Add(-20*time.Minute)))

	loop := NewLoop(db, time.Minute, time.Hour, 10, 100, 2)
	loop.cleanDanglingOnStartup()

	if got := tickStatusOf(t, db, tickID); got != "timeout" {
		t.Fatalf("non-adopted stale tick status = %q, want timeout", got)
	}
	var reason string
	if err := db.QueryRow(`SELECT COALESCE(reason_code, '') FROM ticks WHERE id = ?`, tickID).Scan(&reason); err != nil {
		t.Fatalf("read reason_code: %v", err)
	}
	if reason != database.TickReasonCodeLaneUnavailable {
		t.Fatalf("non-adopted reap reason_code = %q, want %q (ordinary rows unchanged)", reason, database.TickReasonCodeLaneUnavailable)
	}
	if alerts := adoptedAlertRows(t, db, tickID); len(alerts) != 0 {
		t.Fatalf("non-adopted reap emitted %d adopted-terminal-lost alerts, want 0", len(alerts))
	}
}

// TestSCHEDGAP16985_ForcedTerminalWriteFailureAlerts is the forced-failure
// regression: a trigger aborts every UPDATE on ticks, so the adopted row
// CANNOT reach durable terminal state. The alert must fire anyway (with the
// write error in the payload), the row must stay 'running' under ordinary
// reaper ownership, and repeated passes must not re-alert.
func TestSCHEDGAP16985_ForcedTerminalWriteFailureAlerts(t *testing.T) {
	db := newTestDB(t)
	const project = "schedgap16985-forced"
	const tickID = "schedgap16985-forced-tick"
	loop := NewLoop(db, time.Minute, time.Hour, 10, 100, 2)
	adoptedAt := adoptOneLiveGatewayTick(t, db, loop, project, tickID)
	ageHeartbeatPastReap(t, db, tickID)

	if _, err := db.Exec(`CREATE TRIGGER schedgap16985_fail_update BEFORE UPDATE ON ticks
		BEGIN SELECT RAISE(ABORT, 'forced terminal-write failure'); END`); err != nil {
		t.Fatalf("create failure trigger: %v", err)
	}

	loop.cleanDanglingOnStartup()

	if got := tickStatusOf(t, db, tickID); got != "running" {
		t.Fatalf("tick status after failed terminal write = %q, want running (ordinary reaper ownership, no fabricated terminal state)", got)
	}
	alerts := adoptedAlertRows(t, db, tickID)
	if len(alerts) != 1 {
		t.Fatalf("alerts after forced write failure = %d, want exactly 1", len(alerts))
	}
	payload := alerts[0]
	if payload["tick_id"] != tickID || payload["adopted_at"] != adoptedAt ||
		payload["artifact_path"] != adoptedTickArtifactPathAbsent {
		t.Errorf("forced-failure alert missing required fields: %v", payload)
	}
	if payload["cause"] != "terminal_write_failed" {
		t.Errorf("alert cause = %v, want terminal_write_failed", payload["cause"])
	}
	writeErr, _ := payload["terminal_write_error"].(string)
	if !strings.Contains(writeErr, "forced terminal-write failure") {
		t.Errorf("alert terminal_write_error = %q, want it to carry the write failure", writeErr)
	}

	// A second pass retries the reap (the row is still running) but must NOT
	// re-alert — the durable throttle keeps a stuck row from spamming.
	loop.cleanDanglingOnStartup()
	if got := tickStatusOf(t, db, tickID); got != "running" {
		t.Fatalf("tick status after throttled retry = %q, want running", got)
	}
	if alerts := adoptedAlertRows(t, db, tickID); len(alerts) != 1 {
		t.Fatalf("alerts after throttled retry = %d, want still 1", len(alerts))
	}

	// Once the write path recovers, the row reaches its distinguishable
	// terminal state and the alert count stays at one.
	if _, err := db.Exec(`DROP TRIGGER schedgap16985_fail_update`); err != nil {
		t.Fatalf("drop failure trigger: %v", err)
	}
	loop.cleanDanglingOnStartup()
	if got := tickStatusOf(t, db, tickID); got != "timeout" {
		t.Fatalf("tick status after write path recovered = %q, want timeout", got)
	}
	var reason string
	if err := db.QueryRow(`SELECT COALESCE(reason_code, '') FROM ticks WHERE id = ?`, tickID).Scan(&reason); err != nil {
		t.Fatalf("read reason_code: %v", err)
	}
	if reason != "unknown:adopted_terminal_lost" {
		t.Fatalf("recovered adopted reap reason_code = %q, want unknown:adopted_terminal_lost", reason)
	}
	if alerts := adoptedAlertRows(t, db, tickID); len(alerts) != 1 {
		t.Fatalf("alerts after recovery = %d, want still 1 (throttled)", len(alerts))
	}
}

// TestSCHEDGAP16985_CompletedRowNeverRewritten pins the fail-closed guard: a
// row that reached a real terminal state is never rewritten by the adopted
// reap path, and no alert is owed for a tick that DID reach durable terminal
// state.
func TestSCHEDGAP16985_CompletedRowNeverRewritten(t *testing.T) {
	db := newTestDB(t)
	const project = "schedgap16985-done"
	const tickID = "schedgap16985-done-tick"
	loop := NewLoop(db, time.Minute, time.Hour, 10, 100, 2)
	adoptedAt := adoptOneLiveGatewayTick(t, db, loop, project, tickID)

	// The adopted tick completes normally before any reap selects it.
	if _, err := db.Exec(
		`UPDATE ticks SET status='completed', outcome='committed', completed_at=? WHERE id=?`,
		time.Now().UTC().Format(time.RFC3339), tickID); err != nil {
		t.Fatalf("complete adopted tick: %v", err)
	}

	if got := loop.reapAdoptedTick(context.Background(), tickID, project, adoptedAt, "TEST"); got {
		t.Fatal("reapAdoptedTick claimed a terminal write on an already-completed row")
	}
	if got := tickStatusOf(t, db, tickID); got != "completed" {
		t.Fatalf("completed row status = %q, want completed (never rewritten)", got)
	}
	if outcome := tickOutcomeOf(t, db, tickID); !outcome.Valid || outcome.String != "committed" {
		t.Fatalf("completed row outcome = %v, want committed (never rewritten)", outcome)
	}
	if alerts := adoptedAlertRows(t, db, tickID); len(alerts) != 0 {
		t.Fatalf("completed row drew %d adopted-terminal-lost alerts, want 0", len(alerts))
	}
}

// TestSCHEDGAP16985_AdoptionStampIsIdempotent: a repeated startup
// reconciliation must not move the original adoption timestamp.
func TestSCHEDGAP16985_AdoptionStampIsIdempotent(t *testing.T) {
	db := newTestDB(t)
	const project = "schedgap16985-idem"
	const tickID = "schedgap16985-idem-tick"
	loop := NewLoop(db, time.Minute, time.Hour, 10, 100, 2)
	adoptedAt := adoptOneLiveGatewayTick(t, db, loop, project, tickID)

	// A fresh Loop over the same DB sees the slot as free (new in-memory
	// pool) and re-adopts the still-live row; the stamp must not move.
	loop2 := NewLoop(db, time.Minute, time.Hour, 10, 100, 2)
	if got := loop2.adoptLiveGatewayTicksAtStartup(); got != 1 {
		t.Fatalf("second-process adoption = %d projects, want 1", got)
	}
	if got := adoptedAtOf(t, db, tickID); got != adoptedAt {
		t.Fatalf("adopted_at moved on re-adoption: %q -> %q", adoptedAt, got)
	}
}
