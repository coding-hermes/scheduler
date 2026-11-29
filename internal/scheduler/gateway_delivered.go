package scheduler

import (
	"fmt"
	"sync"
	"time"
)

// SCHED-GAP-17038 — delivered-once state for gateway ticks.
//
// The P1: a tick whose gateway session already DELIVERED output (streamed at
// least one real SSE event — a delta, a tool item, any non-keepalive event)
// before a transient failure must never be re-run under the same tick id once
// the bounded SCHED-GAP-080 retry loop exhausts. The retry loop re-POSTs the
// SAME session key (the gateway re-attaches the session and the agent
// resumes), so while the loop is live a retry is a continuation — but once
// the budget is exhausted the tick books its terminal outcome (a SCHED-GAP-203
// deferral for a blip, a drop for a 5xx/429) and any later spawn attempt for
// that tick id would start the work over as if nothing had streamed.
//
// Two obligations, both owned by the spawn path in spawn.go:
//
//  1. RECORD — the exhaustion outcome's error text (the text slot_pool /
//     lifecycle.Complete persist into ticks.error) carries the delivered-once
//     marker deliveredOnceMark, so the row states that the session produced
//     output before it died. gateway_trace already carries the raw per-attempt
//     event counts; the marker is the tick-level statement.
//
//  2. REFUSE — Spawner.Spawn consults this registry at entry and refuses a
//     spawn attempt whose tick id already delivered, so a duplicate dispatch
//     (today nonexistent — every current caller mints fresh ids — but any
//     future/manual/repair path) cannot double-run delivered work. The
//     refusal is an error naming the delivered state; it never consumes a
//     slot, a cooldown or a failure counter.
//
// Scope: the registry is per-process (Spawner lifetime). The durable audit
// is the tick row's delivered-once marker from obligation 1, which survives
// restarts; the entry guard is the in-process backstop that keeps a delivered
// tick from being re-dispatched within the daemon's lifetime. The registry
// only ever arms on the exhaustion outcomes — a tick that delivered and then
// RECOVERED inside the retry loop completes normally (GAP-080 unchanged) and
// is never marked, and a never-delivered exhaustion arms nothing.

// deliveredTickRecord is one tick's observed delivery.
type deliveredTickRecord struct {
	// Events is the count of real SSE events the session streamed before the
	// transient failure exhausted its retries (the merged GatewayPOSTTrace
	// total: deltas, tool items, any non-keepalive event).
	Events int
	// At is when the delivered-once state was recorded (informational).
	At time.Time
}

// deliveredTickRegistry is the Spawner-level set of tick ids that already
// delivered gateway output on an exhausted retry sequence. Safe for
// concurrent spawns; lazily initialized.
type deliveredTickRegistry struct {
	mu      sync.Mutex
	entries map[string]deliveredTickRecord
}

// mark records that tickID's gateway session streamed events output events
// before its transient retries exhausted. `at` is supplied by the caller from
// its own clock seam — the registry never reads the stdlib clock directly
// (internal/clock's stdlib guard enforces exactly that discipline).
func (r *deliveredTickRegistry) mark(tickID string, events int, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.entries == nil {
		r.entries = make(map[string]deliveredTickRecord)
	}
	r.entries[tickID] = deliveredTickRecord{Events: events, At: at}
}

// get reports whether tickID already delivered, with its record.
func (r *deliveredTickRegistry) get(tickID string) (deliveredTickRecord, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.entries[tickID]
	return rec, ok
}

// GatewayDeliveredSentinel is the stable token carried by every delivered-once
// surface (the exhaustion error text and the respawn refusal), so a grep on
// ticks.error or scheduler.log finds every tick this row closed.
const GatewayDeliveredSentinel = "delivered-once"

// deliveredOnceMark renders the delivered-once fact for a tick-error text.
// Appended to the exhaustion outcome's error (the deferral reason or the
// drop error) — the exact string slot_pool persists into ticks.error — so the
// row itself states that the session already produced output.
func deliveredOnceMark(events int) string {
	return fmt.Sprintf("[%s: gateway session streamed %d event(s) before the transient failure exhausted its retries — never respawn this tick id (SCHED-GAP-17038)]",
		GatewayDeliveredSentinel, events)
}
