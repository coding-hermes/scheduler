// Package config provides declarative fleet definition (TOML) support for
// seeding namespaces and projects at scheduler startup.
//
// A fleet.toml is loaded once at boot via the --config flag and upserted
// into the existing SQLite database. Namespaces are create-only (existing
// rows are skipped), but EXISTING projects are re-pinned from fleet.toml at
// every startup — cooldown, model, provider, and enabled are overwritten with
// the fleet.toml values (see ApplyFleetConfig). fleet.toml is therefore the
// durable pin source across restarts: API-side tweaks to a pinned project
// survive only until the next restart.
//
// FEAT-005 extends this with a three-layer configuration model covering
// daemon, scheduler, gateway, and duckbrain settings. Resolution priority
// (lowest → highest): TOML config file < SCHEDULER_* env vars < CLI flags.
package config

import (
	"strconv"
	"strings"
	"time"
)

// Default model and provider names used as fallbacks when no value is
// specified in TOML, environment variables, or CLI flags.
const (
	DefaultModel    = "deepseek-v4-flash"
	DefaultProvider = "deepseek-foreman"

	// OversubscriptionPolicyProportional names the standing namespace
	// allocation policy. A fleet may oversubscribe legitimately; the
	// allocator proportionally scales reserved floors when their sum exceeds
	// the weight budget (see scheduler/namespace_alloc.go). Future
	// alternatives must be named configuration values here.
	OversubscriptionPolicyProportional = "proportional"
)

// FleetConfig is the top-level TOML structure decoded from a fleet.toml.
// The [[projects]] and [[namespaces]] array-of-tables slices allow the
// same project/namespace to be defined declaratively and in order.
//
// Retained for backward compatibility with existing callers and tests.
// New code should prefer RootConfig, which embeds the same Projects and
// Namespaces slices plus the daemon/scheduler/gateway/duckbrain sections.
type FleetConfig struct {
	Projects   []ProjectDef   `toml:"projects"`
	Namespaces []NamespaceDef `toml:"namespaces"`
}

// DaemonConfig covers process-level daemon settings: where the SQLite
// database lives and where the HTTP server listens.
type DaemonConfig struct {
	DBPath string `toml:"db_path"`
	Listen string `toml:"listen"`
}

// SchedulerConfig covers the scheduling core: interval ladder, weight
// budget, concurrency cap, tick timeout, namespace-mode toggle, and
// blackout windows for peak-pricing slowdown.
// MinInterval/MaxInterval/TickTimeout are stored as duration strings
// (e.g. "20m", "24h", "2h") and parsed with time.ParseDuration by callers.
type SchedulerConfig struct {
	// ForemanRoutingMode pins canonical foreman lanes to their explicit project
	// pair in fixed mode; empty/router preserves existing task-router behavior.
	ForemanRoutingMode string `toml:"foreman_routing_mode"`
	MinInterval        string `toml:"min_interval"`
	MaxInterval        string `toml:"max_interval"`
	NumLevels          int    `toml:"num_levels"`
	WeightBudget       int    `toml:"weight_budget"`
	// BudgetExempt lists namespace IDs and lane/project names whose weight
	// does not consume the per-tick packer budget. Empty preserves the default.
	BudgetExempt []string `toml:"budget_exempt"`
	// OversubscriptionPolicy names how namespace allocations behave when
	// reserved floors exceed the global weight budget. Over-subscription is
	// a legitimate supported mode; the standing "proportional" algorithm
	// scales floors proportionally in scheduler/namespace_alloc.go. This
	// defaults to OversubscriptionPolicyProportional; future behavior
	// alternatives must be named here rather than silently changing policy.
	OversubscriptionPolicy string           `toml:"oversubscription_policy"`
	MaxConcurrent          int              `toml:"max_concurrent"`
	TickTimeout            string           `toml:"tick_timeout"`
	NamespaceMode          bool             `toml:"namespace_mode"`
	BlackoutWindows        []BlackoutWindow `toml:"blackout_windows"`

	// GatewayResponseTimeout (SCHED-GAP-117) is the per-turn deadline for a
	// single gateway /v1/responses POST, stored as a duration string
	// (e.g. "30m"; "0s" = disabled — the POST runs on the tick deadline
	// alone). Effective POST deadline = min(this, tick_timeout). A POST
	// that makes no progress for this long fails the tick as "stalled"
	// BEFORE --tick-timeout, so a hung turn no longer consumes the whole
	// 2h slot. Empty = the daemon flag default (30m).
	GatewayResponseTimeout string `toml:"gateway_response_timeout"`

	// GatewayTransientRetries (SCHED-GAP-1681) is the bounded
	// transient-gateway retry count for the GAP-080 loop. A pointer because
	// 0 is a MEANING (single attempt, retry loop off) that must be
	// distinguishable from unset: nil = the daemon flag default (3), 0 =
	// explicitly one attempt, N = up to N retries after the initial POST.
	// Every retry re-sends the SAME session key (X-Hermes-Session-Key:
	// tickID), so the gateway continues the session instead of minting a
	// new one. Negative values are rejected at the apply site (WARN, keep
	// default). Applies only when --gateway-transient-retries was never
	// passed (default-guard pattern; SCHEDULER_GATEWAY_TRANSIENT_RETRIES
	// still outranks TOML).
	GatewayTransientRetries *int `toml:"gateway_transient_retries"`

	// SlotPatience (ADV-R08/G3) is how long a spawn waits for a free slot
	// before the project is dropped (the drop emits a MEDIUM slot_pool
	// event), stored as a duration string (e.g. "5m"). Empty = the daemon
	// flag default (5m). Must parse to > 0 — the drop always exists, so a
	// non-positive value is invalid (a TOML "0s" would otherwise be a
	// silent no-op: the flag's <= 0 means "keep default").
	SlotPatience string `toml:"slot_patience"`

	// TasksPacing (SCHED-GAP-136) is the minimum post-tick spacing before a
	// tasks-mode project re-admits, as a duration string (e.g. "60s");
	// the binary adds up to 20% jitter on top. Empty = the daemon flag
	// default (60s). "0s" explicitly disables pacing (a lane that must
	// tick continuously). Applies only when the operator never passed
	// --tasks-pacing (same precedence chain: TOML < env
	// SCHEDULER_TASKS_PACING < flag). Composes with — never replaces —
	// the S-GAP-001 failure backoff.
	TasksPacing string `toml:"tasks_pacing"`

	// WakeCoalesceS (SCHED-GAP-1764) is the fleet-wide board-wake coalesce
	// window in seconds: after a lane concludes dry_run/no_changes, its
	// board-wake-triggered re-ticks are suppressed for this long. 0 = the
	// built-in default, which is 1x the LANE's own cooldown_s (so coalescing
	// never delays a lane past its scheduled cadence). No env var and no CLI
	// flag: root TOML is the operator layer for this knob. A PER-LANE
	// persisted override needs a projects column (schema follow-up); until
	// then the per-lane surface is the watcher's in-memory
	// SetWakeCoalesceWindowFor.
	WakeCoalesceS int `toml:"wake_coalesce_s"`

	// LoadGateThreshold (SCHED-GAP-125) defers new spawns while the 1-minute
	// load average is at or above this value (e.g. 12.0 on a 16-core box).
	// 0 = the gate is off (flag default). Applies only when the operator
	// never passed --load-gate-threshold (same precedence chain as budget:
	// TOML < env SCHEDULER_LOAD_GATE_THRESHOLD < flag).
	LoadGateThreshold     float64 `toml:"load_gate_threshold"`
	LoadGateHardThreshold float64 `toml:"load_gate_hard_threshold"`

	// SpawnMemLimitMB (ADV-R11, GAP-048 cure) is the per-spawn RLIMIT_AS
	// memory cap in MiB applied to spawned foreman processes. 0 = off (the
	// default — no limit call at all, byte-identical spawns). NOT an
	// admission gate: every selected project still spawns; the cap
	// constrains the spawned process's resources at spawn time and is
	// inherited by the workers it forks. Best-effort — a failed cap WARNs
	// and the spawn continues unlimited. Linux (prlimit/RLIMIT_AS);
	// non-Linux builds degrade to the documented no-op stub. Precedence:
	// TOML < env SCHEDULER_SPAWN_MEM_LIMIT_MB < flag --spawn-mem-limit-mb.
	SpawnMemLimitMB int64 `toml:"spawn_mem_limit_mb"`

	// SessionSilenceGrace (SCHED-GAP-1707) is the session-silence
	// watchdog's grace period, stored as a duration string (e.g. "45m").
	// A gateway tick whose Hermes-state telemetry shows no token delta and
	// no tool activity for this long is cancelled early with
	// failure_reason=session_silent and the quiet duration recorded on the
	// tick row. Empty or "0s" = disabled (the default — the watchdog only
	// runs when an operator arms it; library/embedding behavior is
	// byte-identical). It never kills a producing session. Precedence:
	// TOML < env SCHEDULER_SESSION_SILENCE_GRACE < flag
	// --session-silence-grace.
	SessionSilenceGrace string `toml:"session_silence_grace"`

	// SessionPollLoopMinTicks (SCHED-GAP-1698) is the poll-loop idle
	// guard's per-stride tool-call minimum, stored as an integer. A gateway
	// tick whose session shows >= N tool calls in each of two consecutive
	// 5-minute strides — every call a sleep-led or read-only status probe
	// at a fixed cadence, with zero advancement — for 4 consecutive guard
	// passes is cancelled with failure_reason=sleep_poll. 0 = disabled
	// (the default — the guard only runs when an operator arms it;
	// library/embedding behavior is byte-identical). Values 1-5 are
	// rejected in favor of the built-in floor of 6 (the knob can only make
	// the guard STRICTER, never looser than the measured classification).
	// It never kills a producing session: any non-poll call in a stride
	// spares the tick. Precedence: TOML < env
	// SCHEDULER_SESSION_POLL_LOOP_MIN_TICKS < flag
	// --session-poll-loop-min-ticks.
	SessionPollLoopMinTicks int `toml:"session_poll_loop_min_ticks"`

	// GatewayHangCaptureAfter (SCHED-GAP-17042) is the capture-first
	// gateway-hang diagnostics threshold, stored as a duration string
	// (e.g. "3m"). A gateway /v1/responses POST with no REAL stream
	// activity (keepalive comments excluded) for this long snapshots the
	// three hang artifacts into the gateway log directory — a bounded
	// >=DEBUG log excerpt for the window (gateway-hang-<epoch>.log), the
	// gateway process's memory snapshot (gateway-hang-<epoch>.mem: RSS,
	// threads, best-effort goroutines), and the in-flight request dump
	// (gateway-hang-<epoch>.req: route, lane/project, session id, elapsed
	// seconds) — BEFORE any restart/cancel. The capture is best-effort and
	// never masks the tick's own failure, and a slow-but-eventually-
	// successful request (progress inside every window) never captures.
	// Empty = the daemon default (3m); "0s" = disabled (library default —
	// embedding tests never write artifacts). Precedence: TOML < env
	// SCHEDULER_GATEWAY_HANG_CAPTURE_AFTER.
	GatewayHangCaptureAfter string `toml:"gateway_hang_capture_after"`

	// MeteredBudgetEnabled (SCHED-GAP-127) switches USD-cap enforcement from
	// per-tick cost_usd to the fleet-wide Hermes state.db cash ledger. Default
	// false preserves historical behavior; enable explicitly with TOML
	// scheduler.metered_budget_enabled or SCHEDULER_METERED_BUDGET_ENABLED.
	MeteredBudgetEnabled bool `toml:"metered_budget_enabled"`

	// AutoDisableFailureRate (0.0–1.0) is the per-project failure-rate
	// threshold over the last AutoDisableWindow ticks at or above which the
	// scheduler will disable the project automatically. Default 0 = feature
	// off (SCHED-GAP-018). Operators opt in.
	AutoDisableFailureRate float64 `toml:"auto_disable_failure_rate"`
	// AutoDisableWindow is the number of recent ticks (per project) over
	// which the failure rate is computed for auto-disable.
	AutoDisableWindow int `toml:"auto_disable_window"`
	// AutoDisableMinTicks is the minimum number of ticks a project must have
	// within the window before it can be auto-disabled (sample-size guard).
	AutoDisableMinTicks int `toml:"auto_disable_min_ticks"`
	// FailureWindow is the number of recent ticks (per project) used by the
	// /api/v1/status per-project failure-rate breakdown. Independent of the
	// auto-disable window so the dashboard can stay readable even when
	// auto-disable is off.
	FailureWindow int `toml:"failure_window"`

	// ID (REMOTE-003, §1) is this scheduler's federation identity — the
	// value stamped on every projects/ticks/events row it writes and the
	// id peers use to address it. Empty = the host-derived default (the
	// short hostname, resolved by ResolveDefaultSchedulerID in main.go).
	// Precedence: TOML [scheduler] id < SCHEDULER_ID env. There is no CLI
	// flag layer: identity is per-deployment, not per-invocation.
	ID string `toml:"id"`
}

// BlackoutWindow defines a peak-pricing window during which the scheduler
// applies a cooldown multiplier to reduce API costs. All times are UTC.
// If Multiplier <= 0, the project is not spawned during this window.
//
// Example: DeepSeek peak hours 01:00-04:00 and 06:00-10:00 UTC at 2x price,
// weekdays only (DeepSeek official card 2026-08-23: off-peak all day weekends,
// Beijing time — weekends are Sat/Sun Beijing = UTC+8).
type BlackoutWindow struct {
	Start        string  `toml:"start"`         // "HH:MM" in UTC (e.g. "01:00")
	End          string  `toml:"end"`           // "HH:MM" in UTC (e.g. "04:00")
	Multiplier   float64 `toml:"multiplier"`    // e.g. 2.0 = double cooldown, 0 = skip entirely
	WeekdaysOnly bool    `toml:"weekdays_only"` // apply only Mon-Fri (Beijing time); weekends all off-peak
}

// ActiveMultiplier returns the slowdown multiplier for the given time.
// Returns 1.0 (no slowdown) if now is not inside any blackout window.
// Returns 0 if Multiplier <= 0 (skip/project blackout).
func ActiveMultiplier(windows []BlackoutWindow, now time.Time) (float64, bool) {
	for _, w := range windows {
		// Weekday check in BEIJING time (UTC+8) — DeepSeek's weekend rule is
		// defined in Beijing time; Sat/Sun Beijing = off-peak all day.
		if w.WeekdaysOnly {
			bj := now.UTC().Add(8 * time.Hour)
			if bj.Weekday() == time.Saturday || bj.Weekday() == time.Sunday {
				continue
			}
		}
		startH, startM := parseHM(w.Start)
		endH, endM := parseHM(w.End)
		// INT-CI-169: evaluate the window anchored on now's UTC day AND the
		// previous UTC day. Same-day anchoring alone never matches the
		// early-morning side of an overnight window (e.g. 23:00-02:00 at
		// 00:30 UTC), and it mis-places a start that fell on the previous
		// calendar day.
		inWindow := false
		for _, base := range []time.Time{now.UTC(), now.UTC().AddDate(0, 0, -1)} {
			start := time.Date(base.Year(), base.Month(), base.Day(), startH, startM, 0, 0, time.UTC)
			end := time.Date(base.Year(), base.Month(), base.Day(), endH, endM, 0, 0, time.UTC)
			if end.Before(start) || end.Equal(start) {
				end = end.Add(24 * time.Hour) // overnight window
			}
			if (now.After(start) || now.Equal(start)) && now.Before(end) {
				inWindow = true
				break
			}
		}
		if inWindow {
			if w.Multiplier <= 0 {
				return 0, true // in blackout — skip entirely
			}
			return w.Multiplier, true
		}
	}
	return 1.0, false
}

func parseHM(s string) (int, int) {
	parts := strings.SplitN(s, ":", 2)
	h, _ := strconv.Atoi(parts[0])
	m := 0
	if len(parts) > 1 {
		m, _ = strconv.Atoi(parts[1])
	}
	return h, m
}

// GatewayConfig covers the Hermes gateway HTTP API used to spawn foreman
// ticks (FEAT-003). An empty URL falls back to exec.Command. Key supports
// ${VAR} env-var interpolation at TOML load time.
type GatewayConfig struct {
	URL         string `toml:"url"`
	Key         string `toml:"key"`
	ForemanHome string `toml:"foreman_home"`
}

// CrierConfig (REMOTE-004, §3 visibility flow) covers the Crier bus client —
// the transport that publishes tick-terminal and lane-state events to the
// federation topic and subscribes to peer events. `enabled` defaults to
// FALSE: off is a pure no-op (no connections are ever opened), and a
// disabled or unreachable bus must never block or fail a tick (the
// autonomy law — publish is best-effort, failures are logged and dropped).
// `token` is the opt-in relay bearer credential (Crier CR_AUTH_TOKEN);
// it may also come from the CRIER_AUTH_TOKEN environment variable, which
// wins over the TOML value (credentials never live in argv, GAP-038).
// `topics` is the subscriber's wildcard topic list (default
// `sched.tick.>` — every scheduler's tick topic); an empty list disables
// subscription while publishing stays armed.
type CrierConfig struct {
	URL     string   `toml:"url"`
	Token   string   `toml:"token"`
	Enabled bool     `toml:"enabled"`
	Topics  []string `toml:"topics"`
}

// DuckBrainConfig covers the DuckBrain memory sync subsystem.
type DuckBrainConfig struct {
	Namespace string `toml:"namespace"`
	URL       string `toml:"url"`
}

// FederationAllowConfig is one caller's published read-allow list
// (REMOTE-013, federation-query-spec §4: "Read is scoped, not open"). The
// key is the CALLER identity as it appears in the federation audit rows —
// "*" names the fleet-wide default every caller inherits; a specific
// caller's own row wins over "*" in both directions. `ops` is the set of
// §2.3 catalogue op ids the caller may read ("peer.status", "queue.get",
// …). Blank ops are dropped at resolve time (a blank allow is unset, never
// a grant). There is deliberately NO [federation] allow = [...] scalar
// form in the wire schema: the table form is the per-peer scoping the spec
// names, and a bare list would silently widen every caller.
type FederationAllowConfig struct {
	Ops []string `toml:"ops"`
}

// FederationConfig (REMOTE-013, federation-query-spec §4) configures the
// per-caller read policy for THIS scheduler's federation query surface.
// Empty = the deny-all policy (fail-closed): every federation read — on
// every transport — is refused with op_not_allowed until the operator
// explicitly publishes ops. Resolved once at boot into
// api.ResolveFederationReadPolicy and armed via
// api.Server.SetFederationReadPolicy (main.go).
type FederationConfig struct {
	// Allow maps caller identity → published op set. TOML key: the caller
	// id, or "*" for the fleet-wide default:
	//
	//   [federation.allow."*"]
	//   ops = ["fleet.status", "queue.get"]
	//   [federation.allow."primary-01"]
	//   ops = ["fleet.status"]
	Allow map[string]FederationAllowConfig `toml:"allow"`
}

// RootConfig is the top-level structure decoded from a schedulerd.toml
// (the FEAT-005 unified config file). It wraps the daemon/scheduler/
// gateway/duckbrain/api sections plus the existing fleet definitions, which
// can live in the same file or a fleet-only file loaded via the legacy
// LoadFleetConfig entrypoint. The [[projects]] and [[namespaces]]
// array-of-tables slices allow the same project/namespace to be defined
// declaratively and in order.
type RootConfig struct {
	Daemon     DaemonConfig    `toml:"daemon"`
	Scheduler  SchedulerConfig `toml:"scheduler"`
	Gateway    GatewayConfig   `toml:"gateway"`
	DuckBrain  DuckBrainConfig `toml:"duckbrain"`
	API        APIConfig       `toml:"api"`
	Crier      CrierConfig     `toml:"crier"`
	Projects   []ProjectDef    `toml:"projects"`
	Namespaces []NamespaceDef  `toml:"namespaces"`

	// Federation (REMOTE-013) is the per-caller read-policy layer; kept as
	// its own alignment group so adding it does not reflow the accepted
	// field block above.
	Federation FederationConfig `toml:"federation"`
	UsagePools UsagePoolsConfig `toml:"usage_pools"`
}

// UsagePoolsConfig defines the opt-in durable admission pools owned by this scheduler DB.
type UsagePoolsConfig struct {
	Enabled     bool                  `toml:"enabled"`
	ObserveOnly bool                  `toml:"observe_only"`
	LocalPoolID string                `toml:"local_pool_id"`
	Pools       []UsagePoolDef        `toml:"pools"`
	Memberships []UsagePoolMembership `toml:"memberships"`
}

// UsagePoolDef is one named concurrency pool in root configuration.
type UsagePoolDef struct {
	ID          string `toml:"id"`
	Kind        string `toml:"kind"`
	ActiveLimit int    `toml:"active_limit"`
	Enabled     *bool  `toml:"enabled"`
}

// UsagePoolMembership assigns a lane to an explicit pool.
type UsagePoolMembership struct {
	Lane    string   `toml:"lane"`
	PoolIDs []string `toml:"pool_ids"`
}

// APIConfig covers the HTTP API surface knobs (SCHED-GAP-1575-B).
type APIConfig struct {
	// ReadTimeout is the per-request deadline for the heavy DB-backed read
	// surfaces (/api/v1/status, /projects, /namespaces, /ticks), stored as a
	// duration string (e.g. "5s"). A step that exceeds it answers 504 naming
	// the stalled helper instead of hanging the handler on the single
	// serialized SQLite connection. Empty = the daemon flag default (5s).
	// Must be > 0 when set — the flag layer treats <= 0 as "keep default",
	// so a TOML "0s" here would be a silent no-op.
	ReadTimeout string `toml:"read_timeout"`
	// OperatorToken (SCHED-GAP-1602) is the shared operator credential for
	// the mutating routes. Empty = fail-closed: the mutation gate answers
	// 503 on every mutating route until a credential is configured. The
	// credential lives in env/TOML only — NEVER a CLI flag (GAP-038:
	// credentials in argv leak via ps).
	OperatorToken string `toml:"operator_token"`
	// OperatorUser + OperatorPassword (SCHED-GAP-1602) configure HTTP basic
	// mode — the browser path: the dashboard cannot send custom headers
	// without an extension, so the operator's browser authenticates via the
	// native basic prompt. Used only when operator_token is empty (token
	// mode wins). Setting exactly one of the pair is a load error.
	OperatorUser     string `toml:"operator_user"`
	OperatorPassword string `toml:"operator_password"`
}

// AsFleet returns a FleetConfig view of this RootConfig's Projects and
// Namespaces slices. The slices are shared (not copied) — callers should
// not mutate the result if the source RootConfig is still in use.
func (r *RootConfig) AsFleet() *FleetConfig {
	return &FleetConfig{
		Projects:   r.Projects,
		Namespaces: r.Namespaces,
	}
}

// ProjectDef mirrors the subset of database.Project fields that are
// meaningful to set declaratively (see internal/database/models.go).
// Fields left at their zero value get defaults matching the db schema,
// applied in loader.go when materializing the row.
type ProjectDef struct {
	Name             string   `toml:"name"`
	RepoURL          string   `toml:"repo_url"`
	Workdir          string   `toml:"workdir"`
	Weight           int      `toml:"weight"`             // default 10 if <= 0
	Priority         int      `toml:"priority"`           // default 5 if <= 0
	CooldownS        int      `toml:"cooldown_s"`         // default 7200 if <= 0 (2h baseline, 3-speed policy)
	DecayRate        float64  `toml:"decay_rate"`         // default 1.0 if <= 0
	Model            string   `toml:"model"`              // default DefaultModel
	Provider         string   `toml:"provider"`           // default DefaultProvider
	FallbackModel    string   `toml:"fallback_model"`     // SCHED-GAP-064: fallback model tier for the spawn chain; empty = no project fallback
	FallbackProvider string   `toml:"fallback_provider"`  // SCHED-GAP-064: fallback provider tier for the spawn chain
	NoGlobalFallback bool     `toml:"no_global_fallback"` // true → skip the spawner-level (env) fallback tier entirely
	ModelChain       []string `toml:"model_chain"`        // SCHED-GAP-075: ordered list of "model@provider" hops; empty = use model/provider + fallback fields
	IdleModel        string   `toml:"idle_model"`         // SCHED-GAP-065: idle-tick model tier — used when the project board has ZERO pending tasks; empty = no project idle tier (falls through to the regular chain)
	IdleProvider     string   `toml:"idle_provider"`      // SCHED-GAP-065: idle-tick provider tier
	DailyBudgetUSD   *float64 `toml:"daily_budget_usd"`   // SCHED-GAP-066: per-UTC-day spend cap; nil or <= 0 = unlimited
	WeeklyBudgetUSD  *float64 `toml:"weekly_budget_usd"`  // SCHED-GAP-066: per-UTC-week spend cap (Monday 00:00 UTC reset); nil or <= 0 = unlimited
	FinalBudgetUSD   *float64 `toml:"final_budget_usd"`   // SCHED-GAP-066: one-time lifetime spend cap, never resets; nil or <= 0 = unlimited
	GatewayKey       string   `toml:"gateway_key"`        // per-foreman Hermes gateway key; empty = shared --gateway-key
	// SCHED-GAP-1712: the per-LANE gateway endpoint. Empty = inherit the
	// lane's namespace gateway_url, then the daemon's [gateway].url — the
	// three-level resolution (lane > namespace > global) the dispatch path
	// applies per tick. Additive: a fleet that never sets it behaves exactly
	// as before this key existed.
	GatewayURL  string `toml:"gateway_url"`
	Command     string `toml:"command"`
	Prompt      string `toml:"prompt"`       // Bane 2026-08-27: extra foreman prompt; appended to namespace default_prompt unless prompt_mode="replace"
	PromptMode  string `toml:"prompt_mode"`  // Bane 2026-08-27: "append" (default) | "replace"
	NamespaceID string `toml:"namespace_id"` // optional FK → namespaces.id
	Deliver     string `toml:"deliver"`
	Enabled     *bool  `toml:"enabled"` // default true if nil
	// Adaptive cooldown (auto slow-down / speed-up) — OPT-IN per project.
	// adaptive_cooldown = true arms the no-progress streak escalator:
	// no_progress_threshold consecutive ticks with 0 commits AND no new
	// tasks.jsonl rows multiply cooldown_s by 2 up to cooldown_ceiling_s
	// (no explicit ceiling → the derived default 8 × floor, ADV-R10);
	// ANY progress resets cooldown_s to cooldown_floor_s (default: the
	// cooldown_s in force at enable time). Zero-valued numeric keys fall
	// back to the built-in defaults. Pinned like enabled/cooldown_s: a
	// project listed here without adaptive_cooldown is re-pinned to false
	// at every startup.
	AdaptiveCooldown    *bool `toml:"adaptive_cooldown"`
	CooldownFloorS      int   `toml:"cooldown_floor_s"`
	CooldownCeilingS    int   `toml:"cooldown_ceiling_s"`
	NoProgressThreshold int   `toml:"no_progress_threshold"`
	// SCHED-GAP-124: per-project admission-mode override; "" = inherit
	// namespace default. Valid values: "cooldown" | "tasks". Pins only
	// when explicitly set (GatewayKey-style conditional pin).
	AdmissionMode string `toml:"admission_mode"`
	// SCHED-GAP-141: per-project board-ownership override; "" = auto
	// (the tasks-mode waiver requires the board walk to resolve inside
	// this lane's own workdir), "owner" (this lane owns the board it
	// reads even when the path check cannot see it) | "shared" (this
	// lane reads a foreign board — always cooldown-paced). Pins only
	// when explicitly set (GatewayKey-style conditional pin).
	BoardOwnership string `toml:"board_ownership"`

	// SOL-CADENCE: the optional per-lane cadence target. nil leaves the row's
	// value untouched (NULL on the row → the target derives from the durable
	// cooldown pin), a pointer-to-zero is an explicit "no cadence opinion"
	// opt-out, and a positive value overrides the derived target. Pins only
	// when explicitly set (GatewayKey-style conditional pin), and drives
	// ORDERING ONLY — no admission gate reads it.
	TargetRunsPerDay *float64 `toml:"target_runs_per_day"`

	// SCHED-GAP-1682: the per-lane no-op verdict override. nil = the key is
	// absent — the row falls back to the lane-class derivation (satellites
	// may no-op, foremen may not); true/false is the explicit operator
	// override that wins in both directions and pins GatewayKey-conditionally
	// at boot (a keyless entry never rewrites an API-set value).
	NoopAllowed *bool `toml:"noop_allowed"`

	// SCHED-GAP-17000: how many CONSECUTIVE no-artifact ticks a lane may
	// accumulate before the scheduler suspends it. Absent (nil) = the
	// documented default; a present value must be >= the warn streak, or the
	// suspension would land before the warning it is meant to follow.
	DryRunThrottle *int `toml:"dry_run_throttle"`
}

// NamespaceDef mirrors the subset of database.Namespace fields that are
// meaningful to set declaratively. ID is the only required field.
type NamespaceDef struct {
	ID            string   `toml:"id"`
	Weight        int      `toml:"weight"`         // default 10 if <= 0
	Reserved      float64  `toml:"reserved"`       // default 1 if <= 0
	HardCap       int      `toml:"hard_cap"`       // default 100 if <= 0
	MaxConcurrent int      `toml:"max_concurrent"` // 0 = unlimited (global --max-concurrent still applies); positive = max ticks running at once in this namespace
	Enabled       *bool    `toml:"enabled"`        // default true if nil
	Description   string   `toml:"description"`
	DefaultPrompt string   `toml:"default_prompt"` // Bane 2026-08-27: foreman prompt default for all projects in this namespace; empty = built-in
	ModelChain    []string `toml:"model_chain"`    // Bane 2026-08-27: namespace-level model chain ("model@provider" hops); tier between project chain and router
	// SCHED-GAP-1712: the namespace's gateway endpoint and credential — the
	// MIDDLE tier of the three-level resolution. A member lane with no
	// gateway_url of its own inherits GatewayURL; its gateway_key resolves
	// lane > namespace > shared --gateway-key the same way. Empty = inherit
	// from below (global), so an unset namespace changes nothing.
	GatewayURL string `toml:"gateway_url"`
	GatewayKey string `toml:"gateway_key"`
	// S12 concurrent wave scheduling (SCHED-GAP-109), all default-off:
	// wave_enabled = false leaves namespace behavior byte-identical.
	WaveEnabled     *bool  `toml:"wave_enabled"`      // optional; default false (waves off)
	WaveTickTimeout string `toml:"wave_tick_timeout"` // duration string; "" = inherit scheduler tick timeout (S12 §4)
	WaveWorkersCap  int    `toml:"wave_workers_cap"`  // max concurrent worker processes across the namespace's running ticks; 0 = unlimited (S12 §6)
	// SCHED-GAP-124: namespace admission mode — "cooldown" (default, cron)
	// or "tasks" (work-driven: non-perpetual pending board work admits
	// immediately). Pins via the namespace upsert at load time.
	AdmissionMode string `toml:"admission_mode"`
	// SCHED-GAP-125: namespace load-gate opt-out — "off" exempts this
	// namespace's projects from the global --load-gate-threshold deferral
	// (always-on infra lanes). Empty = gate applies when enabled globally.
	// Pins via the namespace upsert at load time.
	LoadGate string `toml:"load_gate"`
	// SCHED-GAP-1674: builder no-artifact guard config, pinned via the
	// namespace upsert at load time when the keys are present.
	// reporter_class = "reporter" exempts this namespace's lanes (their
	// declared product is a report/DuckBrain key, not a commit — the
	// satellite -sync/-qa/-pm/-dogfood/-review families).
	ReporterClass string `toml:"reporter_class"`
	// NoArtifactWindow overrides T (the zero-write window before the guard
	// nudges / aborts) for this namespace. Duration string; "" = 20m default.
	NoArtifactWindow string `toml:"no_artifact_window"`
	// NoArtifactReconFloor overrides N (the minimum interaction floor) for
	// this namespace. Integer as string; "" = 25 default.
	NoArtifactReconFloor string `toml:"no_artifact_recon_floor"`
	// SCHED-GAP-1755: the namespace's /v1/responses PER-TURN deadline as a
	// duration string. "" (key absent) leaves the live DB value untouched —
	// the GatewayKey-conditional pattern, so an API/situation-room change
	// survives a restart with a keyless entry. A non-empty value pins the
	// row: "0s" exempts the namespace's lanes from the per-turn deadline
	// (duckbrain-sync's long DuckBrain writes emit no gateway progress
	// events); any positive duration overrides the global 30m knob for the
	// namespace. Replacement for the old fleet-wide 30m wall on this family.
	TurnDeadline string `toml:"turn_deadline"`
}
