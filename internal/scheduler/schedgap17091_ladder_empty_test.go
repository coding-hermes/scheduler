package scheduler

// SCHED-GAP-17091 — the 2026-11-30 no-hops circuit storm: a ROUTING outcome
// must never open a circuit pair.
//
// Storm facts (proof: .coding-hermes/board/proofs/
// sched-gap-17091-nohops-circuit-storm/README.md): under host saturation the
// gateway answered every POST with 503 no-hops — an empty-ladder ROUTING
// verdict the chain walk itself produced — and the scheduler opened 102
// circuit pairs (47 carrying the storm reason, class api_down, cooldown
// 1800s, 139 failed ticks) because recordCircuitFailure fired on EVERY
// gateway error except 429, body-blind.
//
// This file is the row's RED-proof and its permanent regression contract:
//
//   - RED-PROOF direction 1: the storm shape (no-hops) opens ZERO pairs at
//     BOTH write sites — the terminal gateway-error path and the
//     failed-session path — and instead emits exactly one ladder-empty
//     structured log line plus one HIGH event (tick id, project, provider,
//     model, refusal body). The failure telemetry keeps recording the tick;
//     only the circuit write is refused.
//
//   - RED-PROOF direction 2: gateway-internal shapes (the drain 503 and an
//     OOM-kill induced mass-failure) open ZERO pairs the same way — gateway
//     state is never provider-health evidence.
//
//   - PRESERVED EVIDENCE (the control): a REAL provider failure — a same-pair
//     timeout — still opens exactly ONE pair, exactly as TASK-ROUTER-002
//     shipped it. The 401/403 and plain-503 charge paths are pinned by the
//     existing router002/16974 circuit tests, which must stay green unchanged.
//
// The fixture bodies are the real gateway shapes: authErrorDetail renders the
// string-error envelope as "<error> failure_reason: <failure_reason>", which
// is how the storm reason reached the circuit writer byte-for-byte.

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// sched17091NoHopsBody is the exact storm 503 body. authErrorDetail renders
// it into "no open hop for this request failure_reason: no-hops" — the reason
// the preserved circuit-state backup carries on 47 pairs.
const sched17091NoHopsBody = `{"error": "no open hop for this request", "failure_reason": "no-hops"}`

// sched17091DrainBody is the gateway's own drain response (a GATEWAY-state
// 503, not a provider verdict; the shape SCHED-GAP-136 paces on).
const sched17091DrainBody = `{"error": "invalid_request_error: Gateway is draining existing work; retry shortly."}`

// sched17091OOMBody is an OOM-kill induced mass-failure shape: the gateway
// (or its fronting proxy) answering with the host's kill verdict.
const sched17091OOMBody = `{"error": "post /v1/responses: oom-killed: gateway worker process 8642 exceeded the memory limit"}`

// circuitCallCountTolerant counts circuit-script invocations from the fake
// script's capture file. A MISSING file is zero invocations (the fake script
// creates the file on its first run) — unlike readCircuitCalls, which
// fatals, this is the assertion shape the zero-pair contract needs.
func circuitCallCountTolerant(t *testing.T, capture string) int {
	t.Helper()
	b, err := os.ReadFile(capture)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatalf("read circuit capture: %v", err)
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return 0
	}
	return len(strings.Split(s, "\n"))
}

// sched17091LadderEmptyEvents reads every ladder-empty event row for a tick.
func sched17091LadderEmptyEvents(t *testing.T, db *sql.DB, tickID string) []map[string]any {
	t.Helper()
	rows, err := db.Query(`SELECT severity, message, details FROM events
WHERE component = 'spawn' AND details LIKE '%"event_type":"ladder_empty"%' AND details LIKE ?
ORDER BY created_at`, `%"tick_id":"`+tickID+`"%`)
	if err != nil {
		t.Fatalf("query ladder-empty events: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []map[string]any
	for rows.Next() {
		var severity, message, details string
		if err := rows.Scan(&severity, &message, &details); err != nil {
			t.Fatalf("scan ladder-empty event: %v", err)
		}
		out = append(out, map[string]any{
			"severity": severity,
			"message":  message,
			"details":  json.RawMessage(details),
		})
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate ladder-empty events: %v", err)
	}
	return out
}

// assertOneLadderEmptyDiagnostic pins the diagnostic contract: exactly one
// HIGH event with event_type ladder_empty carrying tick id, project,
// provider, model and the refusal body. Zero-pair assertions live in the
// callers; this is the "visible without grepping shared circuit state" half.
func assertOneLadderEmptyDiagnostic(t *testing.T, db *sql.DB, tickID, project, provider, model string) {
	t.Helper()
	events := sched17091LadderEmptyEvents(t, db, tickID)
	if len(events) != 1 {
		t.Fatalf("ladder_empty events = %d, want exactly 1", len(events))
	}
	if events[0]["severity"] != string(SeverityHigh) {
		t.Errorf("ladder_empty event severity = %v, want %s", events[0]["severity"], SeverityHigh)
	}
	var details map[string]any
	if err := json.Unmarshal(events[0]["details"].(json.RawMessage), &details); err != nil {
		t.Fatalf("ladder_empty details not JSON: %v", err)
	}
	for key, want := range map[string]string{
		"project": project, "tick_id": tickID, "provider": provider, "model": model,
	} {
		if got, _ := details[key].(string); got != want {
			t.Errorf("ladder_empty details[%s] = %q, want %q", key, got, want)
		}
	}
	if reason, _ := details["reason"].(string); reason == "" {
		t.Errorf("ladder_empty details[reason] missing — the refusal body must ride the event")
	}
}

// sched17091NewTest builds a storm harness on db: a no-exec-fallback spawner
// whose gateway answers EVERY request with the given status/body, wired with
// the DB-backed event logger and the fake circuit capture. Returns the
// spawner, the capture path, and the captured log buffer.
func sched17091NewTest(t *testing.T, db *sql.DB, status int, body string, clientTimeout time.Duration) (*Spawner, string, *bytes.Buffer) {
	t.Helper()
	buf := schedGap080CaptureLog(t)
	spawner := schedGap080Spawner(t, db, buf, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}, clientTimeout)
	spawner.SetEventLogger(NewEventLogger(db))
	capture := filepath.Join(t.TempDir(), "circuit_calls.txt")
	spawner.SetCircuitClient(NewCircuitClient([]string{writeFakeCircuit(t, capture)}, 0))
	return spawner, capture, buf
}

// sched17091StormProject is the two-hop chain, NoGlobalFallback — the shape
// whose every hop the storm refused.
func sched17091StormProject(workdir, name string) PackedProject {
	return PackedProject{
		Name:             name,
		Workdir:          workdir,
		Model:            "model-one",
		Provider:         "prov-one",
		FallbackModel:    "model-two",
		FallbackProvider: "prov-two",
		NoGlobalFallback: true,
	}
}

// TestSCHED17091_NoHopsGatewayErrorOpensZeroPairs is RED-PROOF direction 1 at
// the terminal gateway-error site (the spawn.go recordCircuitFailure storm
// site): an all-hops-refused chain surfaces the 503 no-hops verdict, and the
// guarded record path must open ZERO circuit pairs and emit exactly one
// ladder-empty diagnostic (one structured log line + one HIGH event)
// instead. The tick itself stays a recorded failure — only the circuit write
// is refused.
func TestSCHED17091_NoHopsGatewayErrorOpensZeroPairs(t *testing.T) {
	db := newTestDB(t)
	const (
		projectName = "gap17091-nohops"
		tickID      = "gap17091-nohops-2026-11-30-06-25-00"
	)
	mustCreateProjectINFRA012(t, db, projectName)
	insertRunningTick(t, db, tickID, projectName, 0)

	spawner, capture, buf := sched17091NewTest(t, db, http.StatusServiceUnavailable, sched17091NoHopsBody, 5*time.Second)

	_, err := spawner.Spawn(sched17091StormProject(t.TempDir(), projectName), tickID)
	if err == nil {
		t.Fatal("Spawn returned nil error — an exhausted refusal chain must fail the tick")
	}

	// ZERO pairs: a no-hops ROUTING verdict is gateway state, never
	// provider-health evidence (pre-fix this recorded a pair with the storm
	// reason — the RED this row exists for).
	if n := circuitCallCountTolerant(t, capture); n != 0 {
		t.Fatalf("circuit invocations = %d, want 0 — a no-hops routing verdict must never open a circuit pair", n)
	}

	// Exactly one ladder-empty diagnostic: the structured log line naming the
	// refusal body, plus the HIGH event (asserted below).
	logs := buf.String()
	if got := strings.Count(logs, "LADDER-EMPTY"); got != 1 {
		t.Errorf("LADDER-EMPTY log lines = %d, want exactly 1:\n%s", got, logs)
	}
	if !strings.Contains(logs, "no-hops") {
		t.Errorf("LADDER-EMPTY log line does not carry the refusal body:\n%s", logs)
	}
	assertOneLadderEmptyDiagnostic(t, db, tickID, projectName, "prov-one", "model-one")

	// The failure telemetry keeps recording the failed tick: only the circuit
	// write is refused, the tick row still lands failed — never a completed
	// row, never a swallowed failure.
	if got := tickStatusOf(t, db, tickID); got == "completed" {
		t.Errorf("tick row status = completed — a refused-chain tick must stay a recorded failure")
	}
}

// TestSCHED17091_NoHopsFailedSessionOpensZeroPairs is RED-PROOF direction 1 at
// the second write site: the SUPERVISED stream dispatch (the daemon's live
// seam) delivers a response.failed session whose envelope error carries the
// no-hops marker. Pre-fix the path recorded "gateway response failed"
// body-blind — the pair got charged for the gateway's own routing verdict.
// Post-fix: zero pairs + the same diagnostic, and the GATEWAY FAIL failure
// recording is untouched.
func TestSCHED17091_NoHopsFailedSessionOpensZeroPairs(t *testing.T) {
	db := newTestDB(t)
	const (
		projectName = "gap17091-session"
		tickID      = "gap17091-session-2026-11-30-06-26-00"
	)
	mustCreateProjectINFRA012(t, db, projectName)
	insertRunningTick(t, db, tickID, projectName, 0)

	// The supervised path (SCHED-GAP-119) speaks SSE: response.failed with
	// the gateway's error envelope carrying the storm text.
	failedEnv := `{"type":"response.failed","response":{"id":"resp_17091","status":"failed","output":[]},"error":{"message":"gateway upstream: HTTP 503: no open hop for this request failure_reason: no-hops"}}`
	buf := schedGap080CaptureLog(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("event: response.failed\ndata: " + failedEnv + "\n\n"))
	}))
	t.Cleanup(srv.Close)
	spawner := NewSpawner(db, 4)
	spawner.SetGatewayClient(NewGatewayClient(srv.URL, "***", 5*time.Second))
	spawner.SetNoExecFallback(true)
	spawner.SetGatewayResponseTimeout(time.Second) // arm the supervised stream seam
	spawner.SetEventLogger(NewEventLogger(db))
	capture := filepath.Join(t.TempDir(), "circuit_calls.txt")
	spawner.SetCircuitClient(NewCircuitClient([]string{writeFakeCircuit(t, capture)}, 0))

	tick, err := spawner.Spawn(sched17091StormProject(t.TempDir(), projectName), tickID)
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if tick == nil {
		t.Fatal("Spawn returned nil tick")
	}
	if outcome := tick.Wait(); outcome.Status != TickFailed {
		t.Errorf("Wait() status = %s, want %s — a failed session must stay a failed tick", outcome.Status, TickFailed)
	}

	if n := circuitCallCountTolerant(t, capture); n != 0 {
		t.Fatalf("circuit invocations = %d, want 0 — a no-hops failed session must never open a circuit pair", n)
	}
	logs := buf.String()
	if got := strings.Count(logs, "LADDER-EMPTY"); got != 1 {
		t.Errorf("LADDER-EMPTY log lines = %d, want exactly 1:\n%s", got, logs)
	}
	assertOneLadderEmptyDiagnostic(t, db, tickID, projectName, "prov-one", "model-one")
	// The failure itself stays fully recorded (GATEWAY FAIL + failed row) —
	// only the circuit write is gated.
	if !strings.Contains(logs, "GATEWAY FAIL") {
		t.Errorf("logs lost the GATEWAY FAIL recording — only the circuit write must be gated:\n%s", logs)
	}
	if got := tickStatusOf(t, db, tickID); got == "completed" {
		t.Errorf("tick row status = completed — a failed session must stay a recorded failure")
	}
}

// TestSCHED17091_NoHopsEnvelopeErrorOpensZeroPairs covers the THIRD body-blind
// leg: the NON-stream client renders a 2xx session error envelope as a plain
// "gateway error: <type> — <message>" error, and no HTTP status survives the
// trip — so the terminal gateway-error site saw class "" and charged the pair.
// The gateway-rendered text must classify exactly like its 503 sibling: zero
// pairs + one ladder-empty diagnostic.
func TestSCHED17091_NoHopsEnvelopeErrorOpensZeroPairs(t *testing.T) {
	db := newTestDB(t)
	const (
		projectName = "gap17091-envelope"
		tickID      = "gap17091-envelope-2026-11-30-06-26-30"
	)
	mustCreateProjectINFRA012(t, db, projectName)
	insertRunningTick(t, db, tickID, projectName, 0)

	envelopeErr := `{"status": "failed", "error": {"type": "server_error", "message": "gateway upstream: HTTP 503: no open hop for this request failure_reason: no-hops"}}`
	spawner, capture, buf := sched17091NewTest(t, db, http.StatusOK, envelopeErr, 5*time.Second)

	tick, err := spawner.Spawn(sched17091StormProject(t.TempDir(), projectName), tickID)
	// The envelope error is terminal at the drop site: Spawn returns (nil,
	// wrapped error), like any other non-blip gateway failure. A returned
	// tick (if the deferral branch books it) must never be completed.
	if err == nil && tick == nil {
		t.Fatal("Spawn returned nil tick and nil error")
	}
	if err != nil && !strings.Contains(err.Error(), "no-hops") {
		t.Errorf("terminal error %q lost the refusal body — provenance must survive", err.Error())
	}
	if err == nil {
		if outcome := tick.Wait(); outcome.Status == TickCompleted {
			t.Errorf("Wait() status = %s — a no-hops envelope must never complete", outcome.Status)
		}
	}

	if n := circuitCallCountTolerant(t, capture); n != 0 {
		t.Fatalf("circuit invocations = %d, want 0 — a no-hops envelope error must never open a circuit pair", n)
	}
	logs := buf.String()
	if got := strings.Count(logs, "LADDER-EMPTY"); got != 1 {
		t.Errorf("LADDER-EMPTY log lines = %d, want exactly 1:\n%s", got, logs)
	}
	assertOneLadderEmptyDiagnostic(t, db, tickID, projectName, "prov-one", "model-one")
}

// TestSCHED17091_GatewayInternalShapesOpenZeroPairs is RED-PROOF direction 2:
// gateway-internal shapes — the drain 503 and an OOM-kill induced
// mass-failure — open ZERO pairs at the terminal gateway-error site, same as
// the refusal class. One gateway-wide event must be able to open zero pairs.
func TestSCHED17091_GatewayInternalShapesOpenZeroPairs(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{name: "drain-503", status: http.StatusServiceUnavailable, body: sched17091DrainBody},
		{name: "oom-kill-502", status: http.StatusBadGateway, body: sched17091OOMBody},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := newTestDB(t)
			projectName := "gap17091-" + tc.name
			tickID := "gap17091-" + tc.name + "-2026-11-30-06-27-00"
			mustCreateProjectINFRA012(t, db, projectName)
			insertRunningTick(t, db, tickID, projectName, 0)

			spawner, capture, buf := sched17091NewTest(t, db, tc.status, tc.body, 5*time.Second)

			_, err := spawner.Spawn(sched17091StormProject(t.TempDir(), projectName), tickID)
			if err == nil {
				t.Fatalf("Spawn returned nil error — an exhausted %s chain must fail the tick", tc.name)
			}

			if n := circuitCallCountTolerant(t, capture); n != 0 {
				t.Fatalf("circuit invocations = %d, want 0 — a gateway-internal %s shape must never open a circuit pair (%s)", n, tc.name, tc.name)
			}
			logs := buf.String()
			if got := strings.Count(logs, "LADDER-EMPTY"); got != 1 {
				t.Errorf("LADDER-EMPTY log lines = %d, want exactly 1:\n%s", got, logs)
			}
			assertOneLadderEmptyDiagnostic(t, db, tickID, projectName, "prov-one", "model-one")
		})
	}
}

// TestSCHED17091_ProviderTimeoutStillOpensExactlyOnePair is the PRESERVED
// EVIDENCE control: a REAL provider failure — a same-pair timeout to a
// (stubbed) provider — still opens exactly ONE pair via record-failure,
// exactly as TASK-ROUTER-002 shipped it. The 17091 gate must never leak into
// genuine provider-health evidence.
func TestSCHED17091_ProviderTimeoutStillOpensExactlyOnePair(t *testing.T) {
	db := newTestDB(t)
	const (
		projectName = "gap17091-timeout"
		tickID      = "gap17091-timeout-2026-11-30-06-28-00"
	)
	mustCreateProjectINFRA012(t, db, projectName)
	insertRunningTick(t, db, tickID, projectName, 0)

	// A provider that never answers inside the client timeout — every attempt
	// times out on the SAME pair (single-pair chain), then the tick fails.
	buf := schedGap080CaptureLog(t)
	spawner := schedGap080Spawner(t, db, buf, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(400 * time.Millisecond)
		schedGap080CompletedResponse(w)
	}, 100*time.Millisecond)
	spawner.SetEventLogger(NewEventLogger(db))
	capture := filepath.Join(t.TempDir(), "circuit_calls.txt")
	spawner.SetCircuitClient(NewCircuitClient([]string{writeFakeCircuit(t, capture)}, 0))

	_, err := spawner.Spawn(PackedProject{
		Name:             projectName,
		Workdir:          t.TempDir(),
		Model:            "model-one",
		Provider:         "prov-one",
		NoGlobalFallback: true,
	}, tickID)
	if err == nil {
		t.Fatal("Spawn returned nil error — a provider timeout must fail the tick")
	}

	if calls := circuitCallCountTolerant(t, capture); calls != 1 {
		t.Fatalf("circuit invocations = %d, want exactly 1 — a real provider timeout MUST still open exactly one pair (the terminal record fires once per tick; bounded retries never re-record)", calls)
	}
	b, err := os.ReadFile(capture)
	if err != nil {
		t.Fatalf("read circuit capture: %v", err)
	}
	line := strings.Split(strings.TrimSpace(string(b)), "\n")[0]
	if !strings.HasPrefix(line, "record-failure prov-one model-one ") {
		t.Errorf("circuit call = %q, want record-failure for the timed-out pair", line)
	}
	if strings.Contains(line, "no-hops") || strings.Contains(line, "no open hop") {
		t.Errorf("circuit call = %q — a genuine provider timeout must not carry refusal markers", line)
	}
	if logs := buf.String(); strings.Contains(logs, "LADDER-EMPTY") {
		t.Errorf("LADDER-EMPTY fired for a genuine provider timeout — the gate must stay scoped to routing/gateway-internal shapes:\n%s", logs)
	}
}
