package scheduler

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/coding-hermes/scheduler/internal/database"
)

// SCHED-GAP-091 — session resume-after-restart (Bane 2026-09-01):
// when the gateway drops or the daemon restarts, in-flight sessions must be
// RESUMABLE, not lost. Four pieces:
//
//  1. DROP DETECTION — every path that terminates a previously-live running
//     tick because its OWNER is gone (gateway drain timeout, daemon crash
//     startup reap, zombie heartbeat reap) stamps the tick row
//     orphaned_at + orphan_reason alongside its terminal status.
//  2. ORPHAN SCAN — on gateway health-return (daemon startup with a live
//     gateway, or the existing reconnect flip in evaluate), find orphaned
//     ticks whose project work is still incomplete.
//  3. THE NUDGE — re-queue the tick with a CONTINUATION prompt ("you were
//     doing X — continue") instead of a cold restart. The re-spawn rides
//     the normal slot pool (SpawnEnqueued), so completion, delivery,
//     timeout, and the idempotence guard are all inherited.
//  4. IDEMPOTENCE / BUDGET — the guard already checks tree state before
//     commit, so a resumed session cannot double-commit. Nudges are capped
//     at MaxNudgesPerTick per tick row: beyond the cap the tick gets a
//     needs-human event instead of another resurrection (anti
//     zombie-resurrection — the fleet has 29k reasons to fear zombie loops).

// MaxNudgesPerTick caps continuation re-spawns per tick row. Beyond this,
// the tick is failed into needs-human (HIGH event) instead of re-spawned.
const MaxNudgesPerTick = 2

// Orphan reasons — which drop path stamped the row.
const (
	// OrphanReasonDrainTimeout: graceful-shutdown drain expired with the
	// tick still in flight (loop.Stop → abortInFlightTicks).
	OrphanReasonDrainTimeout = "drain_timeout"
	// OrphanReasonStartupReap: daemon (re)started and found the tick's
	// owner gone — dead pid or stale gateway heartbeat
	// (cleanDanglingOnStartup).
	OrphanReasonStartupReap = "startup_reap"
	// OrphanReasonZombieReap: the 60s reaper found a live-daemon tick whose
	// pid/heartbeat died (reapZombies).
	OrphanReasonZombieReap = "zombie_reap"
)

// inFlightOrphanReasons is the CLOSED vocabulary of drop paths that prove a
// tick was interrupted IN FLIGHT — the row was running/queued when its owner
// went away. It is the entitlement evidence for the SCHED-GAP-1666 (c)
// continuity bypass: startup resume admits only a lane whose orphan row
// carries one of these marks, because only then is re-spawning the tick a
// CONTINUITY event rather than a cadence reset.
var inFlightOrphanReasons = []string{
	OrphanReasonStartupReap,
	OrphanReasonDrainTimeout,
	OrphanReasonZombieReap,
	OrphanReasonOperatorRestart,
}

// isInFlightInterruption reports whether an orphan row's drop reason is part
// of the in-flight vocabulary above. A row with an empty or unknown reason
// carries no evidence that a tick was interrupted mid-run, so the resume scan
// (and the shared cooldown gate's continuity bypass) treats it as NOT
// resumable — SCHED-GAP-1666 (c).
func isInFlightInterruption(reason string) bool {
	for _, r := range inFlightOrphanReasons {
		if r == reason {
			return true
		}
	}
	return false
}

// inFlightOrphanReasonSQL renders the closed vocabulary as a SQL IN list
// (single-quoted, comma-separated). Built from the Go constants so the
// scanner and the entitlement check can never drift apart.
func inFlightOrphanReasonSQL() string {
	var b strings.Builder
	for i, r := range inFlightOrphanReasons {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString("'")
		b.WriteString(r)
		b.WriteString("'")
	}
	return b.String()
}

// orphanedTick is one resumable tick row selected by orphansToResume.
type orphanedTick struct {
	id             string
	project        string
	sessionID      string
	nudgeCount     int
	prompt         string
	reason         string
	selectedRowIDs string
}

// stampOrphaned marks one tick row as orphaned at its terminal transition.
// reason records the drop path; it is shown in the continuation prompt and
// the resume HIGH event. Best-effort: a failed stamp is logged, never
// blocks the terminal transition itself.
func (l *Loop) stampOrphaned(tickID, reason string) {
	_, err := l.db.Exec(
		`UPDATE ticks SET orphaned_at = ?, orphan_reason = ? WHERE id = ?`,
		l.clock().Now().Format(time.RFC3339), reason, tickID)
	if err != nil {
		log.Printf("RESUME: stamp orphaned tick %s (%s): %v", tickID, reason, err)
	}
}

// orphansToResume selects resumable orphaned ticks: orphaned rows that are
// terminal AND whose project has NO queued/running tick right now (the
// project's work is genuinely stalled, not merely between ticks). Selection
// is fully consumed before any UPDATE — SQLite single-writer discipline.
// The project prompt is joined in so the continuation prompt can carry the
// project's original instructions (state snapshot inside the nudge).
func (l *Loop) orphansToResume(ctx context.Context) []orphanedTick {
	// SCHED-GAP-1666 (c): startup resume is a CONTINUITY event, never a
	// cadence reset. Only a row the previous instance left running/queued —
	// i.e. one carrying an in-flight drop reason — is eligible. A row marked
	// orphaned without that mark is not evidence of an interrupted tick, so
	// re-spawning it would be a fresh admission the lane's cooldown never
	// sanctioned.
	rows, err := l.db.QueryContext(ctx, `
SELECT t.id, t.project_name, COALESCE(t.session_id, ''), t.nudge_count,
       COALESCE(t.orphan_reason, ''), COALESCE(t.selected_row_ids, ''), COALESCE(p.prompt, '')
FROM ticks t
JOIN projects p ON p.name = t.project_name
WHERE t.orphaned_at IS NOT NULL
  AND t.status IN ('failed','timeout','aborted')
  AND t.nudge_count < ?
  AND COALESCE(t.orphan_reason, '') IN (`+inFlightOrphanReasonSQL()+`)
  AND p.enabled = 1
  AND NOT EXISTS (
      SELECT 1 FROM ticks r
      WHERE r.project_name = t.project_name AND r.status IN ('queued','running'))`,
		MaxNudgesPerTick)
	if err != nil {
		log.Printf("RESUME: orphan-scan query failed: %v", err)
		return nil
	}
	defer rows.Close()
	var out []orphanedTick
	for rows.Next() {
		var o orphanedTick
		if err := rows.Scan(&o.id, &o.project, &o.sessionID, &o.nudgeCount, &o.reason, &o.selectedRowIDs, &o.prompt); err != nil {
			continue
		}
		out = append(out, o)
	}
	return out
}

// buildContinuationPrompt assembles the nudge prompt for an orphaned tick:
// the project's own foreman prompt (namespace default / append / replace
// is NOT re-resolved here — p.prompt is the project-level prompt; the base
// buildForemanPrompt rules re-apply through the normal spawn path via the
// Prompt field) plus the continuation preamble. The preamble says WHAT
// happened (gateway drop), WHICH tick is being continued, and — when the
// gateway recorded a session — its id, so the resumed foreman can inspect
// its previous session state instead of re-exploring.
func buildContinuationPrompt(projectPrompt, tickID, sessionID, reason string) string {
	var b strings.Builder
	b.WriteString("[SCHEDULER RESUME: your previous session for tick " + tickID)
	b.WriteString(" was interrupted (gateway drop: " + reason + "). ")
	b.WriteString("This is a CONTINUATION, not a restart — check the worktree, git log, and board for work your previous session already committed before picking a task; do not redo completed work.")
	if sessionID != "" {
		b.WriteString(" Previous session id: " + sessionID + ".")
	}
	b.WriteString("]\n")
	if projectPrompt != "" {
		b.WriteString(projectPrompt)
		b.WriteString("\n")
	}
	return b.String()
}

// bumpNudgeCount increments the tick's nudge counter. Returns the new count.
func (l *Loop) bumpNudgeCount(tickID string) int {
	if _, err := l.db.Exec(
		`UPDATE ticks SET nudge_count = nudge_count + 1 WHERE id = ?`, tickID); err != nil {
		log.Printf("RESUME: bump nudge_count tick %s: %v", tickID, err)
	}
	var n int
	_ = l.db.QueryRow(`SELECT nudge_count FROM ticks WHERE id = ?`, tickID).Scan(&n)
	return n
}

// stampResumedAfterAbort marks the fresh attempt (SCHED-GAP-17022): the
// resumed row records resumed_after_abort=1 and the aborted tick it resumed
// from, so "which fresh attempt resumed which abort" is a per-tick query on
// the row, not a log line. Best-effort by the observability convention: the
// caller invokes it only after lifecycle.Enqueue created the row.
func (l *Loop) stampResumedAfterAbort(tickID, fromTickID string) {
	if _, err := l.db.Exec(
		`UPDATE ticks SET resumed_after_abort = 1, resumed_from_tick = ? WHERE id = ?`,
		fromTickID, tickID); err != nil {
		log.Printf("RESUME: stamp resumed_after_abort tick %s: %v", tickID, err)
	}
}

// resumeOrphans is the orphan scan + nudge. Callers invoke it when the
// gateway is healthy again (daemon startup, or the reconnect flip in
// evaluate): it re-verifies gateway health itself (fail-safe — a dead
// gateway must not trigger spawns), scans for resumable orphans, and
// re-queues each through SpawnEnqueued so the nudge inherits the slot
// pool's completion/delivery/timeout handling. Ticks beyond the nudge cap
// never reach this scan; ticks whose resumed spawn errors get a HIGH
// needs-human event so the drop is visible instead of silent.
func (l *Loop) resumeOrphans(trigger string) {
	if l.spawner == nil || !l.spawner.GatewayAvailable() {
		return
	}
	l.mu.RLock()
	simulate, noDeliver := l.simulate, l.noDeliver
	l.mu.RUnlock()
	if simulate {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	orphans := l.orphansToResume(ctx)
	if len(orphans) == 0 {
		return
	}

	// SCHED-GAP-142: the nudge path spawns WITHOUT the packer, so it used to
	// ignore the per-namespace concurrency cap entirely. Observed on the
	// 2026-09-17 restart: three orphaned <project>-sync ticks were re-nudged
	// in the same pass against duckbrain-sync's max_concurrent=1, and because
	// they took global slots immediately no qa/pm/dogfood lane got one.
	// Admission here must honour the same cap the packer enforces
	// (packer_select.go:276). A candidate that does not fit is SKIPPED this
	// pass — not enqueued, so no stranded 'queued' row and no nudge is
	// consumed; the next trigger (or the packer) picks it up once a slot
	// frees. The pool-side gate (G7 placement) stays the backstop for the
	// non-packer spawn paths; this keeps the boot burst inside the caps.
	admitted := make(map[string]int)
	capacity := make(map[string]int)
	// SCHED-GAP-1666: the pool dedups by LANE (tryReserve), so a second
	// orphan of the same lane inside one pass would be refused by the pool
	// AFTER its nudge row was enqueued — a stranded 'queued' row that nothing
	// in this process dispatches (measured in the 7-day simulation: a lane
	// interrupted twice had both rows offered in the same pass). Mirror
	// Loop.SpawnNow's pre-check instead: one nudge per lane per pass, the
	// other orphan stays untouched for the next trigger.
	resumedLane := make(map[string]bool)

	// Project rows are re-fetched fresh (Workdir/chain config may have
	// changed while the tick was orphaned) — GetProject, never a stale
	// join snapshot.
	resumed := 0
	for _, o := range orphans {
		proj, err := database.GetProject(ctx, l.db, o.project)
		if err != nil {
			log.Printf("RESUME: orphaned tick %s: project %s gone: %v", o.id, o.project, err)
			continue
		}
		nsID := ""
		if proj.NamespaceID != nil {
			nsID = *proj.NamespaceID
		}
		// SCHED-GAP-1666: never spend a nudge on a lane this pass already
		// admitted (or one the pool is still holding) — the pool would refuse
		// the spawn and strand the row we just enqueued.
		if resumedLane[o.project] || l.slotPool.RunningSet()[o.project] {
			log.Printf("RESUME: skipping orphaned tick %s (project %s) — lane already admitted or holding a slot this pass; no nudge consumed, no row enqueued",
				o.id, o.project)
			continue
		}
		if nsID != "" {
			cap, ok := capacity[nsID]
			if !ok {
				cap = l.namespaceCap(ctx, nsID)
				capacity[nsID] = cap
			}
			if cap > 0 {
				inflight := l.namespaceInflight(ctx, nsID)
				if !nudgeAdmissionOpen(cap, inflight, admitted[nsID]) {
					log.Printf("RESUME: deferring orphaned tick %s (project %s) — namespace %s at cap %d (%d in flight, %d admitted this pass)",
						o.id, o.project, nsID, cap, inflight, admitted[nsID])
					continue
				}
			}
		}

		// SCHED-GAP-146: the LOAD gate is consulted inside SlotPool.spawn —
		// BELOW this loop — so a nudge it defers has already been enqueued
		// and has already spent a nudge. The row is then stranded 'queued':
		// nothing in this process dispatches an existing row, and the
		// stranded row makes THIS scan skip the orphan forever (the
		// NOT EXISTS clause in orphansToResume sees it as in-flight) while
		// SpawnNow 409s the project. Check the gate HERE, with the same
		// predicate the pool uses, exactly as the cap is checked above:
		// SKIP this pass, consume nothing, and let the next trigger
		// (gateway flip, restart, or the packer's own pick) resume it once
		// load drops. Measured consequence of not doing this (probe,
		// 2026-09-18): nudge_count 0→1 and a 'queued' nudge row that never
		// left the queue, even after the gate reopened.
		admission := projectLoadDecision(l.db, nsID, o.project)
		if !admission.allow {
			l1, _ := currentLoad1m()
			log.Printf("RESUME: deferring orphaned tick %s (project %s) — load gate active for namespace %q (load %.2f >= threshold %.2f); no nudge consumed",
				o.id, o.project, nsID, l1, loadGateThreshold())
			continue
		}

		// SCHED-GAP-1666 (a)/(c): the SAME shared admission predicate the
		// packer applies decides whether the nudge may be spent. The resume
		// entry claims the ONE bypass this path is entitled to — continuity
		// for a tick the previous instance left running/queued — and the
		// predicate validates that claim against the row's in-flight mark
		// (isInFlightInterruption). A lane whose cooldown has not elapsed and
		// whose tick was NOT interrupted in flight is DEFERRED here, before
		// the nudge is consumed: no row, no nudge, no failure, and — the
		// defect this closes — no admission a restart never earned.
		if dec, ok := l.effectiveCooldownGate(cooldownGateCall{
			Project:            o.project,
			Bypass:             CooldownBypassInFlightContinuity,
			InFlightContinuity: isInFlightInterruption(o.reason),
		}); ok && dec.Defer {
			log.Printf("RESUME: deferring orphaned tick %s (project %s) — shared cooldown gate: %s (remaining=%.0fs of %.0fs, reason=%s, in_flight=%t); no nudge consumed",
				o.id, o.project, dec.Reason, dec.RemainingS, dec.EffectiveS, o.reason, isInFlightInterruption(o.reason))
			continue
		}

		count := l.bumpNudgeCount(o.id)
		tickID := fmt.Sprintf("%s-nudge%d", o.id, count)
		// Enqueue the nudge row BEFORE SpawnEnqueued — the pool's spawn
		// body only transitions queued→running (StartRunning) and the
		// completion UPDATE no-ops on a missing row, so without this the
		// nudge tick would be invisible in /ticks and never terminal.
		packed, err := l.packedProjectFrom(*proj)
		if err != nil {
			log.Printf("RESUME: classify nudge tick %s: %v", tickID, err)
			continue
		}
		packed.loadAdmission = admission
		if err := l.lifecycle.Enqueue(o.project, tickID); err != nil {
			log.Printf("RESUME: enqueue nudge tick %s: %v", tickID, err)
			continue
		}

		// Operator-aborted ticks are fresh attempts, not in-place session
		// replays. Preserve the worker worktree and let duplicate-dispatch
		// checks re-check it before spawning; only the board selection is
		// carried forward as a deterministic note.
		packed.Prompt = buildContinuationPrompt(o.prompt, o.id, o.sessionID, o.reason)
		packed.PromptMode = "append"
		if o.reason == OrphanReasonOperatorRestart {
			// SCHED-GAP-17022: the fresh attempt re-selects EXACTLY the
			// persisted row ids BEFORE any fresh board discovery — the
			// prompt orders it, and the carry-forward below makes the
			// fresh tick's own selection receipt the same ids, so a second
			// abort re-selects the same set instead of re-discovering.
			packed.Prompt += "\nRESUME: resumed_after_abort; this is a fresh attempt. Re-select the persisted dispatched rows first, before any fresh board discovery; re-check existing worker worktrees, and do not duplicate a live worker."
			if o.selectedRowIDs != "" {
				packed.Prompt += " Persisted selected row ids: " + o.selectedRowIDs + " — re-select exactly these before fresh discovery."
			}
			packed.ResumeSelectedRowIDs = o.selectedRowIDs
			// The durable record: the fresh row itself marks that it is a
			// post-abort resume, and of which aborted tick. Best-effort —
			// the row exists (enqueued above); a failed stamp is logged and
			// costs nothing but the audit trail.
			l.stampResumedAfterAbort(tickID, o.id)
		}
		// SCHED-GAP-157: the orphan-resume entry point stamps the startup
		// nudge source, so the re-queued row records that it exists
		// because of the boot/reconnect resume scan — and its admit_reason
		// names the resume decision.
		l.SetNudgeSource(NudgeSourceStartup)
		l.slotPool.SpawnEnqueued(packed, tickID, l.clock().Now(), noDeliver, l.db)
		resumed++
		admitted[nsID]++
		resumedLane[o.project] = true
		log.Printf("RESUME: nudged orphaned tick %s (project %s, reason=%s, nudge %d/%d) as %s",
			o.id, o.project, o.reason, count, MaxNudgesPerTick, tickID)
		details := map[string]any{
			"project": o.project, "tick_id": o.id, "nudge_tick_id": tickID,
			"reason": o.reason, "nudge_count": count, "trigger": trigger,
		}
		// SCHED-GAP-17022: the post-abort resume names itself in the event
		// too — a json_extract query on details finds every fresh attempt,
		// with the exact row ids it was told to re-select.
		if o.reason == OrphanReasonOperatorRestart {
			details["resumed_after_abort"] = true
			details["row_ids"] = o.selectedRowIDs
		}
		l.EmitHighEvent("resume", fmt.Sprintf(
			"orphaned tick resumed — project %s tick %s re-nudged (%s, attempt %d/%d)",
			o.project, o.id, o.reason, count, MaxNudgesPerTick), details)
	}
	if resumed > 0 {
		log.Printf("RESUME: %d orphaned tick(s) re-nudged after gateway recovery (%s)", resumed, trigger)
	}
}

// nudgeAdmissionOpen reports whether a namespace may admit ONE more nudge in
// this pass: cap <= 0 means unlimited, otherwise in-flight + already-admitted
// this pass must stay below the cap. SCHED-GAP-142 — the same arithmetic the
// packer applies to its own selections.
func nudgeAdmissionOpen(cap, inflight, admittedThisPass int) bool {
	return cap <= 0 || inflight+admittedThisPass < cap
}

// namespaceCap returns a namespace's max_concurrent (0 = unlimited / unknown).
// Used by the orphan-nudge admission check (SCHED-GAP-142); the packer reads
// the same column from its namespace snapshot.
func (l *Loop) namespaceCap(ctx context.Context, nsID string) int {
	var cap int
	err := l.db.QueryRowContext(ctx, `SELECT max_concurrent FROM namespaces WHERE id = ?`, nsID).Scan(&cap)
	if err != nil {
		// Fail OPEN on a read error: the nudge path is a recovery path, and a
		// missing/renamed namespace must not silently freeze orphan recovery.
		log.Printf("RESUME: namespace %s cap lookup failed (%v) — treating as unlimited", nsID, err)
		return 0
	}
	if cap < 0 {
		return 0
	}
	return cap
}

// namespaceInflight counts a namespace's ticks that hold or will hold a slot:
// status 'running' (in flight now) plus 'queued' (enqueued and awaiting a slot,
// including the nudges this pass already enqueued). Both must count, or a burst
// of same-pass admissions could still exceed the cap.
func (l *Loop) namespaceInflight(ctx context.Context, nsID string) int {
	var n int
	err := l.db.QueryRowContext(ctx, `
SELECT COUNT(*) FROM ticks t
JOIN projects p ON p.name = t.project_name
WHERE p.namespace_id = ? AND t.status IN ('queued','running')`, nsID).Scan(&n)
	if err != nil {
		log.Printf("RESUME: namespace %s inflight count failed: %v", nsID, err)
		return 0
	}
	return n
}

// resumeNeedsHuman reports orphaned ticks that exceeded the nudge cap (or
// belong to a disabled project) — they are visible as HIGH events, never
// silently resurrected. Runs alongside resumeOrphans on the same triggers.
func (l *Loop) resumeNeedsHuman(trigger string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rows, err := l.db.QueryContext(ctx, `
SELECT t.id, t.project_name, t.nudge_count, COALESCE(t.orphan_reason, ''), p.enabled
FROM ticks t
JOIN projects p ON p.name = t.project_name
WHERE t.orphaned_at IS NOT NULL AND t.status IN ('failed','timeout','aborted')
  AND (t.nudge_count >= ? OR p.enabled = 0)
  AND NOT EXISTS (
      SELECT 1 FROM ticks r
      WHERE r.project_name = t.project_name AND r.status IN ('queued','running'))`,
		MaxNudgesPerTick)
	if err != nil {
		log.Printf("RESUME: needs-human scan failed: %v", err)
		return
	}
	defer rows.Close()
	type nh struct {
		id      string
		project string
		count   int
		reason  string
		enabled bool
	}
	var out []nh
	for rows.Next() {
		var n nh
		if err := rows.Scan(&n.id, &n.project, &n.count, &n.reason, &n.enabled); err != nil {
			continue
		}
		out = append(out, n)
	}
	for _, n := range out {
		why := fmt.Sprintf("nudge cap %d/%d reached", n.count, MaxNudgesPerTick)
		if !n.enabled {
			why = "project disabled"
		}
		l.EmitHighEvent("resume", fmt.Sprintf(
			"orphaned tick needs human — project %s tick %s not resumed (%s)",
			n.project, n.id, why),
			map[string]any{
				"project": n.project, "tick_id": n.id, "reason": n.reason,
				"nudge_count": n.count, "why": why, "trigger": trigger,
			})
	}
}

// packedProjectFrom maps a database.Project to a PackedProject for resume
// spawns — the same field set SpawnNow builds, plus the prompt fields the
// normal eval path carries (the continuation preamble rides Prompt with
// PromptMode=replace).
func (l *Loop) packedProjectFrom(p database.Project) (PackedProject, error) {
	class, err := l.laneClassForProject(p)
	if err != nil {
		return PackedProject{}, err
	}
	return PackedProject{
		LaneClass:        class,
		Name:             p.Name,
		Priority:         float64(p.Priority),
		Weight:           p.Weight,
		Workdir:          p.Workdir,
		RepoURL:          p.RepoURL,
		Command:          p.Command,
		Model:            p.Model,
		Provider:         p.Provider,
		FallbackModel:    p.FallbackModel,
		FallbackProvider: p.FallbackProvider,
		NoGlobalFallback: p.NoGlobalFallback,
		ModelChain:       p.ModelChain,
		IdleModel:        p.IdleModel,
		IdleProvider:     p.IdleProvider,
		WorkerModel:      p.WorkerModel,
		WorkerProvider:   p.WorkerProvider,
		GatewayKey:       p.GatewayKey,
		Deliver:          p.Deliver,
		DeliverMode:      p.DeliverMode,
		Prompt:           p.Prompt,
		PromptMode:       p.PromptMode,
		// SCHED-GAP-111: thread the namespace id so resume spawns also
		// resolve the wave deadline (S12 §4.3 applies to every spawn).
		NamespaceID: nsIDOf(p),
		// SCHED-GAP (2026-11-09): the recovery path must carry the lane's
		// routing policy like the manual spawn path does — without it a
		// wave-recovery tick silently downgrades a routing_mode=fixed lane
		// to router mode and the project's model pin is ignored.
		RoutingMode: p.RoutingMode,
	}, nil
}

// resumeOrphansAtStartup runs once from Loop.Run before the event loop
// starts: if the daemon booted with a live gateway (restart AFTER a gateway
// drop), any orphaned ticks from before the restart are re-nudged
// immediately instead of waiting for the first reconnect flip.
func (l *Loop) resumeOrphansAtStartup() {
	l.resumeOrphans("startup")
	l.resumeNeedsHuman("startup")
}
