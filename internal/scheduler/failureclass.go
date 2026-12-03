package scheduler

import "strings"

// OrphanAbortMarker is the drain-abort error wording stampAbort uses when it
// reaps in-flight ticks (loop.go). It is ONE constant for the whole package:
// the harness marker list above matches the text for pre-1608 rows whose only
// persisted signature is the abort wording, and the SCHED-GAP-1608
// orphan-stamp exclusion (orphan_exclusion.go) matches the same wording for
// its legacy text-only probe — never restate the abort text anywhere else.
const OrphanAbortMarker = "aborted by graceful shutdown"

// HookVetoMarker (SCHED-GAP-17088) is the prefix of the STORED error text a
// lane's PRE hook veto leaves on the tick row. The full format is defined by
// internal/lanehook/runner.go — ErrHookFailed.Error() is
// "hook <id> failed (exit <code>): <reason>" — and slot_pool.go wraps it as
// "hook_failed:<id> — <err>" when it completes the vetoed tick
// (failure_reason=hook_failed:<id> per lane_hooks.go). The classifier matches
// the stable scheduler-owned prefix, never the hook's own output: a veto is a
// HARNESS verdict (the lane's hook chain refused the spawn — the project code
// never ran), so the row stays out of per-project health accounting exactly
// like every other harness-side kill. Declared HERE as one constant for the
// whole package: the marker list below and failureReasonClass
// (alert_escalation.go) must name the same text — never restate it.
const HookVetoMarker = "hook_failed:"

// Relay dispatch-refusal markers (SCHED-GAP-16982). The scheduler-owned
// sentinel is bus.ErrDispatchRefused ("bus: dispatch refused"); the relay's
// stable 403 guard detail is GUARD_BLOCKED. Both are matched because the
// stored error may carry either the full wrapped client error or only the
// relay detail. Never widen this to a bare "(403)" or to arbitrary relay
// prose: the marker list must only classify a refusal that happened on the
// bus/relay before the project ran.
const (
	DispatchRefusedMarker = "dispatch refused"
	DispatchGuardMarker   = "guard_blocked"
)

// HarnessFailure reports whether a failed tick's error came from the harness
// (gateway / scheduler infrastructure) rather than from the project itself.
// These ticks never reached the project, so they must not feed per-project
// health accounting (SCHED-GAP-134). Keep this list tight: only outage classes
// where every project on the box fails identically.
//
// It is the SINGLE authority for that classification (SCHED-GAP-173). Two
// surfaces classify the same ticks with it and must never disagree:
//
//   - the enforcer — CheckFailureRateAutoDisable (alert_escalation.go), which
//     decides whether a lane actually gets parked, and
//   - the read-only status surface — computeProjectFailureRates
//     (internal/api/server_helpers.go), which reports auto_disable_armed.
//
// Before the list was shared, the status surface counted every failed/timeout
// row, so a lane whose failures were all gateway noise read
// auto_disable_armed=true with failure_rate=0.91 while the enforcer's verdict
// on the same window was ~0.02: a healthy lane permanently advertised as
// "about to be parked". Add new markers HERE only — a second marker list in
// any other surface is a parity regression, pinned by
// TestSCHEDGAP173_ClassifierIsSingleAuthority (internal/api).
func HarnessFailure(errText string) bool {
	if errText == "" {
		return false
	}
	lower := strings.ToLower(errText)
	for _, marker := range []string{
		"gateway unreachable",
		"gateway is draining",
		"gateway_auth_error",
		"invalid gateway api key",
		"connection refused",
		"exec fallback disabled",
		OrphanAbortMarker,
		// SCHED-GAP-203: the transport-class transient errors. The spawn path
		// classifies these as ErrGatewayTransient (gateway_client.go) and the
		// deferral path (Spawner.transientGatewayDeferral) keeps them OUT of
		// consecutive_failures — but the classifier must agree on the TEXT,
		// because it owns the decision for every surface that only sees a
		// stored error string: the auto-disable enforcer, the read-only
		// status surface, and (pre-203) the unwrapped gwErr that
		// noteSpawnFailureClassed receives. Measured consequence of the gap:
		// the mid-stream shape "gateway transient error: sse stream ended
		// without a terminal event" matched NO marker, so a blip the harness
		// absorbed still counted as the lane's failure — the exact pollution
		// SCHED-GAP-203 measures. Both spellings are listed: the %w-wrapped
		// ErrGatewayTransient text and the SSE reader's own terminal phrase.
		"gateway transient error",
		"sse stream ended without a terminal event",
		// SCHED-FAILCNT-001: the gateway's admission limiter refuses the
		// request before a lane session exists. The live response is HTTP 429
		// with this detail, and the raw GatewayStatusError is what the spawn
		// accounting path receives (the persisted wrapper adds other markers
		// only later). Keep the exact phrase here so both surfaces classify
		// the same refusal as gateway_transport.
		"too many concurrent runs",
		// SCHED-GAP-1684: a tick whose OWN session deadline tore down the
		// gateway POST carries "tick-timeout wall <d>: … tick deadline
		// exceeded: …" (Spawner.tickDeadlineTimeout, status=timeout). The
		// wall fired inside a gateway POST, so the shared classifier must
		// read the harness-side class like every other gateway-wall timeout
		// (failure_reason=gateway_transport on the TickTimeout row). The
		// phrase is deliberately distinct from TurnDeadlineError's "gateway
		// turn deadline exceeded" — that abort is a stalled FAILURE with
		// its own text, never a self-timeout.
		"tick deadline exceeded",
		// SCHED-GAP-1707: the session-silence watchdog's kill text
		// (sessionSilentError). A zero-activity session is a HARNESS
		// verdict — the scheduler stopped it — never the lane's own
		// failure, so the row stamps failure_reason=session_silent through
		// failureReasonClass and stays out of per-project health
		// accounting (SCHED-GAP-134) exactly like every other harness-side
		// kill. The silence duration itself rides ticks.session_silence_s.
		sessionSilentMarker,
		// SCHED-GAP-1698: the poll-loop idle guard's kill text
		// (sessionPollLoopError). A confirmed sleep-poll session is a
		// HARNESS verdict — the scheduler stopped it for zero-advancement
		// cycling — never the lane's own failure, so the row stamps
		// failure_reason=sleep_poll through failureReasonClass and stays
		// out of per-project health accounting (SCHED-GAP-134) exactly
		// like every other harness-side kill. The confirmed polling span
		// rides ticks.session_silence_s (same column as the silence
		// watchdog's quiet duration).
		sessionPollLoopMarker,
		// SCHED-GAP-17088: the lane's own PRE hook chain refused the spawn
		// (closed-step failure, internal/lanehook/runner.go ErrHookFailed).
		// The veto happened BEFORE any gateway spawn, so the project code
		// never ran — measured on the live fleet 2026-11: code-factory-qa's
		// newest 100 ticks were all "hook_failed:deploy-merge — …" vetoes,
		// and the breaker read them as a 100% project failure rate. The
		// prefix is scheduler-owned (the wrapper in slot_pool.go); the hook's
		// own output after it must never be matched, and a POST-phase hook
		// failure writes no tick error at all (outcome already recorded,
		// receipts only), so this marker cannot exclude a recorded outcome.
		HookVetoMarker,
		// SCHED-GAP-16982: the relay/bus refused the dispatch (4xx) before
		// any project code ran. Measured 2026-11: code-factory-qa was
		// auto-disabled at 91.3% because 82 consecutive ticks carried
		// "bus: dispatch refused (403): GUARD_BLOCKED" from remote agent
		// cf-node — one relay incident, counted as 82 lane failures. The
		// bus client's sentinel is the stable scheduler-owned text; the
		// guard detail is the relay's stable 403 code, not arbitrary prose.
		DispatchRefusedMarker,
		DispatchGuardMarker,
		// SCHED-GAP-1641: an instant one-shot gateway turn is a HARNESS
		// verdict, not a project failure — a completed response that did a
		// near-zero-output single turn must not count in any healthy-tick
		// surface (failure rate, auto-disable denominator, deliver).
		GatewayInstantTurnSentinel,
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	// SCHED-GAP-16940: the gateway ANSWERED a 5xx. The marker list above is
	// substring-only, and a raw *GatewayStatusError text ("gateway POST: HTTP
	// 502: …") carries no phrase from it — so a 502/500 refusal that the drop
	// path handed to noteSpawnFailureClassed as its RAW error text was
	// counted as the LANE's failure and bumped consecutive_failures, while
	// the identical row read back from the DB (wrapper text carrying "exec
	// fallback disabled") was excluded. One class, two verdicts. Tested
	// through the same helper the class vocabulary uses, so the two can never
	// drift. Measured 2026-10-29: 13 of 24 failed ticks in 3h were exactly
	// this shape, dropped by the gateway's own upstream.
	if isGatewayHTTP5xx(errText) {
		return true
	}
	return false
}

// harnessFailure is the package-private spelling of HarnessFailure kept for
// the existing in-package callers and tests (failureReasonClass, the
// SCHED-GAP-134 classifier test, schedgap143_drain_class_test.go). It is a
// forwarder, not a second classifier: HarnessFailure owns the marker list
// (SCHED-GAP-173).
func harnessFailure(errText string) bool { return HarnessFailure(errText) }
