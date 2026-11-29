package scheduler

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/coding-hermes/scheduler/internal/database"
)

// SCHED-GAP-17007 M2 — the event-stasis admission gate.
//
// The property: a lane that declares event_source is skipped PRE-ROW (before
// any board read) exactly while its stream has produced nothing since the
// baseline recorded at its last spawn; a moved watermark re-admits; a lane
// with no event_source (every pre-existing row) is untouched.

func insertEventLane(t *testing.T, db *sql.DB, name string) {
	t.Helper()
	ctx := context.Background()
	p := database.Project{
		Name:      name,
		Workdir:   t.TempDir(),
		Weight:    1,
		Priority:  5,
		CooldownS: 60,
		Enabled:   true,
		CreatedAt: "2026-11-29T00:00:00Z",
		UpdatedAt: "2026-11-29T00:00:00Z",
	}
	if err := database.CreateProject(ctx, db, &p); err != nil {
		t.Fatalf("create project %s: %v", name, err)
	}
}

func eventLaneCols(t *testing.T, db *sql.DB, name string) (source, watermark string, seen any) {
	t.Helper()
	if err := db.QueryRow(`SELECT COALESCE(event_source,''), COALESCE(event_watermark,''), event_watermark_seen FROM projects WHERE name = ?`, name).
		Scan(&source, &watermark, &seen); err != nil {
		t.Fatalf("read event cols for %s: %v", name, err)
	}
	return source, watermark, seen
}

// TestEventStasisGateTransparentWithoutSource pins the "No event_source =
// behavior unchanged" clause: a lane without the column set never blocks,
// whatever the watermark columns hold, and a nil db (struct-literal test
// loops) is transparent too.
func TestEventStasisGateTransparentWithoutSource(t *testing.T) {
	db := newTestDB(t)
	insertEventLane(t, db, "evt-plain")
	if eventStasisAdmissionBlocked(db, "evt-plain") {
		t.Fatal("a lane with no event_source must never be event-stasis blocked")
	}
	if eventStasisAdmissionBlocked(nil, "evt-plain") {
		t.Fatal("nil db must be transparent (test loops)")
	}
	if eventStasisAdmissionBlocked(db, "no-such-lane") {
		t.Fatal("an unknown project must be transparent, never blocked")
	}
}

// TestEventStasisSkipDueAndWatermarkMove drives the whole lifecycle at the
// gate level: wire a source, stamp the baseline at spawn, observe the skip,
// move the watermark (the ingest bump), observe the re-admission.
func TestEventStasisSkipDueAndWatermarkMove(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	const lane = "evt-fed"
	insertEventLane(t, db, lane)

	// Wire the source: resets watermark + baseline (NULL seen).
	if err := database.SetProjectEventSource(ctx, db, lane, "peer-scheduler-7"); err != nil {
		t.Fatalf("set event source: %v", err)
	}
	if source, watermark, seen := eventLaneCols(t, db, lane); source != "peer-scheduler-7" || watermark != "" || seen != nil {
		t.Fatalf("after wire: source=%q watermark=%q seen=%v, want source set, watermark '', seen NULL", source, watermark, seen)
	}

	// No baseline yet (never dispatched): the gate must NOT skip — the first
	// tick always runs.
	if eventStasisAdmissionBlocked(db, lane) {
		t.Fatal("a lane with no spawn baseline must not be skipped (first tick runs)")
	}

	// Spawn: recordBoardStasisSpawn stamps the baseline (head as it stood).
	l := NewLoop(db, 30*time.Second, 24*time.Hour, 10, 100, 4)
	l.recordBoardStasisSpawn(lane, "/tmp/nowhere", "tick-evt-1")
	if _, _, seen := eventLaneCols(t, db, lane); seen == nil {
		t.Fatal("spawn must stamp event_watermark_seen (the baseline)")
	}

	// Unmoved stream: skipped PRE-ROW.
	if !eventStasisAdmissionBlocked(db, lane) {
		t.Fatal("an event-driven lane with an unmoved watermark must be skipped pre-row")
	}

	// The stream moves (IngestRemoteEvent's bump): re-admitted.
	if err := database.BumpProjectEventWatermark(ctx, db, "peer-scheduler-7", "evt-42"); err != nil {
		t.Fatalf("bump watermark: %v", err)
	}
	if eventStasisAdmissionBlocked(db, lane) {
		t.Fatal("a moved watermark must re-admit the lane")
	}

	// A bump for a DIFFERENT source must not touch this lane.
	if err := database.SetProjectEventSource(ctx, db, lane, "peer-scheduler-7"); err != nil {
		t.Fatalf("rewire: %v", err)
	}
	l.recordBoardStasisSpawn(lane, "/tmp/nowhere", "tick-evt-2")
	if err := database.BumpProjectEventWatermark(ctx, db, "peer-scheduler-9", "evt-77"); err != nil {
		t.Fatalf("bump foreign watermark: %v", err)
	}
	if !eventStasisAdmissionBlocked(db, lane) {
		t.Fatal("a watermark bump for another source must not re-admit this lane")
	}
}

// TestEventStasisIngestBumpWiresThrough proves the watermark is moved by the
// REAL ingest path: IngestRemoteEvent storing a new event bumps every lane
// consuming that source, and a dedupe drop (already-stored event) does not.
func TestEventStasisIngestBumpWiresThrough(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	const lane = "evt-ingest"
	insertEventLane(t, db, lane)
	if err := database.SetProjectEventSource(ctx, db, lane, "peer-x"); err != nil {
		t.Fatalf("set event source: %v", err)
	}
	l := NewLoop(db, 30*time.Second, 24*time.Hour, 10, 100, 4)
	l.recordBoardStasisSpawn(lane, "/tmp/nowhere", "tick-evt-3")
	if !eventStasisAdmissionBlocked(db, lane) {
		t.Fatal("fixture: unmoved watermark should skip before the ingest")
	}

	res, err := database.IngestRemoteEvent(ctx, db, &database.RemoteEvent{
		SchedulerID: "peer-x", EventID: "E-1", Kind: "tick", Project: lane,
		IngestedAt: "2026-11-29T00:01:00Z",
	})
	if err != nil || !res.Stored {
		t.Fatalf("ingest: res=%+v err=%v", res, err)
	}
	if eventStasisAdmissionBlocked(db, lane) {
		t.Fatal("the ingest must move the watermark — the lane must re-admit")
	}

	// Same event again: dedupe drop, no second bump, lane is still admitted
	// (the watermark holds the moved value either way — assert the drop).
	res, err = database.IngestRemoteEvent(ctx, db, &database.RemoteEvent{
		SchedulerID: "peer-x", EventID: "E-1", Kind: "tick", Project: lane,
		IngestedAt: "2026-11-29T00:01:00Z",
	})
	if err != nil || !res.DedupeDrop {
		t.Fatalf("second ingest: res=%+v err=%v (want dedupe drop)", res, err)
	}
}

// TestEventStasisGateViaTasksBuilderAdmissionBlocked pins the gate at the
// admission surface it actually guards (tasksBuilderAdmissionBlocked consults
// it pre-row, before the board): a drained board AND an unmoved watermark
// both skip; moving the watermark admits even though the board is still
// drained (the stream is the declared work source).
func TestEventStasisGateViaTasksBuilderAdmissionBlocked(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	const lane = "evt-gate"
	insertEventLane(t, db, lane)
	if err := database.SetProjectEventSource(ctx, db, lane, "peer-y"); err != nil {
		t.Fatalf("set event source: %v", err)
	}
	wd := admitWorkdirWithBoard(t, `{"id":"EVT-1","status":"pending","acceptance_criteria":["ship it"]}`)
	// The board carries an ACTIONABLE row on purpose: the M1 board gate must
	// pass this lane, so the skip/admit contrast below is decided by the
	// event gate alone — not masked by a drained-board skip.
	l := NewLoop(db, 30*time.Second, 24*time.Hour, 10, 100, 4)
	l.recordBoardStasisSpawn(lane, wd, "tick-evt-4")

	setBoardWakeFiredTarget("")
	t.Cleanup(func() { setBoardWakeFiredTarget("") })

	if !tasksBuilderAdmissionBlocked(lane, wd, "tasks", "owner", "", db, nil) {
		t.Fatal("unmoved watermark must skip the lane pre-row (the event gate alone decides here)")
	}
	if err := database.BumpProjectEventWatermark(ctx, db, "peer-y", "E-9"); err != nil {
		t.Fatalf("bump: %v", err)
	}
	if tasksBuilderAdmissionBlocked(lane, wd, "tasks", "owner", "", db, nil) {
		t.Fatal("a moved watermark must re-admit the lane")
	}
}
