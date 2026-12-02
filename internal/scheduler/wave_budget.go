package scheduler

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"strings"

	"github.com/coding-hermes/scheduler/internal/database"
)

// ── WAVE_BUDGET — namespace cap minus live depth (owner ruling 2026-11-30) ──
//
// The load dimension NEVER decides wave depth. The load gate exists to bound
// how many FOREMEN run at once (admission, SCHED-GAP-125); it must not shrink
// the fan-out inside one foreman's tick.
//
//	Owner ruling, 2026-11-30: "Don't let the load stuff decide how far we
//	scale out — it is only there to limit the number of foreman, not what
//	the foreman does."
//
// This REPEALS SCHED-GAP-170's load-scaled budget (the 2026-09-19
// 1-worker-per-spare-load-point rule). Measured cost of that clamp: on
// 2026-11-30 a host at load ~15/16 shrank a cap-12 namespace to WAVE_BUDGET
// 1–3 on every spawn, which made waves structurally impossible while the
// foreman prompts mandated them — zero waves for the whole post-restart
// window.
//
// The budget is now exactly:
//
//	budget = wave_workers_cap − live_depth   (clamped at 0, never negative)
//
// with the packer-shed (project.WaveSerial, a live wave in flight at pack
// time) still forcing 0. The board half of the old ruling survives as
// composition doctrine: the foreman must only wave MUTUALLY INDEPENDENT
// rows (no depends_on edges, disjoint file sets) — enforced by the foreman
// skill + namespace prompt, and the WAVE_BUDGET line carries the explicit
// "independent rows only" reminder.

// SetWaveLoadCeiling is retained as an inert compatibility shim: the load
// dimension no longer participates in wave depth (owner ruling 2026-11-30).
// Kept so schedulerd's load-gate wiring compiles unchanged; the value is
// stored but never consulted by the budget arithmetic.
func SetWaveLoadCeiling(threshold float64) {}

// waveBudgetLine renders the single line the composition layer appends to
// the foreman prompt. The EXACT injected line is:
//
//	WAVE_BUDGET: <n> — max concurrent wave workers this tick (0 = serial tick, do not compose a wave).
//
// Semantics: n = wave_workers_cap(namespace) - live_wave_depth(namespace),
// clamped at 0 (never negative). live_wave_depth is SUM(worker_count) over
// the namespace's RUNNING ticks (database.CountRunningWorkersByNamespace).
// n = 0 means "serial tick — do not compose a wave this tick": the foreman
// runs its usual one-task tick with no wave members. The line is ABSENT —
// and the prompt stays byte-identical to the pre-113 builder — for projects
// with no namespace or a namespace whose wave_workers_cap is 0 (unlimited;
// default-off per spec §15). The line always lands on its own line at the
// end of the prompt, after the dynamic workdir/worker-model footer, so a
// prompt_mode="replace" project prompt cannot lose it.
//
// SCHED-GAP-170 REPEALED (owner ruling 2026-11-30): the load-aware ceiling
// no longer participates — n is exactly cap − depth (or 0 on shed).
func waveBudgetLine(n int) string {
	return fmt.Sprintf("WAVE_BUDGET: %d — max concurrent wave workers this tick (0 = serial tick, do not compose a wave).", n)
}

// waveBudgetReminder is appended with the budget line: composition doctrine.
const waveBudgetReminder = "Compose from MUTUALLY INDEPENDENT board rows only (no depends_on edges, disjoint files)."

// namespaceWaveConfig loads wave_enabled + wave_workers_cap for one
// namespace (SCHED-GAP-17095: the switch and the cap are read TOGETHER so
// the budget arithmetic can honor the operator's opt-out — wave injection
// never keys on the cap alone again). Single PK lookup per spawn — the
// same perf class as SCHED-GAP-111's waveNamespace (spec §14: serial
// fleets pay nothing; a capped namespace pays one SELECT next to the
// gateway HTTP call it bounds). ok=false for an empty namespace id,
// unknown namespaces, and DB errors (logged) — every miss means "inject
// nothing", the fail-open default-off answer.
func (s *Spawner) namespaceWaveConfig(ctx context.Context, namespaceID string) (enabled bool, wcap int, ok bool) {
	if namespaceID == "" {
		return false, 0, false
	}
	var enabledInt int
	err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(wave_enabled, 0), COALESCE(wave_workers_cap, 0) FROM namespaces WHERE id = ?`,
		namespaceID).Scan(&enabledInt, &wcap)
	if err == sql.ErrNoRows {
		return false, 0, false
	}
	if err != nil {
		log.Printf("WARN: wave config lookup for namespace %q failed (%v) — WAVE_BUDGET not injected this tick", namespaceID, err)
		return false, 0, false
	}
	return enabledInt != 0, wcap, true
}

// waveBudget resolves the WAVE_BUDGET figure for one spawn (the composition
// layer's single resolution site). Returns (n, inject):
//
//   - inject=false — no namespace, config lookup miss, or a live-depth
//     query error: the scheduler has no trustworthy cap signal, so it
//     injects NOTHING (unlimited, today's behavior). Fail-open matches §15.
//   - inject=true, n>0 — the namespace's remaining wave worker budget.
//   - inject=true, n=0 — serial tick: the flag opt-out (SCHED-GAP-17095:
//     wave_enabled=false), the cap exhausted by live depth (n clamped at 0,
//     never negative), or the admission layer already shed the namespace
//     (project.WaveSerial, set by the packer when a live wave was in flight
//     at pack time — wave-enabled namespaces only). The pack-time shed
//     decision is authoritative and deliberately coarse (§6.2: consistent
//     with SCHED-GAP-103's tick-boundary discipline) — the spawn does NOT
//     re-read live depth to un-shed itself, because a wave completing
//     between pack and spawn must not open a second-wave race.
//
// SCHED-GAP-17095 CONTRACT (the one the tests pin): namespaces.wave_enabled
// is authoritative in the spawn/packer path. false + cap>0 → WAVE_BUDGET: 0
// plus exactly one WAVE-OFF log line naming the flag and the namespace (an
// operator must be able to opt OUT of waves without clearing the cap).
// false + cap 0 (the legacy default-off row) → inject NOTHING, prompt
// byte-identical — the default-off fleet never changes. true/omitted-at-
// create (SCHED-GAP-17094 default-on) → the cap−depth arithmetic below.
//
// SCHED-GAP-170: after the depth arithmetic there is NO load scaling (owner
// ruling 2026-11-30) — n is exactly cap − depth (or 0 on shed).
//
// A serial tick (n=0 due to the flag, the cap or the shed) logs its one
// WAVE-OFF / WAVE-SHED line so the forced serial tick is observable.
func (s *Spawner) waveBudget(project PackedProject) (n int, inject bool) {
	if project.WaveSerial {
		log.Printf("WAVE-SHED: %s namespace=%s WAVE_BUDGET: 0 (packer shed — live wave in flight at pack time) — serial tick",
			project.Name, project.NamespaceID)
		return 0, true
	}
	enabled, wcap, ok := s.namespaceWaveConfig(context.Background(), project.NamespaceID)
	if !ok {
		return 0, false // no namespace row → inject NOTHING
	}
	if !enabled {
		if wcap > 0 {
			// SCHED-GAP-17095: the operator's opt-out is authoritative.
			// Inject the serial budget (the foreman's composition
			// instruction) and name the flag exactly once per spawn.
			log.Printf("WAVE-OFF: %s namespace=%s wave_enabled=false cap=%d — waves opted out; WAVE_BUDGET: 0 (serial tick)",
				project.Name, project.NamespaceID, wcap)
			return 0, true
		}
		return 0, false // legacy default-off (flag false, cap 0): byte-identical, inject NOTHING
	}
	if wcap <= 0 {
		return 0, false // wave_workers_cap = 0 → unlimited → inject NOTHING
	}
	depth, err := database.CountRunningWorkersByNamespace(context.Background(), s.db, project.NamespaceID)
	if err != nil {
		log.Printf("WARN: live wave depth for namespace %q failed (%v) — WAVE_BUDGET not injected this tick", project.NamespaceID, err)
		return 0, false
	}
	n = wcap - depth
	if n < 0 {
		n = 0 // clamp: never a negative budget
	}
	// Owner ruling 2026-11-30: NO load scaling. The load gate bounds how many
	// foremen run (admission); it never bounds how wide one foreman's tick
	// fans out. Budget is cap − depth, full stop.
	if n == 0 {
		log.Printf("WAVE-SHED: %s namespace=%s cap=%d live_depth=%d — cap forces a serial tick",
			project.Name, project.NamespaceID, wcap, depth)
	}
	return n, true
}

// buildSpawnPrompt assembles the foreman prompt for one spawn: the
// SCHED-GAP-078 body (namespace default_prompt + project append/replace +
// the dynamic tick-id/workdir/worker-model footer) plus, when the project's
// namespace is wave_enabled with wave_workers_cap > 0 (SCHED-GAP-17095: the
// flag is consulted first — false means no injection beyond the WAVE-OFF
// serial budget), the single WAVE_BUDGET line (S12 §6.2 composition layer).
// Namespaces without a cap — and every error path in waveBudget — return
// the body BYTE-IDENTICAL to buildForemanPrompt (asserted by test), so
// default-off fleets see zero prompt change.
//
// SCHED-GAP-114 (S12 §8.2 item 5): before any of that, the recover-before-
// dispatch check runs. When the project's workdir holds a wave manifest
// whose own tick row is terminal and whose finished_at is empty (the
// foreman died before closing its wave), this tick is a RECOVERY tick: the
// tick row is stamped wave_recovery=1 and a fenced recovery preamble is
// prepended (after the "[Scheduler tick: <id>]" linkage prefix) listing the
// unfinished worker set and instructing the foreman to recover it FIRST.
// Clean projects — no waves dir, no unfinished manifest — get the exact
// pre-114 prompt bytes (asserted by test). One recovery tick at a time:
// recovery rides the NORMAL tick (one slot, normal cooldown, §8.2 item 6);
// the scheduler never spawns an extra parallel recovery process.
func (s *Spawner) buildSpawnPrompt(project PackedProject, tickID string) string {
	prompt := buildForemanPrompt(project, tickID)
	if block := s.waveRecoveryBlock(project, tickID); block != "" {
		prefix := "[Scheduler tick: " + tickID + "] "
		prompt = prefix + "This is a WAVE RECOVERY tick — recover the unfinished wave below BEFORE dispatching any new work.\n\n" +
			block + "\n\n" + strings.TrimPrefix(prompt, prefix)
	}
	n, inject := s.waveBudget(project)
	if !inject {
		return prompt
	}
	return prompt + "\n" + waveBudgetLine(n)
}

// waveRecoveryBlock resolves the recovery preamble for one spawn (S12
// §8.2 item 5, SCHED-GAP-114). It scans <workdir>/.coding-hermes/waves/
// (bounded readdir, tolerant parse) for manifests whose tick row is
// terminal and whose finished_at is empty; on the first such manifest the
// tick row is stamped wave_recovery=1 (§9.1: set at spawn so the row
// records the recovery phase) and the rendered preamble block is returned.
// Returns "" — and touches nothing — for a clean project (no waves dir,
// no candidate manifest, empty workdir), which is what keeps the clean
// prompt byte-identical and the serial default-off fleet at zero cost.
func (s *Spawner) waveRecoveryBlock(project PackedProject, tickID string) string {
	if project.Workdir == "" {
		return ""
	}
	manifests := unfinishedWaveManifests(context.Background(), s.db, project.Workdir)
	if len(manifests) == 0 {
		return ""
	}
	// SCHED-GAP-1699: surface any preserved worker branch whose diff mixes
	// .coding-hermes/board/ with code — the preamble tells the foreman to
	// merge green branches, so the refusal must be named in the log FIRST.
	// Best-effort: never blocks the recovery spawn itself.
	branches := workerBranchesFromManifests(manifests)
	logBoardTouchingBranches(project.Workdir, project.Name, branches)
	// SCHED-GAP-1609: surface any preserved worker branch whose base
	// predates the current main tip — merging it would silently revert the
	// earlier same-wave merge. Same best-effort contract.
	logStaleWaveBranches(project.Workdir, project.Name, branches)
	if err := markTickWaveRecovery(context.Background(), s.db, tickID); err != nil {
		// Best-effort stamp: the preamble is the load-bearing half (the
		// foreman does the recovering); a failed flag only costs
		// observability, never the recovery itself.
		log.Printf("WARN [wave]: %v", err)
	}
	log.Printf("WAVE-RECOVERY: %s tick=%s — %d unfinished wave manifest(s): recovery tick, preamble injected",
		project.Name, tickID, len(manifests))
	return waveRecoveryPreamble(manifests)
}

// resolveWaveShed returns the per-cycle set of namespace IDs in
// "wave-shed" (S12 §6.2 item 3, admission layer — SCHED-GAP-113): every
// namespace with wave_enabled=true AND wave_workers_cap > 0 that currently
// has an in-flight tick with worker_count > 0. SCHED-GAP-17095: the flag
// gates the shed too — a wave_enabled=false namespace can never compose a
// wave, so it is never shed (its spawn resolves WAVE-OFF serial anyway, and
// the packer must not claim a shed that cannot happen). This is
// deliberately COARSER than the composition arithmetic — ANY live wave in a
// waving namespace sheds further waves there (the namespace's next ticks go
// serial), not just a depth-exhausting one. Consistent with SCHED-GAP-103:
// the scheduler sheds at tick boundaries, where it has authority, never
// mid-tick (§6.3).
//
// Cost (spec §14): zero queries while no namespace is BOTH wave-enabled and
// capped; otherwise ONE ListRunningWaves query (indexed over running ticks,
// the SCHED-GAP-112 status surface). A query error logs and returns nil —
// no shed this cycle (fail-open: scheduling continues exactly as before
// SCHED-GAP-113).
func resolveWaveShed(ctx context.Context, db *sql.DB, namespaces []database.Namespace) map[string]bool {
	anyWaving := false
	for _, ns := range namespaces {
		if ns.WaveEnabled && ns.WaveWorkersCap > 0 {
			anyWaving = true
			break
		}
	}
	if !anyWaving {
		return nil
	}
	waves, err := database.ListRunningWaves(ctx, db)
	if err != nil {
		log.Printf("WARN: wave shed scan failed (%v) — no namespace shed this cycle (fail-open)", err)
		return nil
	}
	shed := make(map[string]bool)
	for _, ns := range namespaces {
		if !ns.WaveEnabled || ns.WaveWorkersCap <= 0 {
			continue
		}
		for _, w := range waves {
			if w.NamespaceID == ns.ID && w.WorkerCount > 0 {
				shed[ns.ID] = true
				break
			}
		}
	}
	return shed
}
