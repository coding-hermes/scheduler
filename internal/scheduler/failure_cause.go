package scheduler

// SCHED-GAP-17036 — failure-cause discrimination for the SCHED-GAP-214
// post-failure pacing.
//
// SCHED-GAP-214 stands the SCHED-GAP-124 tasks waiver down after ANY failed
// tick: the lane paces on its full effective cooldown, so a gateway 503 or a
// gateway/tool timeout parks a healthy tasks lane — a board full of work and
// a lane silent for six hours — on the same cooldown a real project-side
// failure earns. The failure's CAUSE was never read.
//
// The rule: the failed tick's stored signature (ticks.failure_reason, the
// migration-v33 stamp lifecycle.Complete writes through failureReasonClass,
// falling back to the raw ticks.error text) names the cause:
//
//   - HOST-caused (a transport-class stamp, or raw error text the
//     SCHED-GAP-173 single authority HarnessFailure recognizes — gateway
//     503/5xx, drain, connection refused, tick/tool deadline exceeded, …):
//     the lane paces on the SHORT pacing floor — the SCHED-GAP-136 post-tick
//     pacing floor when armed, else the built-in 60s floor below — and the
//     admission reason names host-caused (AdmissionReasonFailedCooldownHost).
//   - WORK-caused (everything else — a real test failure carries no
//     transport-class stamp and matches no harness marker): pre-17036
//     behavior is preserved, the FULL effective cooldown.
//
// Every lookup fails CLOSED to work-caused: a broken signature read can
// never shorten a lane's pacing. The classification reuses HarnessFailure —
// never a second marker list (SCHED-GAP-173 single-authority doctrine).

import (
	"database/sql"
	"log"
	"sync"
	"time"
)

// The failure-cause vocabulary. FailureCauseHost marks a failure the harness
// caused (the project code never ran or never misbehaved); FailureCauseWork
// marks a failure the lane's own work produced (or one whose cause could not
// be read — the fail-closed default).
const (
	FailureCauseHost = "host"
	FailureCauseWork = "work"
)

// failureCausePacingFloor is the SHORT post-failure spacing a HOST-caused
// failure parks a tasks lane on when the SCHED-GAP-136 pacing floor is not
// armed (library default 0): the same magnitude the fleet binary paces
// healthy ticks by (--tasks-pacing 60s), so a gateway outage re-samples the
// lane once a minute instead of once per eval (the measured 9s storm) or
// once per cooldown (the 17036 defect).
const failureCausePacingFloor = 60 * time.Second

// failureCause classifies one failed tick's stored signature. A non-empty
// failure_reason is by construction a harness verdict (failureReasonClass
// only stamps transport classes); an unstamped row falls back to the raw
// error text through HarnessFailure — the SCHED-GAP-173 single authority.
func failureCause(failureReason, errText string) string {
	if failureReason != "" || harnessFailure(errText) {
		return FailureCauseHost
	}
	return FailureCauseWork
}

// hostFailurePacingFloor resolves the SHORT pacing floor a host-caused
// failure paces on: the SCHED-GAP-136 post-tick floor when armed (the fleet
// binary's --tasks-pacing), else the built-in 60s floor.
func hostFailurePacingFloor() time.Duration {
	if base := tasksPacing(); base > 0 {
		return base
	}
	return failureCausePacingFloor
}

// hostFailurePacingDeferred reports whether a lane whose last tick failed
// with a HOST signature is still inside its short pacing floor. Deliberately
// jitter-free (unlike the GAP-136 healthy-path floor): the admission-reason
// classifier reports the same boundary the packer enforces, so the ADMIT
// countdown can never disagree with the deferral it names.
func hostFailurePacingDeferred(lastTick, now time.Time) bool {
	if lastTick.IsZero() {
		return false
	}
	return now.Sub(lastTick) < hostFailurePacingFloor()
}

// lastTickFailureCause classifies the lane's most recent terminal tick from
// its stored signature. ok=false when the lookup fails (no db, query error,
// no tick row) — callers fail CLOSED to work-caused (full cooldown).
func lastTickFailureCause(db *sql.DB, project string) (cause string, ok bool) {
	if db == nil {
		return FailureCauseWork, false
	}
	var reason, errText string
	err := db.QueryRow(
		`SELECT failure_reason, COALESCE(error, '') FROM ticks
		 WHERE project_name = ? AND completed_at IS NOT NULL
		 ORDER BY completed_at DESC LIMIT 1`, project).Scan(&reason, &errText)
	if err != nil {
		return FailureCauseWork, false
	}
	return failureCause(reason, errText), true
}

// loadHostFailureLanes returns the set of enabled lanes whose last tick
// FAILED with a HOST-caused signature — one grouped query per evaluation
// pass, keyed by lane name. A lane absent from the map (lookup failed, no
// signature, or work-caused) paces on its full effective cooldown, exactly
// as before this fix. Callers must treat the result as read-only.
// SCHED-GAP-17093: 'timeout' is part of the infra class. SCHED-GAP-17089 made
// an infra-class failure requeue instead of consuming the cadence, but this
// query only selected lanes whose last tick was stamped 'failed' — a lane
// whose last terminal tick was a TIMEOUT (the 3h tick-deadline wall, the same
// tick/tool deadline signature failureCause already classifies as HOST) never
// entered the set, so it paced on its full cooldown exactly as before 17089.
// The status predicate now admits both terminal shapes; the cause filter below
// is unchanged, so a WORK-caused timeout still falls through to full cooldown.
func loadHostFailureLanes(db *sql.DB) map[string]bool {
	host := make(map[string]bool)
	if db == nil {
		return host
	}
	rows, err := db.Query(
		`SELECT t.project_name, t.failure_reason, COALESCE(t.error, '')
		 FROM ticks t
		 WHERE t.project_name IN (
		     SELECT name FROM projects
		     WHERE enabled = 1 AND COALESCE(last_tick_status, '') IN ('failed', 'timeout')
		 ) AND t.completed_at IS NOT NULL
		 GROUP BY t.project_name
		 HAVING t.completed_at = MAX(t.completed_at)`)
	if err != nil {
		// Fail closed: no lane is shortened, pre-17036 behavior everywhere.
		log.Printf("FAILURE-CAUSE: host-signature lookup failed (fail-closed to full cooldown): %v", err)
		return host
	}
	defer rows.Close()
	for rows.Next() {
		var name, reason, errText string
		if err := rows.Scan(&name, &reason, &errText); err != nil {
			continue
		}
		if failureCause(reason, errText) == FailureCauseHost {
			host[name] = true
		}
	}
	return host
}

// noteFailureCausePacing logs the first pass that defers a lane on its
// host-caused short floor at a given lane/floor transition — the packers run
// every few seconds, so the operator line is deduped like noteNoopPacing's.
var (
	failureCausePacingMu   sync.Mutex
	failureCausePacingSeen = map[string]time.Duration{}
)

// noteFailureCausePacing logs the host-caused deferral with the reason
// naming the cause, once per (lane, floor) transition.
func noteFailureCausePacing(lane string, floor time.Duration) {
	failureCausePacingMu.Lock()
	prev, seen := failureCausePacingSeen[lane]
	failureCausePacingSeen[lane] = floor
	failureCausePacingMu.Unlock()
	if seen && prev == floor {
		return
	}
	log.Printf("FAILURE-CAUSE: %s deferred — host-caused failure (gateway/tool-timeout signature), pacing on the short floor %.0fs (not the full effective cooldown)",
		lane, floor.Seconds())
}
