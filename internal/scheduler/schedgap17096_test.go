package scheduler

// SCHED-GAP-17096 — the gateway_rate_limited retry-soon window.
//
// RED-PROOF arms (board row acceptance criteria, verbatim):
//
//   1. "a gateway_rate_limited failure schedules the retry within ~15min
//      (with jitter)": a long-cadence lane whose last tick is a DEFERRED
//      row carrying the gateway_rate_limited marker retries INSIDE the
//      bounded [12min, 15min] window — before it the packers defer it on
//      every path (never the seconds-later storm), after it the shared
//      gate names gateway_retry_soon and the lane packs ahead of its
//      cadence, and the GAP-043 eligibility mirror agrees at the same
//      instant.
//   2. "a provider-429 failure still takes the long cooldown path": the
//      SAME lane shape whose deferred row carries NO gateway_rate_limited
//      marker (a provider-flavored transport deferral) keeps the FULL
//      effective cooldown — the pre-17096 behavior, fail-closed.
//
// Both arms exercise only pre-existing surfaces (the shared gate, the
// packers, countEligibleProjects, evaluate), so the file compiles and the
// arms fail/hold on the pre-fix tree.

import (
	"database/sql"
	"strconv"
	"testing"
	"time"

	"github.com/coding-hermes/scheduler/internal/clock"
	"github.com/coding-hermes/scheduler/internal/database"
)

// Stamps a deferred tick carries (the exact stored shape
// bookGatewayTransportDeferral leaves for its class):
const (
	// gatewayRateLimitedStamp is the gateway's OWN HTTP 429 after the
	// marker prefix (the AC's 'Too many concurrent runs' vocabulary).
	gatewayRateLimitedStamp = "gateway_rate_limited: gateway POST: HTTP 429: Too many concurrent runs (active=44 cap=44)"
	// provider429Stamp is the direction-2 control: a provider-side 429
	// relayed by the same deferral path but carrying NO marker — the raw
	// transport text of a saturated UPSTREAM provider.
	provider429Stamp = "sse stream ended without terminal event; upstream provider returned HTTP 429"
)

// gap17096StampDeferralError stamps the fixture lane's tick row with the
// given error text (mirrors lifecycle.Complete's finalization UPDATE).
func gap17096StampDeferralError(t *testing.T, db *sql.DB, name, errText string) {
	t.Helper()
	if _, err := db.Exec(`UPDATE ticks SET error = ? WHERE project_name = ?`, errText, name); err != nil {
		t.Fatalf("stamp deferral error on %s: %v", name, err)
	}
}

// gap17096SeedTrailingStreak inserts `extra` OLDER marker deferrals so the
// lane's tick history ends with (extra+1) consecutive gateway_rate_limited
// rows — the persistent shape the streak derivation reads back. Rows are
// spaced one hour apart before the last one (the derivation orders by
// completed_at, never by the TEXT id).
func gap17096SeedTrailingStreak(t *testing.T, db *sql.DB, name string, extra int, lastCompleted time.Time) {
	t.Helper()
	for i := 1; i <= extra; i++ {
		ts := lastCompleted.Add(-time.Duration(i) * time.Hour).UTC().Format(time.RFC3339)
		if _, err := db.Exec(
			`INSERT INTO ticks (id, project_name, status, outcome, spawned_at, completed_at, created_at, error)
			 VALUES (?, ?, 'deferred', 'deferred', ?, ?, ?, ?)`,
			name+"-streak"+strconv.Itoa(i), name, ts, ts, ts, gatewayRateLimitedStamp); err != nil {
			t.Fatalf("seed trailing deferral %d for %s: %v", i, name, err)
		}
	}
}

// gap17096DueDeferral: 16min after the deferral the window is elapsed for
// EVERY lane name (the jitter maxes at 3min: due ∈ [t0+12m, t0+15m] < t0+16m).
func gap17096DueDeferral(base time.Time) time.Time { return base.Add(-16 * time.Minute) }

// gap17096PendingDeferral: 5min after the deferral the window is still
// pending for EVERY lane name (due ∈ [t0+12m, t0+15m] > t0+5m).
func gap17096PendingDeferral(base time.Time) time.Time { return base.Add(-5 * time.Minute) }

// TestSchedGap17096_WindowElapsedRequeuesLongCadenceLane — arm 1: the
// long-cadence (24h) tasks lane deferred on the gateway's own saturation
// wall retries at ~13min (window elapsed): the gate names
// gateway_retry_soon, the GAP-050 eligibility mirror agrees, and the next
// evaluation pass selects exactly one tick.
func TestSchedGap17096_WindowElapsedRequeuesLongCadenceLane(t *testing.T) {
	const (
		project = "gap17096-gw-lane"
		nsID    = "gap17096-ns"
	)
	now := fixedEvalNow()
	db := newTestDB(t)
	l := gap214NewTasksLoop(t, db, nsID, now)
	wd := admitWorkdirWithBoard(t,
		`{"id": "GAP17096-1", "status": "pending", "title": "retry-soon work", "acceptance_criteria": "retry inside the 15min window"}`)
	gap214InsertLane(t, db, project, nsID, wd, 86400, database.LastStatusDeferred, gap17096DueDeferral(now))
	gap17096StampDeferralError(t, db, project, gatewayRateLimitedStamp)

	dec, ok := l.effectiveCooldownGate(cooldownGateCall{Project: project})
	if !ok {
		t.Fatalf("effectiveCooldownGate(%s): facts unreadable", project)
	}
	if dec.Defer {
		t.Errorf("gate deferred a gateway_rate_limited lane INSIDE its elapsed window (reason=%q, remaining=%.0fs)", dec.Reason, dec.RemainingS)
	}
	if dec.Reason != AdmissionReasonGatewayRetrySoon {
		t.Errorf("gate reason = %q, want %q", dec.Reason, AdmissionReasonGatewayRetrySoon)
	}
	if got := l.countEligibleProjects(now, map[string]bool{}); got != 1 {
		t.Errorf("countEligibleProjects = %d, want 1 — the GAP-043 mirror must agree with the retry-soon admission", got)
	}
	l.evaluate()
	if got := gap214CountTicks(t, db, project); got != 1 {
		t.Fatalf("evaluate at window-elapsed instant selected %d tick(s), want 1 — the retry must be scheduled inside ~15min", got)
	}
}

// TestSchedGap17096_WindowPendingDefersEveryPath — arm 1's storm half: at
// T+5min the lane is INSIDE its window, so the gate defers it on every path
// (a cooldown pin, a tasks waiver, a 0-cadence lane all wait), the reason
// names gateway_retry_window, the countdown to DueAt rides RemainingS, and
// the evaluation pass selects NOTHING. The operator's manual bypass is
// NEVER overridden by the window.
func TestSchedGap17096_WindowPendingDefersEveryPath(t *testing.T) {
	const (
		project = "gap17096-pending-lane"
		nsID    = "gap17096-ns-pending"
	)
	now := fixedEvalNow()
	db := newTestDB(t)
	l := gap214NewTasksLoop(t, db, nsID, now)
	wd := admitWorkdirWithBoard(t,
		`{"id": "GAP17096-2", "status": "pending", "title": "pending-window work", "acceptance_criteria": "no spawn inside the window"}`)
	gap214InsertLane(t, db, project, nsID, wd, gap17036CooldownS, database.LastStatusDeferred, gap17096PendingDeferral(now))
	gap17096StampDeferralError(t, db, project, gatewayRateLimitedStamp)

	dec, ok := l.effectiveCooldownGate(cooldownGateCall{Project: project})
	if !ok {
		t.Fatalf("effectiveCooldownGate(%s): facts unreadable", project)
	}
	if !dec.Defer {
		t.Fatalf("gate admitted a lane still inside its retry window (reason=%q) — the seconds-later storm arm regressed", dec.Reason)
	}
	if dec.Reason != AdmissionReasonGatewayRetryWindow {
		t.Errorf("gate reason = %q, want %q", dec.Reason, AdmissionReasonGatewayRetryWindow)
	}
	if dec.RemainingS < (7*time.Minute).Seconds() || dec.RemainingS > (10*time.Minute).Seconds() {
		t.Errorf("RemainingS = %.0fs, want within [7min, 10min] — the countdown must point at DueAt", dec.RemainingS)
	}
	if got := l.countEligibleProjects(now, map[string]bool{}); got != 0 {
		t.Errorf("countEligibleProjects = %d, want 0 — a window-pending lane is not eligible", got)
	}
	l.evaluate()
	if got := gap214CountTicks(t, db, project); got != 0 {
		t.Fatalf("evaluate inside the window selected %d tick(s), want 0", got)
	}

	// The operator's manual bypass is never shadowed by the retry window.
	manual := effectiveCooldownGate(CooldownGateRequest{
		Project:        project,
		CooldownS:      gap17036CooldownS,
		LastTickStatus: database.LastStatusDeferred,
		LastCompleted:  &now,
		AdmissionMode:  database.AdmissionModeCooldown,
		Bypass:         CooldownBypassManual,
		GatewayRetry: &gatewayRateLimitedRetry{
			DueAt:  now.Add(10 * time.Minute),
			Streak: 1,
		},
	}, now)
	if manual.Bypass != CooldownBypassManual {
		t.Errorf("manual bypass shadowed by the retry window (reason=%q) — the operator spawn must stay granted", manual.Bypass)
	}
}

// TestSchedGap17096_Provider429KeepsLongCooldown — arm 2: the SAME lane
// shape whose deferred row carries a NON-marker (provider-side) 429 text
// keeps the FULL effective cooldown on every surface: the gate defers with
// the plain cooldown reason and the next evaluation pass selects nothing.
// The marker twin (subtest) requeues exactly at the window end — the
// one-line difference between the arms IS the fix.
func TestSchedGap17096_Provider429KeepsLongCooldown(t *testing.T) {
	const (
		project = "gap17096-provider-lane"
	)
	base := fixedEvalNow()
	run := func(t *testing.T, errText string, wantDefer bool, wantReason string) {
		t.Helper()
		now := base
		db := newTestDB(t)
		// Legacy flat path: a cooldown-mode lane, no tasks waiver.
		l := NewLoop(db, 30*time.Second, 24*time.Hour, 10, 100, 4, false)
		l.SetSimulation(1.0)
		l.SetClock(clock.NewFixed(now))
		gap214InsertLane(t, db, project, "", "", 7200, database.LastStatusDeferred, gap17096DueDeferral(now))
		gap17096StampDeferralError(t, db, project, errText)

		dec, ok := l.effectiveCooldownGate(cooldownGateCall{Project: project})
		if !ok {
			t.Fatalf("effectiveCooldownGate(%s): facts unreadable", project)
		}
		if dec.Defer != wantDefer {
			t.Fatalf("gate Defer = %v (reason=%q), want %v", dec.Defer, dec.Reason, wantDefer)
		}
		if dec.Reason != wantReason {
			t.Errorf("gate reason = %q, want %q", dec.Reason, wantReason)
		}
		wantTicks := 0
		if !wantDefer {
			wantTicks = 1
		}
		l.evaluate()
		if got := gap214CountTicks(t, db, project); got != wantTicks {
			t.Fatalf("evaluate selected %d tick(s), want %d", got, wantTicks)
		}
	}
	t.Run("provider_429_no_marker_long_cooldown", func(t *testing.T) {
		run(t, provider429Stamp, true, AdmissionReasonCooldown)
	})
	t.Run("gateway_marker_retries_inside_window", func(t *testing.T) {
		run(t, gatewayRateLimitedStamp, false, AdmissionReasonGatewayRetrySoon)
	})
}

// TestSchedGap17096_RetryCapFallsBackToNormalCadence — the bounded cap: a
// lane whose tick history ends in 3 consecutive gateway_rate_limited
// deferrals paces on its normal cadence again (the gateway is persistently
// saturated for this lane; a 15-min retry loop must not feed it).
func TestSchedGap17096_RetryCapFallsBackToNormalCadence(t *testing.T) {
	const project = "gap17096-cap-lane"
	now := fixedEvalNow()
	db := newTestDB(t)
	l := NewLoop(db, 30*time.Second, 24*time.Hour, 10, 100, 4, false)
	l.SetSimulation(1.0)
	l.SetClock(clock.NewFixed(now))
	lastCompleted := gap17096DueDeferral(now)
	gap214InsertLane(t, db, project, "", "", 7200, database.LastStatusDeferred, lastCompleted)
	gap17096StampDeferralError(t, db, project, gatewayRateLimitedStamp)
	gap17096SeedTrailingStreak(t, db, project, GatewayRateLimitedRetryCap-1, lastCompleted)

	dec, ok := l.effectiveCooldownGate(cooldownGateCall{Project: project})
	if !ok {
		t.Fatalf("effectiveCooldownGate(%s): facts unreadable", project)
	}
	if !dec.Defer {
		t.Fatalf("gate admitted a lane at the %d-retry cap (reason=%q) — the cap must fall back to normal cadence", GatewayRateLimitedRetryCap, dec.Reason)
	}
	if dec.Reason == AdmissionReasonGatewayRetrySoon || dec.Reason == AdmissionReasonGatewayRetryWindow {
		t.Errorf("gate reason = %q at the cap — the retry-soon vocabulary must be unreachable past the cap", dec.Reason)
	}
	l.evaluate()
	if got := gap214CountTicks(t, db, project); got != 0 {
		t.Fatalf("evaluate selected %d tick(s) at the cap, want 0", got)
	}
}

// TestSchedGap17096_JitterBoundedAndDeterministic — the window arithmetic:
// DueAt − completedAt ∈ [12min, 15min] for arbitrary lanes, computed
// identically on every call (determinism is the gate/packer/mirror
// agreement property — no random draw may sit under a packer decision).
func TestSchedGap17096_JitterBoundedAndDeterministic(t *testing.T) {
	base := fixedEvalNow()
	for _, lane := range []string{"a", "ab", "dogfood-scheduler", "xkiro-foreman", "9router-gateway", "zz"} {
		due := gatewayRateLimitedDueAt(base, lane)
		spent := due.Sub(base)
		if spent < GatewayRateLimitedRetryDelay || spent > GatewayRateLimitedRetryDelay+GatewayRateLimitedRetryJitter {
			t.Errorf("lane %q: window = %v, want [%v, %v]", lane, spent,
				GatewayRateLimitedRetryDelay, GatewayRateLimitedRetryDelay+GatewayRateLimitedRetryJitter)
		}
		if again := gatewayRateLimitedDueAt(base, lane); !again.Equal(due) {
			t.Errorf("lane %q: DueAt not deterministic (%v vs %v)", lane, due, again)
		}
	}
}
