package scheduler_test

import (
	"context"
	"testing"
	"time"

	"github.com/coding-hermes/scheduler/internal/database"
	"github.com/coding-hermes/scheduler/internal/scheduler"
)

// SCHED-GAP-17023 — the zero-completion FAIRNESS boost must be rate-limited
// in the flat DB-backed packer (Packer.Pick) too: two consecutive admission
// passes inside the window → the second pass does NOT re-boost; a pass after
// the window expires → the boost fires again.
//
// The lane is a never-completed fixture (NULL last_tick_completed, created
// 2h before pass 1, cooldown 900s → starvation window 1h), mirroring the
// live ch-* /tmp fixture lanes that were re-boosted on every admission pass.
func TestSGAP17023_ZeroCompletionBoostRateLimited_FlatPick(t *testing.T) {
	db := newTestDB(t)

	mustCreateProjectAt(t, db, "ch-fixture-lane", 1, 5, 900, 1.0)

	t0 := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	if _, err := db.Exec(`UPDATE projects SET created_at = ? WHERE name = ?`,
		t0.Format(time.RFC3339), "ch-fixture-lane"); err != nil {
		t.Fatalf("backdate created_at: %v", err)
	}

	calc := prodUrgencyCalc()
	p := scheduler.NewPacker(db, calc, 100, 6, nil)

	urgencyOf := func(now time.Time) (float64, bool) {
		t.Helper()
		picked, err := p.Pick(now, nil)
		if err != nil {
			t.Fatalf("Pick(%v): %v", now, err)
		}
		for _, pp := range picked {
			if pp.Name == "ch-fixture-lane" {
				return pp.Urgency, true
			}
		}
		return 0, false
	}

	pass1 := time.Now().UTC().Truncate(time.Second)
	u1, selected := urgencyOf(pass1)
	if !selected {
		t.Fatal("pass 1 did not select the never-completed starving lane — the boost must fire on the first pass")
	}
	if u1 < 1e12 {
		t.Fatalf("pass 1 urgency %v < boost tier 1e12 — premise broken: the starvation boost did not fire", u1)
	}

	// Consecutive pass, one minute later: still starving (the lane still has
	// no completion and no attempt advanced its reference clock), but the
	// rate window holds — the boost must NOT re-assert. The lane itself
	// stays eligible on organic urgency.
	u2, selected2 := urgencyOf(pass1.Add(time.Minute))
	if u2 >= 1e12 {
		t.Fatalf("pass 2 urgency %v still carries the boost tier — the boost re-asserted on a consecutive pass inside the rate window (SCHED-GAP-17023 defect)", u2)
	}
	if !selected2 && u2 != 0 {
		t.Fatalf("pass 2 lane handling unexpected (selected=%v urgency=%v)", selected2, u2)
	}

	// A pass after the 6h rate window expires: the boost fires again.
	u3, selected3 := urgencyOf(pass1.Add(7 * time.Hour))
	if !selected3 {
		t.Fatal("pass 3 (post-rate-window) did not select the still-starved lane — the boost must fire again after the window expires")
	}
	if u3 < 1e12 {
		t.Fatalf("pass 3 urgency %v < boost tier — the boost must fire again once the rate window expires", u3)
	}
}

// TestSGAP17023_ProductiveLaneKeepsPerPassBoost proves the rate limit does
// NOT bind a lane that has at least one completion: its S-GAP-001 boost must
// still fire on every admission pass past the starvation window (pinned by
// TestSGAP001_Starvation_FlatPick; this variant re-boosts across TWO
// consecutive passes on the same packer).
func TestSGAP17023_ProductiveLaneKeepsPerPassBoost(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	mustCreateProjectAt(t, db, "productive-starved", 1, 5, 900, 1.0)
	setLastCompleted(t, db, "productive-starved", time.Now().UTC().Add(-61*time.Minute))

	projects, err := database.ListProjects(ctx, db, true)
	if err != nil {
		t.Fatalf("ListProjects: %v", err)
	}
	now := time.Now().UTC()
	lastCompleted := map[string]time.Time{
		"productive-starved": now.Add(-61 * time.Minute), // past cooldown AND past the 60-min window
	}

	mp := scheduler.NewMultiPoolPacker(100, 6, nil)
	for pass := 1; pass <= 2; pass++ {
		res := mp.Pack(projects, nil, prodUrgencyCalc(), lastCompleted, nil, now.Add(time.Duration(pass)*time.Minute))
		found := false
		for _, pp := range res.Projects {
			if pp.Name == "productive-starved" {
				found = true
				if pp.Urgency < 1e12 {
					t.Fatalf("pass %d urgency %v < boost tier — a lane WITH completions must keep the per-pass S-GAP-001 boost (rate limit must not bind it)", pass, pp.Urgency)
				}
			}
		}
		if !found {
			t.Fatalf("pass %d did not select productive-starved (%v) — the per-pass boost guarantee regressed", pass, res.Projects)
		}
	}
}
