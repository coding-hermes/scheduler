package scheduler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// SCHED-GAP-17038 acceptance: a tick whose gateway session DELIVERED output
// (streamed at least one real SSE event) before a transient failure must
// never be respawned when the bounded SCHED-GAP-080 retry loop exhausts.
//
// The defect: the retry loop (spawn.go, "GATEWAY RETRY" emit site) gives up
// after max attempts without consulting or recording any delivered-state —
// the exhaustion outcome (deferred blip / dropped 5xx) carries no trace that
// the session already produced output, and nothing prevents a later spawn
// attempt for the same tick id from re-running a session that delivered.
//
// Arms here:
//
//	TestSCHEDGAP17038_DeliveredRetryExhaustionRecordsDeliveredOnceAndRefusesRespawn —
//	    the board's ARM 2 verbatim: first POST 502, second POST streams a
//	    first byte then dies mid-stream (delivered), third POST 502 → retry
//	    budget exhausted. The drop error must record delivered-once (this is
//	    the text slot_pool persists into ticks.error) and a subsequent Spawn
//	    for the same tick id must be refused.
//	TestSCHEDGAP17038_DeliveredBlipExhaustionDefersWithDeliveredOnceMarker —
//	    the SCHED-GAP-203 deferral arm: the exhaustion error is a blip, so
//	    Wait() yields TickDeferred; the deferral reason (the row's error
//	    text) must carry the delivered-once marker, and the respawn must be
//	    refused too.
//	TestSCHEDGAP17038_NeverDeliveredExhaustionStaysRespawnable — negative
//	    control: a never-delivered exhaustion (no SSE events ever observed)
//	    records no marker and arms no respawn guard. SCHED-GAP-080 behavior
//	    for never-delivered ticks is unchanged.
//
// RED proof (parent HEAD): the first two tests fail — the exhaustion error
// carries no delivered-once marker and the same-tick-id respawn POSTs again;
// the negative control passes before and after (the guard must not over-arm).

// schedGap17038GatewayHandler serves the scripted gateway sequence:
// request 1 → HTTP 502; request 2 → an SSE stream that emits ONE real event
// (the delivered first byte) and then ends without a terminal event
// (transient mid-stream drop, exactly the schedGap203BSSEHandler shape);
// every later request → HTTP 502 (exhausts the retry budget).
func schedGap17038GatewayHandler(requests *int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch n := atomic.AddInt32(requests, 1); n {
		case 2:
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("X-Hermes-Session-Id", "sess-17038-delivered")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, "event: response.created\ndata: {\"type\":\"response.created\"}\n\n")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			// Return without response.completed/response.failed: the stream
			// ends mid-run — the reader classifies it ErrGatewayTransient.
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]string{"type": "server_error", "message": "bad gateway"},
			})
		}
	}
}

// TestSCHEDGAP17038_DeliveredRetryExhaustionRecordsDeliveredOnceAndRefusesRespawn
// is the board's ARM 2: 502 → delivered (1 SSE event, mid-stream EOF) → 502
// with retries=2 → exhausted. The exhaustion error must record
// delivered-once, and a subsequent Spawn for the same tick id must be
// refused without another gateway POST.
func TestSCHEDGAP17038_DeliveredRetryExhaustionRecordsDeliveredOnceAndRefusesRespawn(t *testing.T) {
	db := newTestDB(t)
	const (
		projectName = "gap17038-drop"
		tickID      = "gap17038-drop-2026-11-29-10-00-01"
	)
	mustCreateProjectINFRA012(t, db, projectName)
	insertRunningTick(t, db, tickID, projectName, 0)

	var requests int32
	srv := httptest.NewServer(schedGap17038GatewayHandler(&requests))
	t.Cleanup(srv.Close)

	spawner := NewSpawner(db, 4)
	spawner.SetGatewayClient(NewGatewayClient(srv.URL, "«redacted:sk-…»", 5*time.Second))
	spawner.SetNoExecFallback(true)
	spawner.timeout = 30 * time.Second                 // tick wall stays alive
	spawner.SetGatewayResponseTimeout(2 * time.Second) // arms the supervised SSE POST
	spawner.SetGatewayTransientRetries(2)              // POSTs: 502, delivered-then-EOF, 502

	_, err := spawner.Spawn(PackedProject{Name: projectName, Workdir: t.TempDir()}, tickID)
	if err == nil {
		t.Fatal("Spawn returned nil error — a retry-exhausted 502 must fail/drop the tick (GAP-080 safety net unchanged)")
	}
	if got := atomic.LoadInt32(&requests); got != 3 {
		t.Errorf("gateway POST count = %d, want 3 (1 initial + 2 retries — the budget must stay bounded)", got)
	}
	// The drop error is the text slot_pool persists into ticks.error, so it
	// must carry the delivered-once fact: the session already produced output.
	if !strings.Contains(err.Error(), "delivered-once") {
		t.Errorf("exhaustion error records no delivered-once marker: %q — a session that streamed output before its retries exhausted must record the fact (SCHED-GAP-17038)", err.Error())
	}
	if !strings.Contains(err.Error(), "HTTP 502") {
		t.Errorf("exhaustion error lost the gateway classification: %q — want the drop text (\"gateway HTTP 502 …\") unchanged apart from the marker", err.Error())
	}

	// A subsequent spawn attempt for the SAME tick id must be refused (or a
	// recorded no-op) — never a fresh session that re-runs delivered work.
	before := atomic.LoadInt32(&requests)
	_, respawnErr := spawner.Spawn(PackedProject{Name: projectName, Workdir: t.TempDir()}, tickID)
	after := atomic.LoadInt32(&requests)
	if respawnErr == nil {
		t.Fatal("respawn of a delivered tick returned nil error — the same tick id must be refused after delivery (SCHED-GAP-17038)")
	}
	if !strings.Contains(respawnErr.Error(), "delivered") {
		t.Errorf("respawn error names no delivered state: %q — the refusal must say WHY (session already streamed output)", respawnErr.Error())
	}
	if after != before {
		t.Errorf("refused respawn made %d gateway POST(s) — a refused respawn must not reach the gateway at all", after-before)
	}
}

// TestSCHEDGAP17038_DeliveredBlipExhaustionDefersWithDeliveredOnceMarker: the
// same delivered-then-exhausted shape whose FINAL error is a blip lands on
// the SCHED-GAP-203 deferral; the deferral reason (the row's error text via
// Wait()) must carry the delivered-once marker and the respawn must be
// refused.
func TestSCHEDGAP17038_DeliveredBlipExhaustionDefersWithDeliveredOnceMarker(t *testing.T) {
	db := newTestDB(t)
	const (
		projectName = "gap17038-blip"
		tickID      = "gap17038-blip-2026-11-29-10-00-02"
	)
	mustCreateProjectINFRA012(t, db, projectName)
	insertRunningTick(t, db, tickID, projectName, 0)

	var requests int32
	srv := httptest.NewServer(schedGap17038GatewayHandler(&requests))
	t.Cleanup(srv.Close)

	spawner := NewSpawner(db, 4)
	spawner.SetGatewayClient(NewGatewayClient(srv.URL, "«redacted:sk-…»", 5*time.Second))
	spawner.SetNoExecFallback(true)
	spawner.timeout = 30 * time.Second
	spawner.SetGatewayResponseTimeout(2 * time.Second)
	spawner.SetGatewayTransientRetries(1) // POSTs: 502, delivered-then-EOF → exhausted on the blip

	tick, err := spawner.Spawn(PackedProject{Name: projectName, Workdir: t.TempDir()}, tickID)
	if err != nil {
		t.Fatalf("Spawn returned an error (%v) — a blip exhaustion must DEFER (SCHED-GAP-203), not drop", err)
	}
	if tick == nil {
		t.Fatal("Spawn returned a nil tick on a blip exhaustion")
	}
	if got := atomic.LoadInt32(&requests); got != 2 {
		t.Errorf("gateway POST count = %d, want 2 (1 initial + 1 retry)", got)
	}
	outcome := tick.Wait()
	if outcome.Status != TickDeferred {
		t.Errorf("Wait() status = %s, want %s — the exhaustion error (mid-stream SSE drop) is a blip; the deferral must be unchanged", outcome.Status, TickDeferred)
	}
	if !strings.Contains(outcome.Error, "sse stream ended without a terminal event") {
		t.Errorf("deferral reason lost the reader's transient text: %q", outcome.Error)
	}
	if !strings.Contains(outcome.Error, "delivered-once") {
		t.Errorf("deferral reason records no delivered-once marker: %q — the session streamed output before the blip exhausted its retries (SCHED-GAP-17038)", outcome.Error)
	}

	before := atomic.LoadInt32(&requests)
	_, respawnErr := spawner.Spawn(PackedProject{Name: projectName, Workdir: t.TempDir()}, tickID)
	after := atomic.LoadInt32(&requests)
	if respawnErr == nil || !strings.Contains(respawnErr.Error(), "delivered") {
		t.Errorf("respawn of a delivered tick not refused (err=%v) — the same tick id must be refused after delivery (SCHED-GAP-17038)", respawnErr)
	}
	if after != before {
		t.Errorf("refused respawn made %d gateway POST(s) — a refused respawn must not reach the gateway", after-before)
	}
}

// TestSCHEDGAP17038_NeverDeliveredExhaustionStaysRespawnable is the negative
// control: a persistent-502 exhaustion that NEVER streamed an event records
// no delivered-once marker and arms no respawn guard — SCHED-GAP-080's
// never-delivered contract is byte-identical, and a same-tick-id respawn
// attempt runs (and fails) again instead of being refused.
func TestSCHEDGAP17038_NeverDeliveredExhaustionStaysRespawnable(t *testing.T) {
	db := newTestDB(t)
	const (
		projectName = "gap17038-never"
		tickID      = "gap17038-never-2026-11-29-10-00-03"
	)
	mustCreateProjectINFRA012(t, db, projectName)
	insertRunningTick(t, db, tickID, projectName, 0)

	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]string{"type": "server_error", "message": "bad gateway"},
		})
	}))
	t.Cleanup(srv.Close)

	spawner := NewSpawner(db, 4)
	spawner.SetGatewayClient(NewGatewayClient(srv.URL, "«redacted:sk-…»", 5*time.Second))
	spawner.SetNoExecFallback(true)
	spawner.timeout = 30 * time.Second
	spawner.SetGatewayResponseTimeout(2 * time.Second)
	spawner.SetGatewayTransientRetries(1) // POSTs: 502, 502 → exhausted, never delivered

	_, err := spawner.Spawn(PackedProject{Name: projectName, Workdir: t.TempDir()}, tickID)
	if err == nil {
		t.Fatal("Spawn returned nil error — a persistent 502 must drop the tick")
	}
	if strings.Contains(err.Error(), "delivered-once") {
		t.Errorf("never-delivered exhaustion carries a delivered-once marker: %q — the guard must not over-arm (SCHED-GAP-17038 scope is DELIVERED ticks)", err.Error())
	}

	// No delivery was ever observed, so a same-tick-id respawn attempt is
	// NOT refused: it runs again and fails again with the plain drop.
	_, respawnErr := spawner.Spawn(PackedProject{Name: projectName, Workdir: t.TempDir()}, tickID)
	if respawnErr == nil {
		t.Fatal("respawn of a never-delivered tick returned nil error — it must run (and fail) again like the first attempt")
	}
	if strings.Contains(respawnErr.Error(), "respawn refused") {
		t.Errorf("never-delivered respawn was refused: %q — the guard armed without any delivery (over-arm defect)", respawnErr.Error())
	}
	if got := atomic.LoadInt32(&requests); got != 4 {
		t.Errorf("gateway POST count = %d, want 4 (2 per spawn attempt — both ran)", got)
	}
}
