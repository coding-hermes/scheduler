package database

import (
	"encoding/json"
	"fmt"
)

// Adaptive-cooldown built-in defaults (shared by the DB update layer, which
// normalizes rows when the feature is enabled, the TOML loader, and the
// scheduler runtime, which falls back to these when a column is 0).
// Semantics:
//
//   - floor:        the base cooldown a project resets to on ANY progress.
//     0 = unset (normalized to the cooldown_s in force at enable
//     time); for dynamic (cooldown_s = 0) projects it stays 0
//     and adaptive only tracks the streak, never escalates.
//   - ceiling:      escalation cap in seconds. When no explicit
//     cooldown_ceiling_s is set, the default is DERIVED as 8 × the
//     effective floor (ADV-R10) — the same shape as the fleet.toml 8×floor
//     pins. An explicit ceiling always wins. There is NO second hardcoded
//     default constant.
//   - threshold:    consecutive no-progress ticks before escalation begins.
//   - no_progress_ticks: live counter of the consecutive no-progress streak
//     (observable via the API; reset on any progress).
//   - board_rows_seen: last observed tasks.jsonl row count (-1 = never
//     observed) — the "new work" signal for injected board rows.
const (
	DefaultAdaptiveCooldownThreshold = 10
	AdaptiveUnseenBoardRows          = -1 // board_rows_seen sentinel: no baseline yet
)

// AdaptiveCeilingFloorMultiplier is the single authority for the derived
// default adaptive-cooldown ceiling: when a project has no explicit
// cooldown_ceiling_s, the cap is this multiple of the effective cooldown
// floor (ADV-R10). It matches the fleet.toml pin shape
// (cooldown_ceiling_s = 8 × cooldown_floor_s), so a project whose fleet
// entry loses its explicit ceiling derives the same cap the pins carry
// instead of parking at the retired weekly constant.
const AdaptiveCeilingFloorMultiplier = 8

// DefaultAdaptiveCooldownCeiling derives the default adaptive-cooldown
// ceiling for a project with the given floor: 8 × floor (ADV-R10). A
// non-positive floor yields 0 — nothing is derivable, and the runtime
// treats a 0 ceiling on a floorless project as "track the streak, never
// escalate" (callers that still need a bounded cap pass the live cooldown
// as the fallback base).
func DefaultAdaptiveCooldownCeiling(floorS int) int {
	if floorS <= 0 {
		return 0
	}
	return floorS * AdaptiveCeilingFloorMultiplier
}

// Project is a single managed codebase the scheduler may spawn ticks against.
// Field ordering matches the projects table column order for scan ergonomics.
type Project struct {
	Name             string  `json:"name"`               // PRIMARY KEY — also the DuckBrain project key
	RepoURL          string  `json:"repo_url"`           // git clone URL
	Workdir          string  `json:"workdir"`            // absolute path to the working copy on this host
	Weight           int     `json:"weight"`             // 1..100 — weight budget consumed per tick (default 10)
	Priority         int     `json:"priority"`           // 1..10 — base urgency multiplier (default 5)
	CooldownS        int     `json:"cooldown_s"`         // seconds between successive ticks (default 900)
	DecayRate        float64 `json:"decay_rate"`         // urgency decay rate (default 1.0)
	Model            string  `json:"model"`              // LLM model id passed to the spawned agent
	Provider         string  `json:"provider"`           // LLM provider id passed to the spawned agent
	FallbackModel    string  `json:"fallback_model"`     // optional: fallback model tier for the spawn chain (SCHED-GAP-064)
	FallbackProvider string  `json:"fallback_provider"`  // optional: fallback provider tier for the spawn chain (SCHED-GAP-064)
	NoGlobalFallback bool    `json:"no_global_fallback"` // true → skip the spawner-level (env) fallback tier entirely (SCHED-GAP-064)
	ModelChain       string  `json:"model_chain"`        // ordered list of "model@provider" hops (JSON array); empty = use model/provider + fallback_model/provider (SCHED-GAP-075)
	IdleModel        string  `json:"idle_model"`         // optional: idle-tick model tier, prepended to the spawn chain when the board has zero pending tasks (SCHED-GAP-065)
	IdleProvider     string  `json:"idle_provider"`      // optional: idle-tick provider tier (SCHED-GAP-065)
	DailyBudgetUSD   float64 `json:"daily_budget_usd"`   // per-UTC-day spend cap; <= 0 = unlimited (SCHED-GAP-066)
	WeeklyBudgetUSD  float64 `json:"weekly_budget_usd"`  // per-UTC-week spend cap (Monday 00:00 UTC reset); <= 0 = unlimited (SCHED-GAP-066)
	FinalBudgetUSD   float64 `json:"final_budget_usd"`   // one-time lifetime spend cap, never resets; <= 0 = unlimited (SCHED-GAP-066)
	WorkerModel      string  `json:"worker_model"`       // optional: suggested worker model (foreman can override)
	WorkerProvider   string  `json:"worker_provider"`    // optional: suggested worker provider (foreman can override)
	GatewayKey       string  `json:"gateway_key"`        // per-foreman Hermes gateway key; empty = use daemon's shared --gateway-key
	// SCHED-GAP-1712: the LANE tier of the gateway endpoint resolution.
	// Empty = inherit the lane's namespace, then the daemon's global URL.
	GatewayURL  string  `json:"gateway_url"`
	Command     string  `json:"command"`      // optional: custom spawn command (overrides default hermes chat)
	Prompt      string  `json:"prompt"`       // optional: extra foreman prompt text; appended to the namespace default_prompt unless PromptMode=replace (Bane 2026-08-27)
	PromptMode  string  `json:"prompt_mode"`  // "append" (default): project prompt appends to namespace default; "replace": project prompt replaces it entirely
	NamespaceID *string `json:"namespace_id"` // optional: FK → namespaces.id; NULL = unscheduled in namespace mode
	Deliver     string  `json:"deliver"`      // delivery target: platform:chat_id:thread_id (e.g. telegram:-1003310984808:12)
	// SCHED-GAP-1607: tick-report delivery mode — full (default) | file | link.
	// '' and unknown values resolve to full, so pre-1607 rows are unchanged.
	DeliverMode string `json:"deliver_mode"` // see scheduler.DeliverMode* constants
	// RoutingMode (Bane 2026-11-03): per-lane orchestration policy —
	// "fixed" pins this lane to its own model/provider and never consults
	// the router; "router" hands the decision to the router; "" inherits
	// the namespace, then the daemon default. Read back verbatim; the
	// spawn path normalises it and treats anything unrecognised as
	// inherit so a typo can never unpin a lane.
	RoutingMode string `json:"routing_mode"`
	// SCHED-GAP-1586: the name of the lane this lane is a satellite of.
	// '' = a primary/root lane. Arbitrary depth is allowed (a satellite may
	// itself have satellites); writes are cycle-checked (see
	// validateParentReference). NOT a FK: lane names are soft-deleted
	// (enabled=0) or purged (FK off), and a purged parent must not cascade
	// or block — dangling parents are read back verbatim and the resolver
	// (BuildLaneTree) treats a missing parent as a root child.
	Parent            string `json:"parent"`              // parent lane name; '' = primary/root lane
	Enabled           bool   `json:"enabled"`             // disabled projects are never scheduled
	CreatedAt         string `json:"created_at"`          // RFC3339 timestamp
	UpdatedAt         string `json:"updated_at"`          // RFC3339 timestamp
	LastTickStarted   string `json:"last_tick_started"`   // RFC3339 of most recent tick spawn; "" when never spawned
	LastTickCompleted string `json:"last_tick_completed"` // RFC3339 of most recent tick completion (any outcome); "" when never completed
	// SCHED-GAP-214 (migration v38): terminal status of the most recent
	// tick ("" = never ticked | completed | failed | timeout | deferred).
	// Stamped by lifecycle.Complete; read by the tasks-mode cooldown waiver
	// — a FAILED last tick stands the waiver down for one full cooldown.
	LastTickStatus string `json:"last_tick_status"`

	// SCHED-GAP-17089 (migration v96): the persistent count of CONSECUTIVE
	// infra-class (host-caused per the failure_cause.go single authority)
	// terminal tick failures. Stamped by lifecycle.Complete in the same
	// finalization UPDATE as last_tick_status: +1 on an infra-class
	// failed/timeout tick, reset to 0 by any completed tick or work-caused
	// terminal tick, untouched by aborted/deferred rows. Read by the
	// infra-requeue predicate: while the streak is below the 3-retry cap
	// the lane requeues at the head of the line instead of consuming its
	// cadence; at/after the cap it paces on normal cadence. Deliberately
	// NOT consecutive_failures (SCHED-GAP-143: FailureBackoff and
	// auto-disable read that counter). Not user-editable.
	InfraStreak int `json:"infra_streak"`

	// Disable provenance (GAP-044): who disabled the project, when, and
	// why. All empty when the project has never been disabled (or was
	// re-enabled). Written by every disable path (API pause/PUT/DELETE,
	// auto-disable) so fleet-state changes stay auditable.
	DisabledAt     string `json:"disabled_at"`     // RFC3339 when disabled; "" = enabled/never disabled
	DisabledBy     string `json:"disabled_by"`     // "api" | "api-pause" | "api-delete" | "auto-disable"
	DisabledReason string `json:"disabled_reason"` // human-readable why (failure stats for auto-disable)

	// ConsecutiveFailures counts consecutive SPAWN failures (gateway
	// unreachable, process start error). Incremented by Spawner.Spawn on
	// failure, reset to 0 on the first successful spawn. Drives the
	// exponential selection backoff (S-GAP-001). Internal scheduler state —
	// not user-editable via ProjectUpdates.
	ConsecutiveFailures int `json:"consecutive_failures"`

	// Adaptive-cooldown policy (opt-in per project). When AdaptiveCooldown
	// is false (the default) the legacy autoSlowdown verdict behavior is
	// unchanged. When true, the scheduler counts consecutive no-progress
	// ticks (0 commits AND no new tasks.jsonl rows since the previous tick)
	// and, once the streak reaches NoProgressThreshold, multiplies the
	// effective cooldown (cooldown_s) progressively up to CooldownCeilingS.
	// ANY progress — a non-zero-commit tick or a new board row — resets the
	// streak and drops cooldown_s back to CooldownFloorS (the speed-up
	// path: a UPD-* board wave instantly re-accelerates a parked project).
	// Zero values on the config columns mean "use the built-in default"
	// (see DefaultAdaptiveCooldown*); the update layer normalizes them to
	// effective values whenever the feature transitions to enabled.
	AdaptiveCooldown    bool `json:"adaptive_cooldown"`
	CooldownFloorS      int  `json:"cooldown_floor_s"`
	CooldownCeilingS    int  `json:"cooldown_ceiling_s"`
	NoProgressThreshold int  `json:"no_progress_threshold"`
	NoProgressTicks     int  `json:"no_progress_ticks"`
	BoardRowsSeen       int  `json:"board_rows_seen"`

	// Task bump (SCHED-GAP-107): a temporary project-wide speed-up that
	// runs the project at BumpCooldownS for BumpRemainingTicks completed
	// bump ticks, then auto-reverts through the two-phase restore
	// (Phase A: restore the pre-bump snapshot below; Phase B: re-run the
	// adaptive evaluation over the tick outcome). A bump can never
	// permanently ratchet cooldown state — the saved_* columns hold the
	// pre-bump values so the revert is exact.
	BumpActive          bool   `json:"bump_active"`
	BumpRemainingTicks  int    `json:"bump_remaining_ticks"`
	BumpCooldownS       int    `json:"bump_cooldown_s"`
	BumpReason          string `json:"bump_reason"`
	BumpSavedCooldownS  int    `json:"bump_saved_cooldown_s"`
	BumpSavedFloorS     int    `json:"bump_saved_floor_s"`
	BumpSavedCeilingS   int    `json:"bump_saved_ceiling_s"`
	BumpSavedNoProgress int    `json:"bump_saved_no_progress_ticks"`
	BumpStartedAt       string `json:"bump_started_at"`

	// SCHED-GAP-124: per-project admission-mode override of the
	// namespace's admission_mode. "" (default) = inherit the namespace;
	// "cooldown" = cron admission; "tasks" = work-driven admission
	// (non-perpetual pending board work admits immediately, cooldown
	// pin applies when the board is drained). Validated at write time.
	AdmissionMode string `json:"admission_mode"`

	// SCHED-GAP-141: per-project board-ownership override of the derived
	// rule. "" (default) = auto — the tasks-mode waiver fires only when
	// the board a lane reads resolves inside the lane's own workdir.
	// "owner" = this lane owns the board it reads even when the resolved
	// path lies outside its workdir; "shared" = this lane reads a board
	// it does NOT own (paced by cooldown) even when the path check would
	// pass. Validated at write time.
	BoardOwnership string `json:"board_ownership"`

	// SCHED-GAP-177: non-code lane family output metrics. The four big
	// satellite families (qa/pm/sync/dogfood — namespace_id) had no
	// recorded output of ANY kind: their ticks write no product code, so
	// code_commits read 0 forever and neither the board nor /api/v1 could
	// distinguish "does work we don't measure" from "idle-spinning".
	// Output for a completed tick = code_commits > 0 || board_commits > 0
	// (falls open to the raw commit claim when measurement failed, the
	// -1/-1 sentinel). Counters live on the project row; a lane with
	// >= 8 consecutive zero-output ticks raises a HIGH lane-output event
	// naming it. Streaks are internal state — serialized "-" (same
	// convention as no_progress_ticks being read-only).
	QAOutputCount           int `json:"qa_output_count"`
	QAZeroOutputStreak      int `json:"-"`
	PMOutputCount           int `json:"pm_output_count"`
	PMZeroOutputStreak      int `json:"-"`
	SyncOutputCount         int `json:"sync_output_count"`
	SyncZeroOutputStreak    int `json:"-"`
	DogfoodOutputCount      int `json:"dogfood_output_count"`
	DogfoodZeroOutputStreak int `json:"-"`

	// SCHED-GAP-219 cooldown pin provenance. The pin is a durable row
	// attribute: the operator value the cooldown must never silently drop
	// below. NULL (nil) = no pin — the cooldown is policy/discretion
	// territory. Provenance records who set it ("fleet-toml-import" for
	// the migration backfill, "api" for a PUT-set pin) and when.
	// CooldownPinS is a *int so "no pin" and "pinned to 0" stay
	// distinguishable on the wire; a 0 pin is meaningless (cooldowns are
	// positive) and is rejected at the write paths.
	CooldownPinS  *int   `json:"cooldown_pin_s"`
	CooldownPinBy string `json:"cooldown_pin_by"`
	CooldownPinAt string `json:"cooldown_pin_at"`

	// TargetRunsPerDay is the explicit cadence objective. nil derives from
	// CooldownPinS; pointer-to-zero opts out (no cadence opinion); >0 overrides
	// the derived target. AchievedRunsPerDay is runtime-only evidence loaded
	// from the trailing cadence window and is surfaced separately by the API.
	TargetRunsPerDay   *float64 `json:"target_runs_per_day_override"`
	AchievedRunsPerDay float64  `json:"-"`

	// SCHED-GAP-1682: the per-lane no-op verdict override. nil (NULL on the
	// row) = DERIVE from the lane class — satellite lanes may no-op (their
	// product is a report / DuckBrain key / filed row, not a commit),
	// foreman lanes may not (a zero-artifact tick on the lane that owns
	// the work is a defect that must be explained). A non-nil value is the
	// operator override and wins in BOTH directions: false on a satellite
	// arms re-entry there; true on a foreman closes its no-op ticks clean.
	// The nullable pointer is what makes "unset" and "explicitly set"
	// distinguishable on the wire — the same shape cooldown_pin_s uses.
	NoopAllowed *bool `json:"noop_allowed"`

	// SCHED-GAP-17000: the dry-run throttle. no_progress_ticks counts the
	// lane's CONSECUTIVE no-artifact ticks; this is how many it may accumulate
	// before the scheduler suspends it (cooldown pin at the ceiling) instead of
	// spending another spawn. NULL/0 = DefaultDryRunThrottle (10). A stored
	// value is validated >= DryRunWarnStreak (5): a throttle below the warning
	// line would suspend a lane with no warning at all.
	DryRunThrottle *int `json:"dry_run_throttle"`
}

// UnmarshalJSON decodes a Project from JSON. Canonical S06 keys are
// snake_case (see the json tags above), but fleet automation deployed before
// the wire-format conformance fix (DOGFOOD-001, 2026-08-04) still sends the
// legacy PascalCase Go field names (Name, RepoURL, CooldownS, …). This
// method first applies the standard tag-based decode, then back-fills any
// zero-valued field from its legacy PascalCase key so both spellings keep
// working. Unknown keys are ignored, matching encoding/json defaults.
func (p *Project) UnmarshalJSON(data []byte) error {
	// Alias avoids infinite recursion through this method.
	type projectAlias Project
	var a projectAlias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*p = Project(a)

	var legacy map[string]json.RawMessage
	if err := json.Unmarshal(data, &legacy); err != nil {
		return err
	}
	setString := func(key string, dst *string) {
		if *dst != "" {
			return
		}
		if raw, ok := legacy[key]; ok {
			_ = json.Unmarshal(raw, dst)
		}
	}
	setInt := func(key string, dst *int) {
		if *dst != 0 {
			return
		}
		if raw, ok := legacy[key]; ok {
			_ = json.Unmarshal(raw, dst)
		}
	}
	setString("Name", &p.Name)
	setString("RepoURL", &p.RepoURL)
	setString("Workdir", &p.Workdir)
	setInt("Weight", &p.Weight)
	setInt("Priority", &p.Priority)
	setInt("CooldownS", &p.CooldownS)
	if p.DecayRate == 0 {
		if raw, ok := legacy["DecayRate"]; ok {
			_ = json.Unmarshal(raw, &p.DecayRate)
		}
	}
	setString("Model", &p.Model)
	setString("Provider", &p.Provider)
	setString("FallbackModel", &p.FallbackModel)
	setString("FallbackProvider", &p.FallbackProvider)
	setString("ModelChain", &p.ModelChain)
	setString("IdleModel", &p.IdleModel)
	setString("IdleProvider", &p.IdleProvider)
	if !p.NoGlobalFallback {
		if raw, ok := legacy["NoGlobalFallback"]; ok {
			var b bool
			if err := json.Unmarshal(raw, &b); err == nil {
				p.NoGlobalFallback = b
			}
		}
	}
	setString("WorkerModel", &p.WorkerModel)
	setString("WorkerProvider", &p.WorkerProvider)
	setString("GatewayKey", &p.GatewayKey)
	setString("GatewayURL", &p.GatewayURL)
	setString("Command", &p.Command)
	if p.NamespaceID == nil {
		if raw, ok := legacy["NamespaceID"]; ok {
			var ns string
			if err := json.Unmarshal(raw, &ns); err == nil {
				p.NamespaceID = &ns
			}
		}
	}
	setString("Deliver", &p.Deliver)
	if !p.Enabled {
		if raw, ok := legacy["Enabled"]; ok {
			_ = json.Unmarshal(raw, &p.Enabled)
		}
	}
	setString("CreatedAt", &p.CreatedAt)
	setString("UpdatedAt", &p.UpdatedAt)
	setString("LastTickStarted", &p.LastTickStarted)
	setString("LastTickCompleted", &p.LastTickCompleted)
	// SCHED-GAP-214: legacy-PascalCase backfill mirrors the tag decode;
	// the canonical wire form is last_tick_status.
	setString("LastTickStatus", &p.LastTickStatus)
	setString("DisabledAt", &p.DisabledAt)
	setString("DisabledBy", &p.DisabledBy)
	setString("DisabledReason", &p.DisabledReason)
	if !p.AdaptiveCooldown {
		if raw, ok := legacy["AdaptiveCooldown"]; ok {
			_ = json.Unmarshal(raw, &p.AdaptiveCooldown)
		}
	}
	setInt("CooldownFloorS", &p.CooldownFloorS)
	setInt("CooldownCeilingS", &p.CooldownCeilingS)
	setInt("NoProgressThreshold", &p.NoProgressThreshold)
	return nil
}

// TickStatus enumerates the lifecycle states a tick may occupy.
type TickStatus string

const (
	StatusQueued    TickStatus = "queued"
	StatusRunning   TickStatus = "running"
	StatusCompleted TickStatus = "completed"
	StatusFailed    TickStatus = "failed"
	StatusTimeout   TickStatus = "timeout"
	StatusAborted   TickStatus = "aborted"
	StatusDeferred  TickStatus = "deferred"
)

// TickOutcome records the terminal result of a tick.
type TickOutcome string

const (
	OutcomeCommitted TickOutcome = "committed"
	OutcomeDryRun    TickOutcome = "dry_run"
	OutcomeFailed    TickOutcome = "failed"
	OutcomeTimeout   TickOutcome = "timeout"
	// OutcomeAbortedNoArtifact (SCHED-GAP-1674) is the builder no-artifact
	// guard's terminal verdict: the tick was running, the guard proved
	// elapsed >= window with zero write-class artifacts AND >= the
	// recon-message floor, nudged it once, and the condition persisted for
	// another full window — so the session was cancelled and the row closed
	// with this outcome. It is deliberately NOT 'dry_run' (that verdict
	// means a tick FINISHED with nothing to show; this one was ABORTED
	// mid-run by the harness) and never 'committed' (the 2026-09-28/29
	// measurement found 383 zero-commit ticks recorded committed).
	OutcomeAbortedNoArtifact TickOutcome = "aborted:no_artifact"
	// OutcomeNoWork (SCHED-GAP-1655) is the terminal verdict for a tick whose
	// session ran ZERO tool calls: the lane had nothing to do and the session
	// proves it. Deliberately distinct from OutcomeDryRun (a tick that DID
	// run tools but landed no measurable artifact) — the fleet's measured
	// waste (261 zero-tool sessions/week) is only visible as waste when the
	// two verdicts do not collapse into one bucket. Stored in ticks.outcome
	// under the CHECK constraint widened by migration v55 (v50's rebuild
	// procedure — SQLite cannot alter a CHECK in place).
	OutcomeNoWork TickOutcome = "no_work"
)

// Tick is a single scheduler run: one spawned agent invocation against one
// project, tracked from queue through completion. SessionID is the legacy
// gateway response/session identifier stored in ticks.session_id; for Hermes
// attribution, join ticks.id to sessions.session_key (see docs/reference/
// tick-session-attribution.md), not ticks.session_id to sessions.id.
type Tick struct {
	ID           string      `json:"id"` // PRIMARY KEY — see NextTickID for format
	ProjectName  string      `json:"project_name"`
	SessionID    string      `json:"session_id"` // captured from spawned process stdout
	Status       TickStatus  `json:"status"`
	Outcome      TickOutcome `json:"outcome"` // set on terminal transition
	SpawnedAt    string      `json:"spawned_at"`
	CompletedAt  string      `json:"completed_at"`
	ExitCode     int         `json:"exit_code"`
	Commits      int         `json:"commits"`
	FilesChanged int         `json:"files_changed"`
	TokensIn     int64       `json:"tokens_in"`
	TokensOut    int64       `json:"tokens_out"`
	CostUSD      float64     `json:"cost_usd"`
	CostSource   string      `json:"cost_source"` // ADV-R09/G8: measured | gateway | estimated | simulated | "" (legacy)
	// SCHED-GAP-176 (surface honesty), as amended by SCHED-GAP-1597: the
	// columns USED to be structurally always zero — RecordTickMetrics was
	// their only writer and was dead code, so the REST payload emitted 0 for
	// every one of the 72k+ ticks rows and the fields were dropped from
	// serialization. SCHED-GAP-1597 made the slot pool stamp the real values
	// (RecordTickAdmission) at the admit boundary: urgency = the packer's
	// computed urgency at selection time, weight_used = the effective weight
	// the packer allocated; 0/0 reads as "no packer selected this tick"
	// (manual/resume spawns) — the same honest-empty convention nudge_source
	// uses. The fields stay out of the REST payload until a surface consumes
	// them (SCHED-GAP-1593's call); the DB columns are the source of truth.
	Urgency    float64 `json:"-"`
	WeightUsed int     `json:"-"`
	Error      string  `json:"error"`
	CreatedAt  string  `json:"created_at"`
	// SCHED-GAP-091: session resume-after-restart. OrphanedAt is stamped
	// the moment a previously-running tick's owner (gateway/daemon)
	// is known to be gone; OrphanReason records which drop path fired.
	// NudgeCount counts continuation re-spawns — capped at
	// scheduler.MaxNudgesPerTick so a flapping gateway cannot resurrect
	// a tick forever (anti zombie-resurrection).
	OrphanedAt   string `json:"orphaned_at,omitempty"`
	OrphanReason string `json:"orphan_reason,omitempty"`
	NudgeCount   int    `json:"nudge_count"`
	// SCHED-GAP-104 commit-anatomy signals: the tick's commits split by
	// path into product code vs fleet bookkeeping (.coding-hermes/). Only
	// CodeCommits count as progress for adaptive cooldown.
	CodeCommits  int `json:"code_commits"`
	BoardCommits int `json:"board_commits"`
	// SCHED-GAP-107: 1 when this tick was spawned while the project had an
	// active bump (it ran at bump cooldown and consumes one bump tick).
	// 0 = normal tick. Lets yield analysis compare bump vs normal ticks.
	Bump int `json:"bump"`
	// S12 concurrent wave scheduling (SCHED-GAP-109): worker attribution
	// on the tick row itself.
	WorkerCount  int `json:"worker_count"`  // worker sessions the foreman dispatched inside this tick (0 = serial tick; sessions = 1 + worker_count)
	WaveRecovery int `json:"wave_recovery"` // 1 = this tick ran the wave-recovery phase first (S12 §8.2)
	// SCHED-GAP-1653 dispatch accountability. Written by the tick
	// finalization path (lifecycle.Complete live, sim_spawn dry-runs),
	// never at enqueue — a queued/running row carries both as the honest
	// empty ("" = not terminal yet), and rows written before migration
	// v48 read the same column defaults. DispatchOutcome answers DID the
	// tick invoke a foreman; DispatchReason carries the closed-vocabulary
	// why — "dispatched" when yes, one of the no-reasons otherwise:
	// no_work (nothing admissible), blocked (a gate), verification_only
	// (the tick's product is a check, not a dispatch), chose_not_to
	// (the foreman stood down), unavailable (the executor was down).
	DispatchOutcome string `json:"dispatch_outcome"` // yes | no | "" (legacy / pre-terminal)
	DispatchReason  string `json:"dispatch_reason"`  // dispatched | no_work | blocked | verification_only | chose_not_to | unavailable | ""
	// SCHED-GAP-157 lifecycle persistence. All three read as honest
	// empties for legacy rows (the columns are NOT NULL DEFAULT 0/''),
	// never a fabricated value: "" = not recorded for this row.
	SlotWaitMs  int64  `json:"slot_wait_ms"` // ms between admission/queueing and the slot being acquired
	AdmitReason string `json:"admit_reason"` // the admission decision that let the tick in (SCHED-GAP-155 vocabulary)
	NudgeSource string `json:"nudge_source"` // why this tick row exists outside the packer: startup | manual | board_wake
	// SCHED-GAP-1712 endpoint audit: the gateway endpoint this tick's
	// dispatch was ADDRESSED to, recorded at dispatch time so a later audit
	// can answer "which Hermes did this tick go to?" without replaying
	// config. GatewayURL is the resolved URL ("" = no HTTP dispatch: an exec
	// spawn, or a row written before migration v61); GatewaySource names the
	// tier that supplied the URL and GatewayKeySource the tier that supplied
	// the credential — the closed set "lane" | "namespace" | "global", or ""
	// when there is no endpoint at all. The key ITSELF is never stored: the
	// source is the auditable fact, not the secret.
	GatewayURL       string `json:"gateway_url"`
	GatewaySource    string `json:"gateway_source"`
	GatewayKeySource string `json:"gateway_key_source"`
	// SCHED-GAP-1682: the commit trigger — the (HEAD sha, branch) pair of
	// the lane's workdir captured BEFORE the foreman ran and again AFTER
	// the tick finished, so the no-op verdict (pre==post on BOTH legs) is
	// auditable from the row itself. Zero values are the honest "no
	// workdir, or the repo was not readable at capture time" — never a
	// fabricated measurement; a pair of empty legs reads as unmeasured and
	// can never produce a no-op verdict. NoopFlag is the enforcement
	// verdict: 1 = this tick was judged a NO-OP on a lane that may not
	// no-op and the scheduler re-entered the session with the instruction
	// (or, with no session channel, emitted the scheduler event instead).
	// 0 = everything else, including an ALLOWED satellite no-op (that
	// verdict lives in the noop_guard events, not on this flag).
	PreCommit  string `json:"pre_commit"`
	PreBranch  string `json:"pre_branch"`
	PreBoard   string `json:"pre_board"`
	PostCommit string `json:"post_commit"`
	PostBranch string `json:"post_branch"`
	NoopFlag   int    `json:"noop_flag"`
}

// SCHED-GAP-1712 gateway endpoint tiers. These are the values recorded in
// ticks.gateway_source / ticks.gateway_key_source: which level of the
// lane > namespace > global resolution supplied the endpoint or credential.
// The empty string is deliberately NOT a tier — it pairs with an empty URL
// and means "no endpoint configured at any level" (never a fabricated
// "global" label for a daemon that has no [gateway].url).
const (
	GatewaySourceLane      = "lane"
	GatewaySourceNamespace = "namespace"
	GatewaySourceGlobal    = "global"
)

// SCHED-GAP-1653 dispatch accountability: the closed vocabulary ticks
// carry from the finalization path. DispatchYes/DispatchNo are the
// dispatch_outcome values; the rest is the dispatch_reason vocabulary —
// DispatchReasonDispatched pairs with yes, the five no-reasons with no.
// An empty pair reads as legacy / not-terminal, never as a fabricated
// decision. DispatchReasonIsValid is the shared admission check so a
// second surface (API aggregate, dashboard) can never widen the set.
const (
	DispatchYes = "yes"
	DispatchNo  = "no"

	DispatchReasonDispatched       = "dispatched"
	DispatchReasonNoWork           = "no_work"
	DispatchReasonBlocked          = "blocked"
	DispatchReasonVerificationOnly = "verification_only"
	DispatchReasonChoseNotTo       = "chose_not_to"
	DispatchReasonUnavailable      = "unavailable"
)

// DispatchReasons is the frozen dispatch_reason vocabulary in reporting
// order (dispatched first, then the five no-reasons). Consumers that
// must show every bucket — even zero-count ones — range over this.
var DispatchReasons = []string{
	DispatchReasonDispatched,
	DispatchReasonNoWork,
	DispatchReasonBlocked,
	DispatchReasonVerificationOnly,
	DispatchReasonChoseNotTo,
	DispatchReasonUnavailable,
}

// DispatchReasonIsValid reports whether reason belongs to the frozen
// vocabulary. The empty string is deliberately NOT valid: an unset
// reason is represented by "" and checked with == "", not by this.
func DispatchReasonIsValid(reason string) bool {
	for _, r := range DispatchReasons {
		if r == reason {
			return true
		}
	}
	return false
}

// Terminal tick statuses for projects.last_tick_status (SCHED-GAP-214,
// migration v38). Stamped by lifecycle.Complete on every terminal outcome;
// "" = the project has never completed a tick. An operator shutdown is a
// distinct aborted outcome, not a lane failure, so the tasks waiver remains
// eligible and failure-rate accounting can exclude it.
const (
	LastStatusCompleted = "completed"
	LastStatusFailed    = "failed"
	LastStatusTimeout   = "timeout"
	LastStatusDeferred  = "deferred"
	LastStatusAborted   = "aborted"
	// Deprecated compatibility name. The persisted value is always "aborted".
	LastStatusOperatorRestart = LastStatusAborted
)

// EventSeverity enumerates the severity tiers for event log entries.
type EventSeverity string

const (
	SeverityCritical EventSeverity = "CRITICAL"
	SeverityHigh     EventSeverity = "HIGH"
	SeverityMedium   EventSeverity = "MEDIUM"
	SeverityLow      EventSeverity = "LOW"
	SeverityInfo     EventSeverity = "INFO"
)

// Event is a single log line in the operational event log. Decisions and
// errors land here; info captures routine operational notes.
type Event struct {
	ID        int64         `json:"id"` // AUTOINCREMENT PK
	Severity  EventSeverity `json:"severity"`
	Component string        `json:"component"` // system component that emitted the event
	Message   string        `json:"message"`
	Details   string        `json:"details"` // free-form context, often JSON
	CreatedAt string        `json:"created_at"`
}

// Namespace represents a weight pool for related cron jobs.
// Each namespace gets a share of the global budget (B=100) via a two-phase
// allocation algorithm: reserved floor + proportional remainder, capped by hard_cap.
type Namespace struct {
	ID     string `json:"id"`     // PRIMARY KEY — unique slug (e.g. "coding-hermes")
	Weight int    `json:"weight"` // 1..100 — relative weight for proportional allocation
	// Reserved is a fractional floor in budget units. JSON integers remain
	// compatible because encoding/json represents them exactly as float64.
	Reserved      float64 `json:"reserved"`       // >= 0 — guaranteed floor budget units
	HardCap       int     `json:"hard_cap"`       // >= 0 — maximum budget; 0 means no cap (interpret as B)
	MaxConcurrent int     `json:"max_concurrent"` // >= 0 — max ticks running at once in this namespace; 0 = unlimited (global cap still applies)
	Enabled       bool    `json:"enabled"`        // disabled namespaces get zero allocation
	Description   string  `json:"description"`    // human-readable label
	DefaultPrompt string  `json:"default_prompt"` // foreman prompt default for every project in this namespace; empty = built-in (Bane 2026-08-27)
	ModelChain    string  `json:"model_chain"`    // ordered "model@provider" hops (JSON array); namespace tier between project and router (Bane 2026-08-27)
	// SCHED-GAP-1712: the namespace tier of the gateway endpoint resolution
	// (lane > namespace > global). GatewayURL is inherited by every member
	// lane that has no gateway_url of its own; GatewayKey is inherited the
	// same way, over the daemon's shared --gateway-key. "" = inherit.
	GatewayURL string `json:"gateway_url"`
	GatewayKey string `json:"gateway_key"`
	// S12 concurrent wave scheduling (SCHED-GAP-109): namespace-level wave
	// config, all default-off. WaveEnabled=false leaves scheduling
	// byte-identical to pre-v27 behavior.
	WaveEnabled     bool   `json:"wave_enabled"`      // true → ticks in this namespace may compose waves (S12 §4)
	WaveTickTimeout string `json:"wave_tick_timeout"` // duration string; "" = inherit scheduler tick timeout (S12 §4)
	WaveWorkersCap  int    `json:"wave_workers_cap"`  // max concurrent worker processes across the namespace's running ticks; 0 = unlimited (S12 §6)
	// SCHED-GAP-124 admission mode: how member projects become eligible
	// for selection. "cooldown" (default) = wall-clock cron semantics —
	// last_tick_completed + cooldown_s gates each tick. "tasks" = work
	// driven — a project with non-perpetual pending board work is
	// admitted immediately (priority + namespace caps still apply);
	// when its board has none, the cooldown pin applies again.
	AdmissionMode string `json:"admission_mode"` // "cooldown" | "tasks"
	// SCHED-GAP-125: load-gate opt-out. "" = gate applies when globally
	// enabled; "off" = this namespace's spawns never defer on load.
	LoadGate string `json:"load_gate"` // "" | "off"
	// SCHED-GAP-1674: builder no-artifact guard config.
	// ReporterClass "reporter" exempts the namespace's lanes from the guard
	// (their declared product is a report/DuckBrain key, not a commit);
	// "" = builder-class (guarded). NoArtifactWindow is the T duration
	// string ("" = 20m default); NoArtifactReconFloor is the N interaction
	// floor as a string ("" = 25 default).
	ReporterClass        string `json:"reporter_class"`          // "" | "reporter"
	NoArtifactWindow     string `json:"no_artifact_window"`      // duration string; "" = 20m
	NoArtifactReconFloor string `json:"no_artifact_recon_floor"` // string int; "" = 25
	// SCHED-GAP-1755: the namespace's /v1/responses PER-TURN deadline as a
	// duration string. '' = inherit the global 30m knob
	// (--gateway-response-timeout); '0s' = the namespace is EXEMPT from the
	// per-turn deadline — its POST runs on the tick deadline alone (the
	// pre-117 behavior). duckbrain-sync is migrated to '0s': its lanes make
	// long DuckBrain HTTP writes that emit no gateway progress events, so a
	// global wall/idle deadline reads productive turns as hung and killed
	// 50% of the family's ticks. Any other parseable positive duration
	// overrides the global value for that namespace's lanes only.
	TurnDeadline string `json:"turn_deadline"` // duration string; "" = inherit global
	CreatedAt    string `json:"created_at"`    // RFC3339
	UpdatedAt    string `json:"updated_at"`    // RFC3339
}

// NamespacePatch is used for partial updates. Only non-nil fields are applied.
type NamespacePatch struct {
	Weight        *int     `json:"weight,omitempty"`
	Reserved      *float64 `json:"reserved,omitempty"`
	HardCap       *int     `json:"hard_cap,omitempty"`
	MaxConcurrent *int     `json:"max_concurrent,omitempty"`
	Enabled       *bool    `json:"enabled,omitempty"`
	Description   *string  `json:"description,omitempty"`
	DefaultPrompt *string  `json:"default_prompt,omitempty"` // Bane 2026-08-27: namespace foreman prompt default
	ModelChain    *string  `json:"model_chain,omitempty"`    // namespace model chain (JSON array string)
	// SCHED-GAP-1712: the namespace tier of the gateway endpoint
	// resolution — inherited by member lanes with no endpoint of their
	// own, over the daemon's global URL / shared --gateway-key.
	// "" clears back to the global tier.
	GatewayURL *string `json:"gateway_url,omitempty"`
	GatewayKey *string `json:"gateway_key,omitempty"`
	// S12 wave config (SCHED-GAP-109): applied only when non-nil, same as
	// every other field above.
	WaveEnabled     *bool   `json:"wave_enabled,omitempty"`      // namespace wave switch (default off)
	WaveTickTimeout *string `json:"wave_tick_timeout,omitempty"` // "" = inherit scheduler tick timeout
	WaveWorkersCap  *int    `json:"wave_workers_cap,omitempty"`  // 0 = unlimited
	// SCHED-GAP-124: admission mode override; must be "cooldown" or
	// "tasks" when non-nil (validated by UpdateNamespace).
	AdmissionMode *string `json:"admission_mode,omitempty"`
	// SCHED-GAP-125: load-gate opt-out; must be "off" when non-nil
	// (validated by UpdateNamespace). Nil/empty = gate applies.
	LoadGate *string `json:"load_gate,omitempty"`
	// SCHED-GAP-1674: builder no-artifact guard config, applied only when
	// non-nil like every other field above.
	ReporterClass        *string `json:"reporter_class,omitempty"`          // "" | "reporter"
	NoArtifactWindow     *string `json:"no_artifact_window,omitempty"`      // "" = 20m default
	NoArtifactReconFloor *string `json:"no_artifact_recon_floor,omitempty"` // "" = default
	// SCHED-GAP-1755: the namespace's per-turn /v1/responses deadline,
	// duration string ("" = inherit the global 30m knob; "0s" = exempt from
	// the per-turn deadline). Applied only when non-nil; validated by
	// UpdateNamespace (a garbage duration is rejected, never normalized).
	TurnDeadline *string `json:"turn_deadline,omitempty"`
}

// TickWorker is one dispatched worker inside a wave tick (S12 §9.2,
// SCHED-GAP-109). One row per worker session the foreman reports in its
// wave manifest: which task, which branch, which judge verdict, which
// merge outcome. Rows are created at manifest ingestion (SCHED-GAP-110)
// and closed by the foreman or the reaper (SCHED-GAP-114).
//
// W4 MONEY INVARIANT: CostUSD is ATTRIBUTION ONLY — the worker sessions
// already run in the foreman's Hermes home, so resolveRealTickCost has
// already counted them inside ticks.cost_usd. TickWorker.CostUSD is never
// added to ticks.cost_usd or any fleet total; it exists solely to split a
// tick's cost per task/branch in reporting (SCHED-GAP-115).
type TickWorker struct {
	ID        int64   `json:"id"`         // AUTOINCREMENT PK
	TickID    string  `json:"tick_id"`    // FK → ticks.id (ON DELETE CASCADE)
	TaskID    string  `json:"task_id"`    // board task the worker was dispatched for
	Branch    string  `json:"branch"`     // wt/<task-id>
	Worktree  string  `json:"worktree"`   // absolute worktree path; "" when unreported
	CommitSHA string  `json:"commit_sha"` // branch tip reported by the foreman; "" when unreported
	Judge     string  `json:"judge"`      // pass | fail | withdrawn | unknown
	Merge     string  `json:"merge"`      // merged | conflict | preserved | pending
	State     string  `json:"state"`      // running | done | abandoned (S12 §10.3)
	CostUSD   float64 `json:"cost_usd"`   // attribution ONLY (W4) — never summed into ticks.cost_usd
	TokensIn  int64   `json:"tokens_in"`
	TokensOut int64   `json:"tokens_out"`
	CreatedAt string  `json:"created_at"`
	UpdatedAt string  `json:"updated_at"`
}

// TickWorker judge vocabulary (S12 §9.1 CHECK constraint).
const (
	TickWorkerJudgePass      = "pass"
	TickWorkerJudgeFail      = "fail"
	TickWorkerJudgeWithdrawn = "withdrawn"
	TickWorkerJudgeUnknown   = "unknown"
)

// TickWorker merge vocabulary (S12 §9.1 CHECK constraint).
const (
	TickWorkerMergeMerged    = "merged"
	TickWorkerMergeConflict  = "conflict"
	TickWorkerMergePreserved = "preserved"
	TickWorkerMergePending   = "pending"
)

// TickWorker state vocabulary (S12 §9.1 CHECK constraint / §10.3).
const (
	TickWorkerStateRunning   = "running"
	TickWorkerStateDone      = "done"
	TickWorkerStateAbandoned = "abandoned"
)

// Validate checks the enum fields against the vocabularies the tick_workers
// CHECK constraints enforce, returning a field-named error instead of
// letting the raw constraint fire at INSERT time. The DB CHECKs remain the
// authority; this is the caller-friendly pre-flight (S12 §13).
func (w *TickWorker) Validate() error {
	switch w.Judge {
	case TickWorkerJudgePass, TickWorkerJudgeFail, TickWorkerJudgeWithdrawn, TickWorkerJudgeUnknown:
	default:
		return fmt.Errorf("tick worker %q: invalid judge %q (want pass|fail|withdrawn|unknown)", w.TaskID, w.Judge)
	}
	switch w.Merge {
	case TickWorkerMergeMerged, TickWorkerMergeConflict, TickWorkerMergePreserved, TickWorkerMergePending:
	default:
		return fmt.Errorf("tick worker %q: invalid merge %q (want merged|conflict|preserved|pending)", w.TaskID, w.Merge)
	}
	switch w.State {
	case TickWorkerStateRunning, TickWorkerStateDone, TickWorkerStateAbandoned:
	default:
		return fmt.Errorf("tick worker %q: invalid state %q (want running|done|abandoned)", w.TaskID, w.State)
	}
	return nil
}

// NamespaceTick records per-namespace utilization for a single evaluation cycle.
type NamespaceTick struct {
	ID          int64  `json:"id"`           // AUTOINCREMENT PK
	TickGroup   string `json:"tick_group"`   // group identifier: <YYYY>-<MM>-<DD>-<HH>-<mm>-<ss>
	NamespaceID string `json:"namespace_id"` // FK → namespaces.id
	Allocated   int    `json:"allocated"`    // budget given this tick
	Used        int    `json:"used"`         // budget actually consumed (sum of effective weights)
	Borrowed    int    `json:"borrowed"`     // extra budget from other namespaces
	Lent        int    `json:"lent"`         // budget given to other namespaces
	JobCount    int    `json:"job_count"`    // how many jobs ran
	// Demand (SCHED-GAP-1582): the enabled-weight the namespace carried
	// into the pack; Overcommitted the surplus HELD when demand exceeded
	// the cycle's allocation. 0 = not oversubscribed / not packed.
	Demand        int    `json:"demand"`
	Overcommitted int    `json:"overcommitted"`
	CreatedAt     string `json:"created_at"` // RFC3339
}
