package scheduler

import (
	"testing"
	"time"

	"github.com/coding-hermes/scheduler/internal/database"
)

// SCHED-GAP-17023 — the zero-completion FAIRNESS boost must be rate-limited:
// at most one grant per starvationBoostRateWindow per lane, not a re-assert
// on every admission pass. The pack-level scenario mirrors the live incident
// (never-completed ch-* fixture lanes re-boosted on every pass, 390 ticks /
// 0 commits / $52.80 burned); lanes WITH completions are deliberately NOT
// rate-limited — their S-GAP-001 guarantee is pinned by fairness_test.go and
// sgap001_regression_test.go.

func TestStarvationBoostLedger(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	t.Run("lane_with_completions_is_never_rate_limited", func(t *testing.T) {
		l := newStarvationBoostLedger()
		for i := range 10 {
			if !l.allowStarvationBoost("productive-lane", false, now.Add(time.Duration(i)*time.Minute)) {
				t.Fatalf("grant %d denied — a lane with completions must keep the per-pass S-GAP-001 boost", i+1)
			}
		}
	})

	t.Run("nil_ledger_fails_open", func(t *testing.T) {
		var l *starvationBoostLedger
		if !l.allowStarvationBoost("any-lane", true, now) {
			t.Fatal("nil ledger must fail open (no rate limit) for legacy zero-value packers")
		}
	})

	t.Run("zero_completion_boost_granted_once_per_window", func(t *testing.T) {
		l := newStarvationBoostLedger()
		if !l.allowStarvationBoost("ch-fixture", true, now) {
			t.Fatal("first zero-completion boost must be granted")
		}
		// Every pass inside the window is denied — including far past the
		// starvation window itself; the boost must not re-assert per pass.
		for _, d := range []time.Duration{time.Minute, time.Hour, starvationBoostRateWindow - time.Minute} {
			if l.allowStarvationBoost("ch-fixture", true, now.Add(d)) {
				t.Fatalf("re-boost at +%v denied expected — boost re-asserted inside the %v rate window", d, starvationBoostRateWindow)
			}
		}
		// A pass after the window expires fires again, and re-arms the window.
		if !l.allowStarvationBoost("ch-fixture", true, now.Add(starvationBoostRateWindow+time.Minute)) {
			t.Fatal("boost must fire again after the rate window expires")
		}
		if l.allowStarvationBoost("ch-fixture", true, now.Add(starvationBoostRateWindow+2*time.Minute)) {
			t.Fatal("post-expiry grant must re-arm the window")
		}
	})

	t.Run("grant_time_is_not_refreshed_by_denied_passes", func(t *testing.T) {
		l := newStarvationBoostLedger()
		if !l.allowStarvationBoost("ch-fixture", true, now) {
			t.Fatal("first grant expected")
		}
		// Hammering passes up to (but not past) the window must not extend it.
		for d := time.Minute; d < starvationBoostRateWindow; d += time.Hour {
			l.allowStarvationBoost("ch-fixture", true, now.Add(d))
		}
		if !l.allowStarvationBoost("ch-fixture", true, now.Add(starvationBoostRateWindow+time.Second)) {
			t.Fatal("window was extended by denied passes — eligibility must stay anchored to the grant time")
		}
	})

	t.Run("ledger_is_lane_keyed", func(t *testing.T) {
		l := newStarvationBoostLedger()
		if !l.allowStarvationBoost("lane-a", true, now) {
			t.Fatal("lane-a first grant expected")
		}
		if !l.allowStarvationBoost("lane-b", true, now) {
			t.Fatal("lane-b must not be suppressed by lane-a's grant")
		}
	})

	t.Run("ledger_prunes_expired_entries", func(t *testing.T) {
		l := newStarvationBoostLedger()
		if !l.allowStarvationBoost("old-lane", true, now) {
			t.Fatal("old-lane first grant expected")
		}
		later := now.Add(starvationBoostRateWindow + time.Hour)
		if !l.allowStarvationBoost("new-lane", true, later) {
			t.Fatal("new-lane first grant expected")
		}
		l.mu.Lock()
		_, oldPresent := l.last["old-lane"]
		l.mu.Unlock()
		if oldPresent {
			t.Fatal("expired ledger entry must be pruned — a long-lived daemon's ledger would grow forever")
		}
	})
}

// TestPackFlat_ZeroCompletionBoostRateLimited drives THREE consecutive
// admission passes through the in-memory flat fallback packer with the SAME
// never-completed lane, exactly the live re-admission loop:
//
//	pass 1 (t0):          starving → boosted (1e12 tier), grant recorded
//	pass 2 (t0 + 1min):   still starving → boost SUPPRESSED, urgency stays organic
//	pass 3 (t0 + 7h):     rate window (6h) expired → boost fires again
func TestPackFlat_ZeroCompletionBoostRateLimited(t *testing.T) {
	t0 := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	lane := database.Project{
		Name:      "ch-fixture-lane",
		Workdir:   "/tmp/ch-fixture-lane",
		Weight:    1,
		Priority:  5,
		CooldownS: 900,
		DecayRate: 1.0,
		Enabled:   true,
		// Never completed: no lastCompleted entry exists for this lane, so
		// the starvation clock falls back to created_at (2h before t0 —
		// past the 1h window for cooldown 900).
		CreatedAt: t0.Add(-2 * time.Hour).Format(time.RFC3339),
	}

	calc := NewUrgencyCalculator(time.Minute, time.Hour, 10)
	mp := NewMultiPoolPacker(100, 6, nil)

	pack := func(now time.Time) []PackedProject {
		return mp.packFlat([]database.Project{lane}, calc, map[string]time.Time{}, nil, 100, 0, now)
	}
	urgencyOf := func(packed []PackedProject) float64 {
		for _, p := range packed {
			if p.Name == lane.Name {
				return p.Urgency
			}
		}
		return -1
	}

	pass1 := urgencyOf(pack(t0))
	if pass1 < starvationBoostUrgency {
		t.Fatalf("pass 1 urgency %v < boost tier %v — premise broken: the starving zero-completion boost did not fire on the first pass", pass1, starvationBoostUrgency)
	}

	pass2 := urgencyOf(pack(t0.Add(time.Minute)))
	if pass2 >= starvationBoostUrgency {
		t.Fatalf("pass 2 urgency %v still carries the boost tier — the boost re-asserted on a consecutive pass inside the rate window (SCHED-GAP-17023 defect)", pass2)
	}
	if pass2 < 0 {
		t.Fatal("pass 2 did not select the lane at all — the rate limit must suppress the BOOST, not the lane's organic eligibility")
	}
	if pass2 >= 1e6 {
		t.Fatalf("pass 2 urgency %v is not organic-scale — expected the suppressed lane to fall back to organic urgency (<1e6), got a residual boost tier", pass2)
	}

	pass3 := urgencyOf(pack(t0.Add(starvationBoostRateWindow + time.Hour)))
	if pass3 < starvationBoostUrgency {
		t.Fatalf("pass 3 urgency %v < boost tier — the boost must fire again once the %v rate window expires", pass3, starvationBoostRateWindow)
	}
}
