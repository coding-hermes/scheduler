package database

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"strings"
)

// SCHED-GAP-17007 M2 — the event-driven admission watermark store.
//
// A lane that declares projects.event_source consumes an event stream (today:
// the federation ingest, keyed by the publishing scheduler id) instead of
// polling its board. Three columns carry the whole mechanism (migration 95):
//
//	event_source         the stream key; '' = not event-driven.
//	event_watermark      the stream's CURRENT head, as last observed by the
//	                     ingest path (BumpProjectEventWatermark).
//	event_watermark_seen the head as it stood at the lane's last dispatch,
//	                     stamped by the scheduler's spawn path; NULL = never
//	                     dispatched (no baseline — the first tick runs).
//
// The scheduler skips such a lane pre-row exactly when seen is not NULL and
// equals the current head: the stream has produced nothing since the last
// spawn, so a tick would only rediscover that. Nothing here interprets the
// watermark's CONTENT — it is an opaque cursor whose only meaningful
// property is (in)equality with the baseline.

// SetProjectEventSource wires (or unwires, with source="") a lane to an event
// stream. Configuring or clearing the source resets both watermark columns:
// a freshly wired lane must start with no baseline (event_watermark_seen
// NULL = "never dispatched under this source"), so its first tick runs and
// stamps its own baseline rather than inheriting one from a previous source.
func SetProjectEventSource(ctx context.Context, db *sql.DB, project, source string) error {
	if db == nil {
		return fmt.Errorf("set project event source: nil db")
	}
	if strings.TrimSpace(project) == "" {
		return fmt.Errorf("set project event source: project required")
	}
	var q string
	var args []any
	if strings.TrimSpace(source) == "" {
		q = `UPDATE projects SET event_source = '', event_watermark = '', event_watermark_seen = NULL WHERE name = ?`
		args = []any{project}
	} else {
		q = `UPDATE projects SET event_source = ?, event_watermark = '', event_watermark_seen = NULL WHERE name = ?`
		args = []any{source, project}
	}
	res, err := db.ExecContext(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("set event source for %q: %w", project, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("set event source: project %q not found", project)
	}
	return nil
}

// BumpProjectEventWatermark moves the current head of every lane consuming
// source to watermark. Called by the ingest path (IngestRemoteEvent, both the
// live and the replay legs) once a NEW event row is stored, so "the stream
// produced something" is observable at admission without any extra read:
// the bump itself IS the signal the admission gate compares against the
// spawn-time baseline. Best-effort by contract: a failed bump is logged and
// returned, but never fails the ingest that produced the event.
func BumpProjectEventWatermark(ctx context.Context, db *sql.DB, source, watermark string) error {
	if db == nil {
		return fmt.Errorf("bump event watermark: nil db")
	}
	if strings.TrimSpace(source) == "" {
		return fmt.Errorf("bump event watermark: source required")
	}
	q := `UPDATE projects SET event_watermark = ?
	       WHERE COALESCE(event_source, '') = ? AND COALESCE(event_source, '') != ''`
	if _, err := db.ExecContext(ctx, q, watermark, source); err != nil {
		err = fmt.Errorf("bump event watermark for source %q: %w", source, err)
		log.Printf("EVENT-WATERMARK: %v", err)
		return err
	}
	return nil
}
