package scheduler

import (
	"context"
	"database/sql"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// SCHED-GAP-17007 M2 — the event-stasis admission gate.
//
// A lane that declares projects.event_source is EVENT-DRIVEN: its work
// arrives on a stream (the federation ingest keyed by the publishing
// scheduler id), not by board polling. When that stream has produced nothing
// since the lane's last spawn, dispatching a tick would burn a full session
// to rediscover "no new events" — the same waste class the tasks-mode cheap
// skip (SCHED-GAP-1656 / this row's M1) closes for drained boards, one level
// up: here the lane may even hold rows, but the operator has declared the
// stream, not the board, to be its work source.
//
// THE SIGNAL. Two columns per lane (migration 95):
//
//	event_watermark       the stream's current head, moved by the ingest
//	                      path (database.IngestRemoteEvent →
//	                      database.BumpProjectEventWatermark) every time a
//	                      NEW event row lands for that source.
//	event_watermark_seen  the head as it stood when the lane's last tick was
//	                      dispatched, stamped at spawn time
//	                      (stampEventWatermarkSeen, funneled through the same
//	                      recorder the board-stasis baseline uses so every
//	                      entry point covers it). NULL = never dispatched.
//
// The gate skips the lane PRE-ROW — before any board read — exactly when a
// baseline exists and still equals the current head. Unmoved watermark means
// the stream is quiet; moving the watermark (a new event) re-admits on the
// next pass.
//
// TRANSPARENCY (fail-open, the same doctrine as every gate in this file
// family): no event_source, a nil db, an unreadable row, or a NULL baseline
// all read as NOT blocked. An evidence gap must never starve a lane, and a
// lane that has never been dispatched has no baseline to compare against, so
// its first tick always runs and stamps one.

var (
	eventStasisCount atomic.Int64
	eventStasisMu    sync.Mutex
	eventStasisSeen  = map[string]string{}

	// eventStasisStampTimeout bounds the one-statement baseline write on the
	// spawn path — the same 2s class the dry-run throttle and noop_guard use
	// for their best-effort stamps; a slow DB must not stall a spawn.
	eventStasisStampTimeout = 2 * time.Second
)

// EventStasisSkipCount returns the process-lifetime count of event-stasis
// skips (the /api/v1/status counterpart of the ADMISSION-EVENT-STASIS line).
func EventStasisSkipCount() int64 { return eventStasisCount.Load() }

// eventStasisVerdict is the per-lane event-gate answer, computed once and
// handed to the admission gate. The split exists because of the
// PERF-001-R3 single-connection rule: every SQLite statement serializes
// through one connection, so a query issued while a rows cursor is open
// deadlocks the eval (measured: the first version of this gate queried
// per lane inside countEligibleProjects' cursor and hung the whole
// scheduler suite for its full 10-minute budget). Cursor-owning callers
// bulk-load the verdicts BEFORE opening their cursor (the
// loadHostFailureLanes pattern); everyone else may load live.
type eventStasisVerdict struct {
	driven    bool   // the lane declares projects.event_source
	blocked   bool   // the watermark is unmoved since the last spawn
	source    string // observability: the ADMISSION-EVENT-STASIS line
	watermark string
}

// loadEventStasisVerdicts bulk-loads verdicts for every ENABLED event-driven
// lane. ONE statement, no cursor held by the caller when it runs.
func loadEventStasisVerdicts(db *sql.DB) map[string]eventStasisVerdict {
	if db == nil {
		return nil
	}
	const q = `
SELECT name, COALESCE(event_watermark, ''),
       CASE WHEN event_watermark_seen IS NULL THEN 0 ELSE 1 END,
       CASE WHEN event_watermark_seen IS NOT NULL
             AND event_watermark_seen = COALESCE(event_watermark, '') THEN 1 ELSE 0 END
  FROM projects
 WHERE enabled = 1 AND COALESCE(event_source, '') != ''`
	rows, err := db.Query(q)
	if err != nil {
		log.Printf("EVENT-STASIS: bulk verdict read failed (%v) — gate transparent this pass", err)
		return nil
	}
	defer rows.Close()
	out := map[string]eventStasisVerdict{}
	for rows.Next() {
		var name, watermark string
		var seen, unmoved bool
		if err := rows.Scan(&name, &watermark, &seen, &unmoved); err != nil {
			continue
		}
		out[name] = eventStasisVerdict{driven: true, blocked: seen && unmoved, watermark: watermark}
	}
	return out
}

// loadEventStasisVerdict loads ONE lane's verdict live. Only for callers
// that hold no rows cursor (the packers iterate preloaded candidate
// slices); cursor-owning callers must use loadEventStasisVerdicts.
func loadEventStasisVerdict(db *sql.DB, project string) eventStasisVerdict {
	var v eventStasisVerdict
	if db == nil || strings.TrimSpace(project) == "" {
		return v
	}
	var source, watermark string
	var seen sql.NullString
	err := db.QueryRow(`
SELECT COALESCE(event_source, ''), COALESCE(event_watermark, ''), event_watermark_seen
  FROM projects WHERE name = ?`, project).Scan(&source, &watermark, &seen)
	if err != nil {
		if err != sql.ErrNoRows {
			log.Printf("EVENT-STASIS: %s project row unreadable (%v) — gate transparent", project, err)
		}
		return v
	}
	v.driven = strings.TrimSpace(source) != ""
	v.source, v.watermark = source, watermark
	v.blocked = v.driven && seen.Valid && watermark == seen.String
	return v
}

// eventStasisAdmissionBlocked reports whether the lane is event-driven and
// its watermark is unmoved since the baseline recorded at its last spawn.
// db may be nil (struct-literal test loops): the gate is transparent there.
func eventStasisAdmissionBlocked(db *sql.DB, project string) bool {
	v := loadEventStasisVerdict(db, project)
	if !v.driven {
		return false
	}
	if !v.blocked {
		return false // the stream moved since the last spawn: work may exist
	}
	noteEventStasisSkip(project, v.source, v.watermark)
	return true
}

// noteEventStasisSkip logs the grep-stable skip line once per watermark
// state per lane (the evaluation pass runs every ~30s; a lane with an
// unmoved watermark must not spam the log) and advances the status counter.
func noteEventStasisSkip(project, source, watermark string) {
	eventStasisMu.Lock()
	if eventStasisSeen[project] == watermark {
		eventStasisMu.Unlock()
		return
	}
	eventStasisSeen[project] = watermark
	eventStasisMu.Unlock()
	eventStasisCount.Add(1)
	log.Printf("ADMISSION-EVENT-STASIS: project=%s source=%s watermark=%s — no events since the baseline recorded at the last spawn; skipped pre-row (SCHED-GAP-17007 M2)",
		project, source, watermark)
}

// stampEventWatermarkSeen records the stream head at dispatch time — the
// baseline the next pass compares against. Called from the loop's spawn
// recorder so every entry point (evaluate's sim path, evaluate's slot-pool
// path, SpawnNow) stamps it exactly once per fired tick. Best-effort: a
// failed stamp is logged and never fails the spawn; the worst case is a
// stale baseline that admits one extra tick after the next event.
func stampEventWatermarkSeen(db *sql.DB, project string) {
	if db == nil || strings.TrimSpace(project) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), eventStasisStampTimeout)
	defer cancel()
	q := `UPDATE projects SET event_watermark_seen = event_watermark
	       WHERE name = ? AND COALESCE(event_source, '') != ''`
	if _, err := db.ExecContext(ctx, q, project); err != nil {
		log.Printf("EVENT-STASIS: %s baseline stamp failed: %v", project, err)
	}
}
