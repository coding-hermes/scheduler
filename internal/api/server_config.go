package api

import (
	"net/http"
	"time"

	"github.com/coding-hermes/scheduler/internal/scheduler"
)

// GatewayConfigSnapshot is the gateway section of the resolved config
// exposed by GET /api/v1/config. The key is masked at set time — the
// plaintext gateway key never reaches the wire.
type GatewayConfigSnapshot struct {
	URL            string `json:"url"`
	Key            string `json:"key"` // masked (first 4 chars + "****"); empty when unset
	ForemanHome    string `json:"foreman_home"`
	NoExecFallback bool   `json:"no_exec_fallback"`
}

// DuckBrainConfigSnapshot is the duckbrain section of the resolved config
// exposed by GET /api/v1/config.
type DuckBrainConfigSnapshot struct {
	Namespace string `json:"namespace"`
	URL       string `json:"url"`
}

// ResolvedConfig is a startup-time snapshot of the daemon's ACTIVE
// three-layer configuration (TOML file < env vars < CLI flags), captured
// in main.go after TOML/env resolution and exposed read-only via
// GET /api/v1/config for operator introspection (SCHED-GAP-034).
// Durations are rendered as Go duration strings (e.g. "30s", "2h").
type ResolvedConfig struct {
	// ForemanRoutingMode is the boot-resolved orchestration policy (router/fixed).
	ForemanRoutingMode string `json:"foreman_routing_mode"`
	DBPath             string `json:"db_path"`
	Listen             string `json:"listen"`
	// PublicURL (SCHED-GAP-1607): the dashboard base URL link-mode tick
	// reports are built from; "" = not configured (link degrades to full).
	PublicURL     string `json:"public_url"`
	MinInterval   string `json:"min_interval"`
	MaxInterval   string `json:"max_interval"`
	NumLevels     int    `json:"num_levels"`
	WeightBudget  int    `json:"weight_budget"`
	MaxConcurrent int    `json:"max_concurrent"`
	TickTimeout   string `json:"tick_timeout"`
	// BudgetSource (ADV-R09/G8): which config layer owned the effective
	// weight_budget — "toml", "env", "flag", or "flag-default" (no layer
	// set it; the documented unset behavior of 100 weight units applies).
	BudgetSource string `json:"budget_source"`
	// GatewayResponseTimeout (SCHED-GAP-117): the per-turn deadline for a
	// gateway /v1/responses POST — "0s" means disabled (the POST runs on the
	// tick deadline alone).
	GatewayResponseTimeout string `json:"gateway_response_timeout"`
	// GatewayTransientRetries (SCHED-GAP-1681): the bounded transient-gateway
	// retry count — how many times a transient POST failure is retried on
	// the same model/provider pair with the same session key. 0 = single
	// attempt (retry loop off). Default 3.
	GatewayTransientRetries int `json:"gateway_transient_retries"`
	// APIReadTimeout (SCHED-GAP-1575-B): the per-request deadline armed for
	// the heavy DB-backed read surfaces (/api/v1/status, /projects,
	// /namespaces, /ticks). A step that exceeds it answers 504 naming the
	// stalled helper. Default "5s"; set from --api-read-timeout /
	// SCHEDULER_API_READ_TIMEOUT / [api] read_timeout. This reports the
	// ARMED value: SetReadTimeout writes it here and the runtime reads the
	// same duration, so the introspection surface cannot drift from the
	// deadline actually enforced.
	APIReadTimeout string `json:"api_read_timeout"`
	// SlotPatience (ADV-R08/G3): how long a spawn waits for a free slot
	// before the project is dropped (the drop emits a MEDIUM slot_pool
	// event). Default "5m0s".
	SlotPatience string `json:"slot_patience"`
	// TasksPacing (SCHED-GAP-136): minimum post-tick spacing before a
	// tasks-mode project re-admits, plus up to 20% jitter applied at
	// decision time. "0s" = disabled. Default "1m0s" in the fleet binary.
	TasksPacing string `json:"tasks_pacing"`
	// LoadGateThreshold (SCHED-GAP-125): defer new spawns while the 1-minute
	// load average is at or above this value. 0 = the gate is off.
	LoadGateThreshold     float64 `json:"load_gate_threshold"`
	LoadGateHardThreshold float64 `json:"load_gate_hard_threshold"`

	// SpawnMemLimitMB (ADV-R11, GAP-048 cure): per-spawn RLIMIT_AS memory
	// cap in MiB for spawned foreman processes. 0 = off (default — no
	// limit call at all). NOT an admission gate: every selected project
	// still spawns; the cap constrains the spawned process's resources at
	// spawn time and is inherited by its workers.
	SpawnMemLimitMB int64 `json:"spawn_mem_limit_mb"`
	// SessionSilenceGrace (SCHED-GAP-1707): the session-silence watchdog's
	// grace period — a gateway tick whose session shows no token delta and
	// no tool activity for this long is terminated with
	// failure_reason=session_silent. "0s" = disabled (the default).
	SessionSilenceGrace string `json:"session_silence_grace"`
	// SessionPollLoopMinTicks (SCHED-GAP-1698): the poll-loop idle guard's
	// per-stride tool-call minimum — a gateway tick whose session shows a
	// confirmed sleep-poll tool cycle at this density is terminated with
	// failure_reason=sleep_poll. 0 = disabled (the default).
	SessionPollLoopMinTicks int `json:"session_poll_loop_min_ticks"`
	// GatewayHangCaptureAfter (SCHED-GAP-17042): the capture-first
	// gateway-hang diagnostics threshold — a gateway POST with no real
	// stream activity for this long snapshots the three hang artifacts
	// (log excerpt, process memory, in-flight request dump) before any
	// restart. "0s" = disabled (the library default; the daemon default
	// is 3m).
	GatewayHangCaptureAfter string `json:"gateway_hang_capture_after"`
	// ModelRatesFile (ADV-R09/G8): path to a JSON price-sticker file applied
	// over the builtin maps at startup (refresh without rebuild). Empty = the
	// builtin 2026-08 stickers.
	ModelRatesFile         string                  `json:"model_rates_file"`
	NamespaceMode          bool                    `json:"namespace_mode"`
	AutoDisableFailureRate float64                 `json:"auto_disable_failure_rate"`
	AutoDisableWindow      int                     `json:"auto_disable_window"`
	AutoDisableMinTicks    int                     `json:"auto_disable_min_ticks"`
	FailureWindow          int                     `json:"failure_window"`
	Gateway                GatewayConfigSnapshot   `json:"gateway"`
	DuckBrain              DuckBrainConfigSnapshot `json:"duckbrain"`
}

// SetResolvedConfig stores the resolved-config snapshot served by
// GET /api/v1/config (SCHED-GAP-034). The gateway key is masked before
// storage so the plaintext key can never leak through the endpoint.
// It also (re)builds the urgency calculator for GET /api/v1/queue (GAP-054)
// from the resolved interval range; an absent or unparseable range leaves
// the calculator nil (listQueue falls back to priority-only scores).
func (s *Server) SetResolvedConfig(cfg ResolvedConfig) {
	cfg.Gateway.Key = maskGatewayKey(cfg.Gateway.Key)
	s.resolvedConfig = cfg
	s.urgencyCalc = newUrgencyCalculatorFromConfig(cfg)
}

// newUrgencyCalculatorFromConfig builds the scheduler's urgency calculator
// from a resolved interval range, or nil when the range is missing or
// unparseable (MinInterval/MaxInterval must parse as Go durations and
// NumLevels must be > 0). It mirrors the daemon's NewUrgencyCalculator call
// in internal/scheduler/loop.go so the API's urgency scores match the
// engine's ordering exactly.
func newUrgencyCalculatorFromConfig(cfg ResolvedConfig) *scheduler.UrgencyCalculator {
	if cfg.NumLevels <= 0 {
		return nil
	}
	minI, err := time.ParseDuration(cfg.MinInterval)
	if err != nil {
		return nil
	}
	maxI, err := time.ParseDuration(cfg.MaxInterval)
	if err != nil {
		return nil
	}
	return scheduler.NewUrgencyCalculator(minI, maxI, cfg.NumLevels)
}

// urgencyCalculator returns the server's urgency calculator, lazily
// rebuilding it from the resolved-config snapshot on first use when
// SetResolvedConfig did not produce one (e.g. an unparseable range at set
// time that is later corrected). Returns nil when no usable config exists.
func (s *Server) urgencyCalculator() *scheduler.UrgencyCalculator {
	if s.urgencyCalc != nil {
		return s.urgencyCalc
	}
	s.urgencyCalc = newUrgencyCalculatorFromConfig(s.resolvedConfig)
	return s.urgencyCalc
}

// maskGatewayKey masks a gateway API key for introspection: first 4 chars
// plus "****" (empty stays empty, short keys become "****").
func maskGatewayKey(key string) string {
	if key == "" {
		return ""
	}
	if len(key) <= 4 {
		return "****"
	}
	return key[:4] + "****"
}

// config returns the resolved three-layer configuration snapshot
// (TOML < env vars < CLI flags) captured at startup (SCHED-GAP-034).
// SCHED-GAP-1738: the federation read policy summary is rendered alongside
// the static config so an operator who boots the daemon and probes
// /api/v1/config sees the deny-all posture (or the armed callers) without
// having to parse refusal envelopes.
func (s *Server) config(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, 405, "GET only")
		return
	}
	out := struct {
		ResolvedConfig
		Federation FederationPolicySummary `json:"federation"`
	}{
		ResolvedConfig: s.resolvedConfig,
		Federation:     s.federationReadPolicy().summary(),
	}
	writeJSON(w, 200, out)
}
