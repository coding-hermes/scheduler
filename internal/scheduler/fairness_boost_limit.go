package scheduler

import (
	"sync"
	"time"
)

// SCHED-GAP-17023 — rate-limit the FAIRNESS starvation boost for lanes with
// ZERO completions in their history.
//
// Problem: the S-GAP-001 starvation guarantee re-asserted its boost on EVERY
// admission pass. For a never-completed lane (no last-attempt timestamp; the
// starvation clock falls back to created_at) the boost therefore fired on
// every single pass, forever: seven registered ch-* fixture lanes with
// workdirs under /tmp were re-admitted on every evaluation — 390 ticks, 0
// code commits, 0 board commits, $52.80 burned, 44 "FAIRNESS: ... boosted"
// lines in one log window. The boost guaranteed a slot but nothing ever
// advanced the reference clock, so the guarantee never retired.
//
// Fix: a never-completed lane's boost is granted AT MOST ONCE per
// starvationBoostRateWindow. One boost is all the fairness guarantee needs to
// keep its promise ("admitted no later than the first pass past the window"):
// if the tick completes, the lane gains a last-attempt timestamp and future
// boosts are keyed to real progress; if the tick is deferred or fails, the
// lane waits out the rate window before the boost re-fires. Lanes WITH at
// least one completion are NOT rate-limited — their S-GAP-001 guarantee is
// unchanged and self-limiting, because every real attempt advances the
// last-attempt clock the starvation window is measured against.
const (
	// starvationBoostRateWindow is how long a granted zero-completion boost
	// suppresses further boosts for the same lane. 6h: long enough to stop
	// the every-pass re-assertion churn (the incident showed re-boosts on
	// consecutive passes minutes apart), short enough that a lane whose
	// boost was spent on a failed/deferred tick re-enters the fairness
	// queue within a working session.
	starvationBoostRateWindow = 6 * time.Hour
)

// StarvationBoostRateWindow exposes starvationBoostRateWindow to the external
// test package and to operators documenting the fairness rate limit.
func StarvationBoostRateWindow() time.Duration { return starvationBoostRateWindow }

// starvationBoostLedger records when the fairness boost was last GRANTED per
// lane, so a zero-completion lane cannot be re-boosted on every admission
// pass. Owned by the long-lived packers (created once by the loop), so the
// memory survives across passes for the life of the daemon — the same
// lifetime contract as NamespaceHoldState (SCHED-GAP-1614).
type starvationBoostLedger struct {
	mu   sync.Mutex
	last map[string]time.Time
}

func newStarvationBoostLedger() *starvationBoostLedger {
	return &starvationBoostLedger{last: make(map[string]time.Time)}
}

// allowStarvationBoost reports whether the fairness boost may fire for lane
// on this admission pass, recording the grant when it may. The rate limit
// binds ONLY never-completed lanes (neverRan = no last-tick timestamp on
// this pass); a lane with at least one completion always returns true.
//
// A nil ledger is legal and fail-open (no rate limit) so zero-value packers
// — legacy call sites and tests that build the struct directly — keep the
// pre-17023 behavior.
func (l *starvationBoostLedger) allowStarvationBoost(lane string, neverRan bool, now time.Time) bool {
	if !neverRan || l == nil {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if t, ok := l.last[lane]; ok && now.Sub(t) < starvationBoostRateWindow {
		// Still inside the rate window: no re-boost, and the recorded
		// grant time is NOT refreshed — the next eligibility point stays
		// anchored to when the boost was actually granted, so the window
		// cannot be extended by repeated passes.
		return false
	}
	l.last[lane] = now
	// Prune expired entries so a long-lived daemon's ledger stays bounded;
	// entries past the window can no longer suppress anything.
	for k, t := range l.last {
		if k != lane && now.Sub(t) >= starvationBoostRateWindow {
			delete(l.last, k)
		}
	}
	return true
}
