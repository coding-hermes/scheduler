package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	_ "net/http/pprof" // registers handlers on DefaultServeMux
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/coding-hermes/scheduler/internal/agentlog"
	"github.com/coding-hermes/scheduler/internal/api"
	"github.com/coding-hermes/scheduler/internal/blocks"
	"github.com/coding-hermes/scheduler/internal/bus"
	"github.com/coding-hermes/scheduler/internal/clock"
	"github.com/coding-hermes/scheduler/internal/config"
	"github.com/coding-hermes/scheduler/internal/dashboard"
	"github.com/coding-hermes/scheduler/internal/database"
	"github.com/coding-hermes/scheduler/internal/lanehook"
	"github.com/coding-hermes/scheduler/internal/mcp"
	"github.com/coding-hermes/scheduler/internal/scheduler"
	"github.com/coding-hermes/scheduler/internal/sync"
	"github.com/coding-hermes/scheduler/internal/version"
)

// BulkSimBeat is RunBulkSim's ticker period: at most 8 ticks fire per beat.
const BulkSimBeat = 500 * time.Millisecond

// envGatewayHangCaptureAfter (SCHED-GAP-17042) is the env layer for the
// gateway-hang capture threshold (TOML [scheduler]
// gateway_hang_capture_after sits below it). "0s" disables capture.
const envGatewayHangCaptureAfter = "SCHEDULER_GATEWAY_HANG_CAPTURE_AFTER"

// BulkSimWindow derives the --sim-count context timeout from the requested
// tick count (SCHED-GAP-1629): ceil(count/8) beats of 500ms plus a fixed
// headroom for fixture load and the 1s simulated-completion sleep. Beats are
// consumed on ANY clock — under SCHEDULER_TIME_MODE=sim they cost ~0 real
// time, on the real clock they are wall time.
func BulkSimWindow(count int) time.Duration {
	beats := (count + 7) / 8
	if beats < 1 {
		beats = 1
	}
	const bulkHeadroom = 10 * time.Second
	return time.Duration(beats)*BulkSimBeat + bulkHeadroom
}

// tlsPairValid enforces the all-or-nothing TLS flag pair (SCHED-GAP-1600).
//
// A half-configured pair must refuse to boot instead of falling back to
// cleartext. An operator who set only --tls-cert believes the dashboard is on
// an HTTPS origin; a silent cleartext fallback would leave the browser on an
// insecure origin, permanently denying Notification and serviceWorker — the
// exact defect the flags exist to remove — while every boot line looked fine.
func tlsPairValid(certFile, keyFile string) error {
	if (certFile == "") == (keyFile == "") {
		return nil
	}
	return fmt.Errorf("TLS requires BOTH --tls-cert and --tls-key (cert=%q key=%q); refusing to boot half-configured rather than silently serving cleartext", certFile, keyFile)
}

// serveDashboard starts the dashboard/API/MCP server and blocks (SCHED-GAP-1600).
//
// With a cert/key pair it serves the SAME handler tree over TLS, so the origin
// becomes a browser secure context and the auth surface is byte-identical to
// the cleartext listener — this function changes the transport, never the
// authorization. With an empty pair it serves the historical plain HTTP
// listener, so existing deployments are untouched.
func serveDashboard(srv *http.Server, ln net.Listener, certFile, keyFile string) error {
	if certFile == "" && keyFile == "" {
		return srv.Serve(ln)
	}
	if err := tlsPairValid(certFile, keyFile); err != nil {
		return err
	}
	// ServeTLS over an already-bound listener: the TLS config, certificate
	// load and h2 ALPN advertisement are identical to ListenAndServeTLS, but
	// the socket is opened by the caller first so a bind failure can never be
	// mistaken for a successful start (QA-CHS-194).
	return srv.ServeTLS(ln, certFile, keyFile)
}

var loadGateHardThreshold = flag.Float64("load-gate-hard-threshold", 0, "Load ceiling for background lanes; 0 preserves the single threshold")

func main() {
	// S13: `schedulerd hooks ...` is an operator surface, not a daemon mode, so
	// it short-circuits before the flag set below. `hooks preview` answers "what
	// command will this lane run, exactly?" without a running daemon and
	// without executing anything — the question that had no answer while this
	// feature sat armed-but-unproven.
	if len(os.Args) > 1 && os.Args[1] == "hooks" {
		os.Exit(runHooksCommand(os.Args[2:]))
	}
	dbPath := flag.String("db", os.ExpandEnv("$HOME/.hermes/coding-hermes/scheduler.db"), "SQLite database path")
	listen := flag.String("listen", "127.0.0.1:9090", "HTTP listen address")
	// SCHED-GAP-1600: optional TLS front. Browser Notifications and service
	// workers are refused outright on the plain-HTTP tailnet forward — the
	// origin is not a secure context, so it is not a permission the operator
	// can grant. Serving this daemon's own handler tree over TLS gives remote
	// devices a secure origin without a second proxy in the path.
	tlsCert := flag.String("tls-cert", "", "Path to a PEM certificate chain; set together with --tls-key to serve the dashboard/API/MCP over HTTPS (a browser SECURE CONTEXT, required for Notifications and service workers — SCHED-GAP-1600); empty = plain HTTP. Env: SCHEDULER_TLS_CERT")
	tlsKey := flag.String("tls-key", "", "Path to the PEM private key matching --tls-cert; the pair is all-or-nothing (a half-configured pair refuses to boot rather than silently serving cleartext). Env: SCHEDULER_TLS_KEY")
	// SCHED-GAP-1607: public dashboard origin for link-mode tick-report
	// delivery (deliver_mode=link). Empty = not configured → link mode
	// degrades to full. Also SCHEDULER_PUBLIC_URL env override below.
	publicURL := flag.String("public-url", "", "Public base URL of the dashboard (e.g. https://sched.example.com) used to build tick-report permalinks for deliver_mode=link; empty = link mode falls back to full. Env: SCHEDULER_PUBLIC_URL")
	minInterval := flag.Duration("min-interval", 30*time.Second, "Fastest tick interval")
	maxInterval := flag.Duration("max-interval", 24*time.Hour, "Slowest tick interval")
	numLevels := flag.Int("num-levels", 10, "Number of priority levels")
	weightBudget := flag.Int("budget", 100, "Weight budget")
	maxConcurrent := flag.Int("max-concurrent", 10, "Max concurrent foremen")
	namespaceMode := flag.Bool("namespace-mode", false, "Enable multi-namespace scheduling")
	tickTimeout := flag.Duration("tick-timeout", 21600*time.Second, "Maximum tick duration before timeout (6h)")
	// SCHED-GAP-1575-B: per-request deadline for the heavy DB-backed read
	// surfaces of the HTTP API (/api/v1/status, /projects, /namespaces,
	// /ticks). The daemon opens ONE serialized SQLite connection, so a single
	// stalled helper previously hung the whole handler with no bytes and no
	// status code (measured 2026-09-24: /api/v1/status timed out at 8s while
	// /live answered in 0.6ms). A step that exceeds this deadline now answers
	// 504 naming the stalled helper. 0 or negative = keep the 5s default.
	apiReadTimeout := flag.Duration("api-read-timeout", 5*time.Second, "Per-request deadline for the heavy read API surfaces (/api/v1/status, /projects, /namespaces, /ticks); a stalled DB helper returns 504 naming the helper instead of hanging the handler (SCHED-GAP-1575-B; <= 0 = keep the 5s default)")
	// SCHED-GAP-117: shorter per-turn deadline for a single gateway
	// /v1/responses POST. A hung POST previously consumed the whole
	// --tick-timeout slot undetected; the turn deadline trips first and
	// fails the tick as "stalled". Effective POST deadline is
	// min(--gateway-response-timeout, --tick-timeout).
	gatewayResponseTimeout := flag.Duration("gateway-response-timeout", 30*time.Minute, "Per-turn deadline for a gateway /v1/responses POST; a stalled POST fails the tick before --tick-timeout (SCHED-GAP-117; 0 disables)")
	// SCHED-GAP-1681: bounded transient-gateway retry count (the GAP-080
	// loop). A transient failure (HTTP 5xx, refused dial, SSE stream ended
	// without a terminal event, body read/unmarshal) is retried up to N
	// times on the SAME model/provider pair with the SAME session key
	// (X-Hermes-Session-Key: the tick id), so the gateway re-attaches the
	// session and the agent resumes where the stream died. Every POST is
	// counted on gateway_trace.Attempts and the new ticks.attempts column.
	// 0 = single attempt (retry loop off); negative is ignored at the
	// setter. Default 3 = the pre-1681 hardcoded value.
	gatewayTransientRetries := flag.Int("gateway-transient-retries", 3, "Bounded transient-gateway retry count for the GAP-080 loop (SCHED-GAP-1681): a 5xx/refused-dial/SSE-drop is retried up to N times on the same model/provider pair with the SAME session key (session continuation); every POST lands on gateway_trace.Attempts and ticks.attempts. 0 = single attempt (retry off); default 3. Env: SCHEDULER_GATEWAY_TRANSIENT_RETRIES")
	// ADV-R08/G3: slot-wait patience — how long a spawn waits for a free
	// slot before the project is dropped (the drop emits a MEDIUM
	// slot_pool event). Default keeps the historical hardcoded 5m window.
	slotPatience := flag.Duration("slot-patience", 5*time.Minute, "How long a tick waits for a free slot before being dropped; the drop emits an event (ADV-R08/G3)")
	tasksPacing := flag.Duration("tasks-pacing", 60*time.Second, "Minimum post-tick spacing before a tasks-mode project re-admits, +up to 20% jitter (SCHED-GAP-136); 0 = disabled. Library default 0; the fleet binary ships 60s. Composes with (never replaces) failure backoff")
	loadGateThreshold := flag.Float64("load-gate-threshold", 0, "Defer new spawns while the 1-minute load average is at or above this value (SCHED-GAP-125); 0 = disabled. Work is deferred, not dropped — it runs once load drops. Namespaces opt out via load_gate='off'")
	featurePruneWeeks := flag.Int("feature-prune-weeks", 8, "Prune window (weeks) for the dead-feature reaper (SCHED-GAP-131): /api/v1/features/prune-candidates flags mechanisms whose last proven use is older than this (or never used). Flag only — nothing is auto-deleted")
	// REMOTE-003 (§2): peer freshness window — a peer whose last heartbeat is
	// older than this renders stale=true (never "down") on GET /api/v1/peers.
	peerWindow := flag.Int("peer-freshness-window", database.PeerFreshnessWindowDefault, "REMOTE-003: peer freshness window in seconds — a peer heartbeating less recently renders stale=true (never \"down\") on GET /api/v1/peers; env SCHEDULER_PEER_FRESHNESS_WINDOW")
	spawnMemLimitMB := flag.Int64("spawn-mem-limit-mb", 0, "Per-spawn RLIMIT_AS memory cap in MiB applied to spawned foreman processes (ADV-R11, GAP-048 cure); 0 = off (default). NOT an admission gate — every selected project still spawns; the cap constrains the spawned process's resources at spawn time (inherited by its workers). Best-effort: a failed cap WARNs and the spawn continues")
	boardStasisGate := flag.Bool("board-stasis-gate", true, "SCHED-GAP-1678: exclude a cooldown-mode BUILDER lane from selection while its board file has NOT changed since its previous completed tick (mtime+size+content-digest fingerprint; tasks-mode and reporter-class lanes are exempt, an unreadable board fails open, no cooldown is consumed, and an operator ForceEvaluate bypasses it for one pass). true = armed (fleet default); false = pre-gate scheduling, byte-identical. Env: SCHEDULER_BOARD_STASIS_GATE")
	hooksFile := flag.String("hooks-file", os.ExpandEnv("$HOME/.hermes/hooks.toml"), "S13 lane hooks: path to the ordered pre/post hook definition file. Missing file = no hooks (the pre-S13 behaviour). Env: SCHEDULER_HOOKS_FILE")
	// SCHED-GAP-1707: session-silence watchdog grace. A gateway tick whose
	// Hermes-state telemetry shows no token delta and no tool activity for
	// this long is cancelled early with failure_reason=session_silent and
	// the quiet duration on ticks.session_silence_s. 0 = off (the default —
	// the watchdog only arms when an operator says so). It never kills a
	// producing session; cooldowns and the "no timeout backoff" chain are
	// untouched.
	sessionSilenceGrace := flag.Duration("session-silence-grace", 0, "SCHED-GAP-1707: terminate a gateway tick whose session shows no token delta and no tool activity for this long (failure_reason=session_silent, quiet duration on the tick row); 0 = disabled (default). Never kills a producing session. Env: SCHEDULER_SESSION_SILENCE_GRACE")
	// SCHED-GAP-1698: poll-loop idle guard. A gateway tick whose session's
	// tool activity is a confirmed sleep-poll cycle — sleep-led or
	// read-only status probes at a fixed cadence in two consecutive
	// 5-minute strides, zero advancement, 4 consecutive guard passes — is
	// cancelled with failure_reason=sleep_poll. The value is the per-stride
	// tool-call minimum; the built-in floor is 6 (values 1-5 clamp up), 0 =
	// off (the default). It never kills a producing session: any non-poll
	// call in a stride, any gap past 10 minutes, or any unreadable telemetry
	// spares the tick; cooldowns and the no-timeout-backoff chain are
	// untouched.
	sessionPollLoopMinTicks := flag.Int("session-poll-loop-min-ticks", 0, "SCHED-GAP-1698: terminate a gateway tick whose session shows a confirmed sleep-poll tool cycle (sleep-led/read-only status probes at a fixed cadence, zero advancement) — this many tool calls per 5-minute stride, 4 consecutive passes (failure_reason=sleep_poll); 0 = disabled (default), values 1-5 clamp to the built-in floor of 6. Never kills a producing session. Env: SCHEDULER_SESSION_POLL_LOOP_MIN_TICKS")
	// SCHED-GAP-1594: per-tick git push behind a flag — web-primary updates.
	disableTickPush := flag.Bool("disable-tick-push", false, "SCHED-GAP-1594: skip the per-tick git push at tick exit (SCHED-GAP-1694's push-at-exit); ticks only update the web dashboard (tick rows, /api/v1/status, /health) and the fleet-strand-push cron is the only remaining pusher. Default false = backward compat (per-tick push stays on). Env: SCHEDULER_DISABLE_TICK_PUSH")
	meteredBudgetEnabled := false
	testVerifyFlag := flag.Int("test-verify", 0, "Run N-cycle correctness verification and exit")
	verifyBoardPath := flag.String("verify-board", "", "Check board closure-evidence violations (SCHED-GAP-085): exit 0 when no closed row is missing all of reasoning/commit_hash/worker_summary, exit 1 when any")
	reapThreshold := flag.Duration("session-reap-threshold", database.DefaultHermesReapStaleAfter, "Stale api_server session reap threshold (SCHED-GAP-089; default 24h)")
	reapSessions := flag.Bool("reap-sessions", false, "Run one SCHED-GAP-089 reap pass against the agent state store (~/.hermes/state.db) and exit — DRY-RUN by default, writes nothing")
	reapApply := flag.Bool("reap-sessions-apply", false, "With --reap-sessions: APPLY the pass — close selected sessions (ended_at + end_reason='reaped'). Without it the pass is a dry-run (SCHED-GAP-089)")
	sessionDBPath := flag.String("session-db", database.DefaultHermesSessionDBPath(), "Agent state database path for --reap-sessions (SCHED-GAP-089)")
	duckbrainNS := flag.String("duckbrain-ns", "scheduler", "DuckBrain namespace for sync (Bane 2026-08-27: sync consolidated under the scheduler namespace)")
	duckbrainURL := flag.String("duckbrain-url", "http://localhost:3000", "DuckBrain HTTP server URL")
	duckbrainInterval := flag.Duration("duckbrain-interval", 5*time.Minute, "DuckBrain sync interval (spool replay cadence)")
	simulate := flag.Bool("simulate", false, "Run in dry-run/simulation mode (no real spawning)")
	simSuccess := flag.Float64("sim-success", 0.85, "Simulated success rate (0.0-1.0)")
	simIdle := flag.Float64("sim-idle", 0.0, "Fraction of completed sim ticks with zero commits (0-1) — exercises adaptive-cooldown slow-down in dry-runs")
	simCount := flag.Int("sim-count", 0, "Generate N simulated ticks and exit (0 = run loop). NOTE: with the default real clock each 500ms ticker fires at most 8 ticks, so --sim-count N needs ~ceil(N/8)*0.5s + ~2s headroom; the 120s context window supports ~1900 ticks. On the real clock set SCHEDULER_TIME_MODE=sim SCHEDULER_TIME_SCALE=1000 (with --simulate) or keep --sim-count low")
	gatewayURL := flag.String("gateway-url", "http://127.0.0.1:8642", "Hermes gateway API URL (empty = use exec.Command)")
	gatewayKey := flag.String("gateway-key", os.Getenv("API_SERVER_KEY"), "Hermes gateway API key")
	modelRatesFile := flag.String("model-rates-file", os.Getenv("SCHEDULER_MODEL_RATES_FILE"), "JSON price-sticker file applied over the builtin model rates at startup (ADV-R09/G8): {as_of, models:{name:{in_per_m,out_per_m}}, providers:{...}} — refresh stickers without a rebuild")
	noExecFallback := flag.Bool("no-exec-fallback", true, "Deliberate permanent default: prevent local CLI spawn stampedes during gateway outages; drops are harness-side, not charged to the lane. Check the configured gateway and schedulerd POST-error logs, then retry after recovery")
	foremanHome := flag.String("foreman-home", os.ExpandEnv("$HOME/.hermes/foreman"), "HERMES_HOME path for foreman sessions")
	simSetup := flag.Bool("sim-setup", false, "Create test fixture with 13 dry-run projects (12 enabled + 1 disabled)")
	simTicks := flag.Int("sim-ticks", 10, "Number of evaluation ticks to run in sim-setup mode")
	configFile := flag.String("config", "", "Path to TOML fleet config file")
	failureWindow := flag.Int("failure-window", 100, "Number of recent ticks per project for /api/v1/status per-project failure-rate breakdown")
	autoDisableRate := flag.Float64("auto-disable-failure-rate", 0, "Per-project failure-rate threshold (0.0–1.0) for auto-disable; 0 = off (SCHED-GAP-018)")
	autoDisableWindow := flag.Int("auto-disable-window", 100, "Ticks per project over which auto-disable failure rate is computed")
	autoDisableMinTicks := flag.Int("auto-disable-min-ticks", 50, "Minimum ticks in window before auto-disable can fire")
	groupsFile := flag.String("groups-file", "", "JSONL file for deploy groups (default <db dir>/groups.jsonl when blocks store enabled; empty = default paths)")
	templatesFile := flag.String("templates-file", "", "JSONL file for deploy templates (default <db dir>/templates.jsonl when blocks store enabled; empty = default paths)")
	// SCHED-GAP-1647: the default is DERIVED at boot (resolveLogFile) unless
	// --log-file is passed explicitly — the path below is only the
	// production fallback for the default --db. A scratch instance with its
	// own -db logs to <db>.log instead of here.
	logFile := flag.String("log-file", defaultLogPath(), "Path to append structured tick logs (JSON lines); empty disables; default derived from --db (production db → scheduler.log, otherwise <db>.log); an explicit --log-file always wins")
	showConfigFlag := flag.Bool("show-config", false, "Print resolved config (CLI + env) as TOML and exit")
	schemaFlag := flag.Bool("schema", false, "Output JSON Schema for schedulerd.toml and exit")
	showVersion := flag.Bool("version", false, "Print version/build info and exit")
	flag.Parse()

	// ADV-R09/G8 — budget provenance: which config layer owned the effective
	// --budget value. flag.Visit reports ONLY explicitly-set flags; the env
	// and TOML layers below claim provenance when they apply. The chain is
	// flag > env > TOML > flag-default; no layer setting it is itself the
	// documented unset behavior: the fleet schedules against 100 weight
	// units (admission currency, NOT dollars).
	budgetSource := "flag-default"
	meteredBudgetSource := "default"
	// SCHED-GAP-1647: whether --log-file was explicitly set on the command
	// line. flag.Visit reports ONLY explicitly-set flags, so this is how the
	// log-path resolution below distinguishes "operator passed --log-file"
	// (the flag always wins, including an explicit empty value = disable the
	// file log) from "flag left at its default" (the path is derived from
	// --db so a scratch instance never appends into the production log).
	logFileSet := false
	// SCHED-GAP-1602: the operator credential — env/TOML ONLY, never a CLI
	// flag (GAP-038: credentials in argv are visible in ps and shell
	// history). Declared before the env-override block so --show-config and
	// --schema see the resolved value like every other knob. Basic mode
	// (operator_user + operator_password) resolves from TOML only.
	var operatorToken, operatorUser, operatorPassword string
	hardThresholdSet := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "load-gate-hard-threshold" {
			hardThresholdSet = true
		}
		if f.Name == "budget" {
			budgetSource = "flag"
		}
		if f.Name == "log-file" {
			logFileSet = true
		}
	})

	// --version exits before any state is touched (DB, gateway, ports).
	if *showVersion {
		fmt.Printf("schedulerd %s (commit: %s, built: %s)\n",
			version.Current(), version.CurrentCommit(), version.CurrentBuildDate())
		return
	}

	// Resolve SCHEDULER_* env-var overrides BEFORE the --schema/--show-config
	// early exits so those commands print EFFECTIVE values (DOGFOOD-012).
	// Previously this block ran after them and --show-config never saw env
	// overrides. Runtime daemon behavior is unchanged — the same resolution
	// happened before the loop was created.
	if os.Getenv("SCHEDULER_NAMESPACE_MODE") == "true" {
		*namespaceMode = true
	}

	// SCHED-GAP-018: auto-disable config — SCHEDULER_* env vars override CLI
	// flag defaults (Layer 2 > Layer 3 per the three-layer model). We resolve
	// before the loop is created.
	if v := os.Getenv("SCHEDULER_FAILURE_WINDOW"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			*failureWindow = n
		}
	}
	// ADV-R09/G8: weight budget env override (SCHEDULER_BUDGET), same
	// pattern — applies only when no explicit --budget flag was passed
	// (flag.Visit captured that above); a positive parseable int wins and
	// claims provenance.
	if v := os.Getenv("SCHEDULER_BUDGET"); v != "" && budgetSource == "flag-default" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			*weightBudget = n
			budgetSource = "env"
		}
	}
	// SCHED-GAP-127: opt-in metered USD gate. A valid env value outranks
	// the lower-precedence TOML layer, including an explicit false.
	if v := os.Getenv("SCHEDULER_METERED_BUDGET_ENABLED"); v != "" && meteredBudgetSource == "default" {
		if enabled, err := strconv.ParseBool(v); err == nil {
			meteredBudgetEnabled = enabled
			meteredBudgetSource = "env"
		} else {
			log.Printf("WARN: SCHEDULER_METERED_BUDGET_ENABLED=%q invalid — metered budget stays %v", v, meteredBudgetEnabled)
		}
	}
	// SCHED-GAP-117: per-turn gateway deadline env override, resolved BEFORE
	// --show-config/--schema so those print EFFECTIVE values (same pattern as
	// the auto-disable knobs above). Only a positive parseable duration wins.
	if v := os.Getenv("SCHEDULER_GATEWAY_RESPONSE_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			*gatewayResponseTimeout = d
		}
	}
	// ADV-R08/G3: slot-wait patience env override — same pattern. Only a
	// positive parseable duration wins (the drop always exists); an
	// invalid value WARNs and keeps the current value.
	if v := os.Getenv("SCHEDULER_SLOT_PATIENCE"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			*slotPatience = d
		} else {
			log.Printf("WARN: SCHEDULER_SLOT_PATIENCE=%q invalid — using %v", v, *slotPatience)
		}
	}
	// SCHED-GAP-136: tasks-mode post-tick pacing env override — same
	// pattern. 0 or invalid keeps the flag value (60s in the fleet binary;
	// an explicit SCHEDULER_TASKS_PACING=0 DISABLES pacing — the escape
	// hatch for a lane that must tick continuously).
	if v := os.Getenv("SCHEDULER_TASKS_PACING"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d >= 0 {
			*tasksPacing = d
		} else {
			log.Printf("WARN: SCHEDULER_TASKS_PACING=%q invalid — using %v", v, *tasksPacing)
		}
	}
	// SCHED-GAP-1575-B: heavy-read API deadline env override — same pattern.
	// Only a positive parseable duration wins; an invalid value WARNs and
	// keeps the current value (the deadline must never silently vanish).
	if v := os.Getenv("SCHEDULER_API_READ_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			*apiReadTimeout = d
		} else {
			log.Printf("WARN: SCHEDULER_API_READ_TIMEOUT=%q invalid — using %v", v, *apiReadTimeout)
		}
	}
	// SCHED-GAP-1602: operator credential env override. Trimmed — a
	// whitespace-only value is treated as unset so the daemon cannot be
	// "armed" with an accidental space (fail-closed either way: with no
	// credential the mutation gate answers 503 on every mutating route).
	// Basic mode has no env layer by design: the password would sit in a
	// dotfile-read env file next to the TOML it exists to complement.
	operatorToken = strings.TrimSpace(os.Getenv("SCHEDULER_OPERATOR_TOKEN"))
	// SCHED-GAP-125: load-gate threshold env override — same pattern. Only a
	// positive parseable float enables the gate; 0/negative/invalid keeps it
	// off. The gate defers spawns while 1m loadavg >= threshold.
	if v := os.Getenv("SCHEDULER_LOAD_GATE_HARD_THRESHOLD"); !hardThresholdSet && v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 && !math.IsInf(f, 0) {
			*loadGateHardThreshold = f
			hardThresholdSet = true
		} else {
			log.Printf("WARN: invalid SCHEDULER_LOAD_GATE_HARD_THRESHOLD=%q", v)
		}
	}
	if v := os.Getenv("SCHEDULER_LOAD_GATE_THRESHOLD"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
			*loadGateThreshold = f
		} else {
			log.Printf("WARN: SCHEDULER_LOAD_GATE_THRESHOLD=%q invalid — gate stays %v", v, *loadGateThreshold)
		}
	}
	// ADV-R11: per-spawn memory cap env override — same pattern. A positive
	// parseable int arms the RLIMIT_AS cap; 0 keeps it off. Invalid values
	// WARN and keep the current value (the cap must never silently change).
	if v := os.Getenv("SCHEDULER_SPAWN_MEM_LIMIT_MB"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			*spawnMemLimitMB = n
		} else {
			log.Printf("WARN: SCHEDULER_SPAWN_MEM_LIMIT_MB=%q invalid — limit stays %d MiB", v, *spawnMemLimitMB)
		}
	}
	// SCHED-GAP-1678: board-stasis spawn-gate env override — same pattern. A
	// parseable bool wins (including an explicit false, which restores the
	// pre-gate scheduling behavior); an invalid value WARNs and keeps the
	// current value.
	if v := os.Getenv("SCHEDULER_BOARD_STASIS_GATE"); v != "" {
		if b, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil {
			*boardStasisGate = b
		} else {
			log.Printf("WARN: SCHEDULER_BOARD_STASIS_GATE=%q invalid — gate stays %v", v, *boardStasisGate)
		}
	}
	// SCHED-GAP-1594: per-tick push env override — same pattern. A parseable
	// bool wins (including an explicit false, which keeps the per-tick push
	// on); an invalid value WARNs and keeps the current value.
	if v := os.Getenv("SCHEDULER_DISABLE_TICK_PUSH"); v != "" {
		if b, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil {
			*disableTickPush = b
		} else {
			log.Printf("WARN: SCHEDULER_DISABLE_TICK_PUSH=%q invalid — tick-push stays disabled=%v", v, *disableTickPush)
		}
	}
	// SCHED-GAP-1707: session-silence watchdog grace env override — same
	// pattern. A positive parseable duration arms the watchdog; 0 keeps it
	// off (the library default). Invalid values WARN and keep the current
	// value (the watchdog must never silently change).
	if v := os.Getenv("SCHEDULER_SESSION_SILENCE_GRACE"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			*sessionSilenceGrace = d
		} else {
			log.Printf("WARN: SCHEDULER_SESSION_SILENCE_GRACE=%q invalid — watchdog stays %v", v, *sessionSilenceGrace)
		}
	}
	// SCHED-GAP-1698: poll-loop idle guard env override — same pattern. A
	// value >= 1 arms the guard (1-5 clamp up to the built-in floor of 6 at
	// the setter); 0 keeps it off (the library default). Invalid values
	// WARN and keep the current value.
	if v := os.Getenv("SCHEDULER_SESSION_POLL_LOOP_MIN_TICKS"); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 0 {
			*sessionPollLoopMinTicks = n
		} else {
			log.Printf("WARN: SCHEDULER_SESSION_POLL_LOOP_MIN_TICKS=%q invalid — poll-loop guard stays %d", v, *sessionPollLoopMinTicks)
		}
	}
	// SCHED-GAP-1681: transient-retry count env override — same pattern. A
	// parseable non-negative int wins (0 = single attempt, retry off);
	// negative/invalid WARN and keep the current value (the retry count
	// must never silently change).
	if v := os.Getenv("SCHEDULER_GATEWAY_TRANSIENT_RETRIES"); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 0 {
			*gatewayTransientRetries = n
		} else {
			log.Printf("WARN: SCHEDULER_GATEWAY_TRANSIENT_RETRIES=%q invalid — transient retries stay %d", v, *gatewayTransientRetries)
		}
	}
	if v := os.Getenv("SCHEDULER_AUTO_DISABLE_FAILURE_RATE"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
			*autoDisableRate = f
		}
	}
	// SCHED-GAP-1607: public dashboard base URL for link-mode delivery.
	// Env override of --public-url (env wins, matching the other SCHEDULER_*
	// knobs); empty stays empty (link mode degrades to full at delivery).
	if v := os.Getenv("SCHEDULER_PUBLIC_URL"); v != "" {
		*publicURL = v
	}
	// SCHED-GAP-1600: TLS front, env overrides the pair wholesale (env wins,
	// matching the other SCHEDULER_* knobs). Validated HERE, before any long
	// boot work: a half-configured pair must never reach the listener arm,
	// where the failure would surface as a dead dashboard in a goroutine.
	if v := os.Getenv("SCHEDULER_TLS_CERT"); v != "" {
		*tlsCert = v
	}
	if v := os.Getenv("SCHEDULER_TLS_KEY"); v != "" {
		*tlsKey = v
	}
	if err := tlsPairValid(*tlsCert, *tlsKey); err != nil {
		log.Fatalf("FATAL: %v", err)
	}
	if v := os.Getenv("SCHEDULER_AUTO_DISABLE_WINDOW"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			*autoDisableWindow = n
		}
	}
	if v := os.Getenv("SCHEDULER_AUTO_DISABLE_MIN_TICKS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			*autoDisableMinTicks = n
		}
	}

	if *schemaFlag {
		printSchema()
		return
	}
	foremanRoutingMode, routingErr := resolveForemanRoutingMode(*configFile)
	if routingErr != nil {
		log.Fatalf("FATAL: foreman routing policy: %v", routingErr)
	}
	// SCHED-GAP-1647: resolve the effective log path BEFORE any early exit
	// that prints config (--show-config must report the effective value).
	// Explicit flag beats derived default (FEAT-005 default-guard shape):
	// when --log-file was passed it wins verbatim (empty disables the file
	// log, as before). Otherwise the path is derived from --db: the DEFAULT
	// --db keeps the documented production path, and any other db derives
	// <db>.log so a scratch instance (its own -db + --listen) never appends
	// its shutdown lines into the production log.
	effectiveLogFile := resolveLogFile(*dbPath, *logFile, logFileSet)
	if *showConfigFlag {
		printConfig(*configFile, *dbPath, *listen, effectiveLogFile,
			*minInterval, *maxInterval,
			*numLevels, *weightBudget, *maxConcurrent, *namespaceMode,
			*tickTimeout, *gatewayResponseTimeout, *slotPatience, *tasksPacing,
			*gatewayTransientRetries,
			*gatewayURL, *gatewayKey, *foremanHome, *noExecFallback,
			*duckbrainNS, *duckbrainURL,
			*autoDisableRate, *autoDisableWindow, *autoDisableMinTicks, *failureWindow,
			*spawnMemLimitMB,
			*loadGateThreshold, *modelRatesFile,
			*sessionSilenceGrace, *sessionPollLoopMinTicks, foremanRoutingMode)
		return
	}

	// ── SCHED-GAP-169: the process clock ──
	// ONE clock for the whole daemon. Every component below is wired to this
	// value, so there is a single choke point for all clock reads and waits.
	//
	// SCHEDULER_TIME_MODE=sim swaps in the test-time simulator (virtual time at
	// SCHEDULER_TIME_SCALE): virtual now advances the full duration while the
	// real wait costs duration/scale, so a 2h tick timeout is reached in
	// seconds of real time. It is REFUSED unless --simulate is also set — a
	// stray environment variable must never put the live fleet on a fake clock.
	clk, clkErr := clock.FromEnv()
	if clkErr != nil {
		log.Fatalf("FATAL: %v", clkErr)
	}
	if _, isSim := clk.(*clock.SimClock); isSim && !*simulate {
		log.Fatalf("FATAL: %s=sim (%s) requires --simulate — refusing to run the real fleet on a simulated clock",
			clock.EnvMode, clock.Describe(clk))
	}
	log.Printf("TIME: clock %s", clock.Describe(clk))

	// ── Test-verify mode: run correctness checks and exit ──
	// Runs BEFORE the main database is opened: testVerify creates its own
	// temp DB, so requiring the production DB path here would break CI and
	// any host without ~/.hermes/coding-hermes/ (DOGFOOD-002 follow-up).
	if *testVerifyFlag > 0 {
		if err := testVerify(*testVerifyFlag, clk); err != nil {
			log.Fatalf("VERIFY FAILED: %v", err)
		}
		return
	}

	// ── Verify-board mode: check closure evidence on a tasks.jsonl board ──
	// SCHED-GAP-085 machine-checkable pass criterion. Runs BEFORE the main
	// database is opened (no DB needed — board JSONL only). Prints each
	// violation (id + missing fields), exits 0 when none / 1 when any.
	//
	// DOGFOOD-041: structural verification runs FIRST and refuses a torn,
	// truncated, or otherwise malformed board with a line-numbered error —
	// the lenient closure scan below skips damaged lines (by design, for the
	// live tick gate), which would otherwise let a damaged board pass CI.
	if *verifyBoardPath != "" {
		if err := scheduler.VerifyBoardJSONL(*verifyBoardPath); err != nil {
			log.Fatalf("VERIFY-BOARD FAILED: %v", err)
		}
		violations, err := scheduler.BoardClosureViolations(*verifyBoardPath)
		if err != nil {
			log.Fatalf("VERIFY-BOARD FAILED: %v", err)
		}
		for _, v := range violations {
			fmt.Printf("VIOLATION %s: missing [%s] completed_at=%s\n",
				v.ID, strings.Join(v.MissingFields, ", "), v.CompletedAt)
		}
		if len(violations) > 0 {
			log.Fatalf("VERIFY-BOARD FAILED: %d closure-evidence violation(s)", len(violations))
		}
		fmt.Println("VERIFY-BOARD OK: no closure-evidence violations")
		return
	}

	// ── SCHED-GAP-089 one-shot session reaper over the REAL agent state store ──
	// Runs BEFORE the scheduler database is opened: the reaper never touches
	// the scheduler's own --db (it holds no sessions table and must never
	// grow one — the fake v23 path is tombstoned, see migrations.go).
	//
	// Default is a DRY-RUN: the pass reports what it would close and writes
	// nothing. Only the explicit --reap-sessions-apply turns the same pass
	// into a write, and even then it targets ~/.hermes/state.db opened
	// mode=rw (never creates, busy-timeout against the live agent) — see
	// internal/database/hermesstate.go for the full safety model.
	//
	// There is deliberately NO startup hook and NO ticker: state.db is the
	// live agent's own database and the scheduler has no liveness handshake
	// with the gateway, so "stale" is an inactivity heuristic, not proof the
	// client is gone. Automated writes stay out of scope until that changes
	// (blocker documented in docs/sessions-reaper.md).
	if *reapApply && !*reapSessions {
		log.Fatalf("FATAL: --reap-sessions-apply requires --reap-sessions (refusing to write by implication)")
	}
	if *reapSessions {
		hermesDB, herr := database.OpenHermesStateDB(*sessionDBPath)
		if herr != nil {
			log.Fatalf("FATAL: session reaper: %v", herr)
		}
		defer func() { _ = hermesDB.Close() }()
		res, rerr := scheduler.ReapStaleHermesSessions(
			clock.WithClock(context.Background(), clk), hermesDB,
			database.HermesReaperConfig{StaleAfter: *reapThreshold, Apply: *reapApply})
		if rerr != nil {
			log.Fatalf("FATAL: session reaper: %v", rerr)
		}
		if *reapApply {
			fmt.Printf("SESSION-REAPER: closed %d of %d stale api_server session(s) (stalest idle %s, threshold %s)\n",
				res.Reaped, res.Candidates, res.OldestIdle, *reapThreshold)
		} else {
			fmt.Printf("SESSION-REAPER (dry-run): %d stale api_server session(s) would be closed (stalest idle %s, threshold %s) — rerun with --reap-sessions-apply to write\n",
				res.Candidates, res.OldestIdle, *reapThreshold)
		}
		return
	}

	log.SetFlags(log.LstdFlags | log.Lshortfile)

	// Persist all logs to a file as well as stdout (system-plan-v2 §1.1).
	// Failures to open the log file are non-fatal — the daemon keeps running
	// on stdout only rather than crashing at boot.
	//
	// SCHED-GAP-1647: one greppable line stamping the instance identity —
	// db + listen address. A shutdown line in a shared log can now always be
	// attributed: the instance that wrote a boot record with this identity
	// is the instance the shutdown belongs to. Two schedulerd processes can
	// be alive at once (production + scratch), so identity must not be
	// inferred from the log file alone.
	//
	// Emitted AFTER the file writer is installed (rework of the first
	// landing, where this line ran before log.SetOutput and reached stdout
	// only — the log file kept an unattributed "Shutdown complete"). Every
	// path re-emits it: the file arm so the file carries it, the open-fail
	// and disabled arms so the line is never silently lost when stdout is
	// the only writer.
	const instanceIdentity = "Instance: db=%s listen=%s"
	if effectiveLogFile != "" {
		lf, lfErr := os.OpenFile(effectiveLogFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if lfErr != nil {
			log.Printf("WARN: cannot open log file %s (%v) — logging to stdout only", effectiveLogFile, lfErr)
			log.Printf(instanceIdentity, *dbPath, *listen)
		} else {
			log.SetOutput(io.MultiWriter(os.Stdout, lf))
			log.Printf(instanceIdentity, *dbPath, *listen)
			log.Printf("Log file: %s", effectiveLogFile)
		}
	} else {
		// --log-file "": file log disabled, stdout only.
		log.Printf(instanceIdentity, *dbPath, *listen)
	}

	// Initialize database.
	db, dbIntegrity, err := database.InitDBChecked(*dbPath)
	if err != nil {
		log.Fatalf("FATAL: database init: %v", err)
	}
	defer func() { _ = db.Close() }()
	log.Printf("Database: %s (WAL mode)", *dbPath)
	// QA-CHS-195: the boot probe's verdict (already logged above by
	// InitDBChecked — WARN on a failed probe, the daemon always starts) is
	// carried to /api/v1/health's db_integrity field via the API server
	// below, so `db: connected` is never the only db signal.

	// PERF-001-R3-R3: the handler READ pool. WAL readers run concurrently
	// with the single writer, so the DB-backed GET surfaces (health, status,
	// projects, cadence, the dashboard collect) stop queueing behind boot
	// work on the one serialized write connection — the measured boot-window
	// starvation (/health 504 at t+1s/t+5s, /status 5.17s, first render
	// partial) on a live-sized 16.7 GB copy. The write pool stays
	// SetMaxOpenConns(1); nothing about the FK OFF/ON invariant moves.
	// ":memory:" keeps the shared handle — two connections cannot share one
	// in-memory database, and main() never sees that value in production.
	var readPool *sql.DB
	if *dbPath != ":memory:" {
		rp, rpErr := database.OpenReadPool(*dbPath, database.DefaultReadPoolSize)
		if rpErr != nil {
			log.Printf("WARN: read pool unavailable (%v) — read surfaces fall back to the serialized pool", rpErr)
		} else {
			readPool = rp
			defer func() { _ = readPool.Close() }()
			log.Printf("Read pool: %d read-only connections (PERF-001-R3-R3)", database.DefaultReadPoolSize)
		}
	}
	// Torn down with the daemon: cancels the health snapshot refresher so
	// shutdown does not leave a goroutine mid-SELECT. Declared here, next to
	// the pool it guards, and called in the shutdown sequence below.
	readPoolCtx, readPoolCancel := context.WithCancel(context.Background())
	defer readPoolCancel()

	// ── REMOTE-003 (§1): the scheduler identity ──
	// Resolved ONCE at boot: SCHEDULER_ID env > [scheduler] id TOML > the
	// short hostname. Assigned to the daemon for its whole lifetime (stable
	// across restarts — never derived per-tick), stamped on every
	// projects/ticks/events row it writes, and the id peers address it by.
	// There is deliberately no CLI flag: identity is per-deployment.
	schedID := strings.TrimSpace(os.Getenv("SCHEDULER_ID"))
	if schedID == "" && *configFile != "" {
		if rootCfg, cfgErr := config.LoadRootConfig(*configFile); cfgErr == nil {
			schedID = strings.TrimSpace(rootCfg.Scheduler.ID)
		}
	}
	if schedID == "" {
		schedID = database.ResolveDefaultSchedulerID()
	}
	database.SetSchedulerID(schedID)
	log.Printf("SCHEDULER: id=%s", schedID)
	// Backfill (spec §1: "backfilled with the local id at first boot"):
	// claim every pre-identity row ('' scheduler_id) in projects/ticks/
	// events for THIS scheduler — the rows live in its own database, so the
	// ownership law (§4) makes it their writer of record.
	if bfErr := database.BackfillSchedulerID(context.Background(), db, schedID); bfErr != nil {
		log.Printf("WARN: scheduler_id backfill: %v", bfErr)
	}

	// Declarative fleet seeding: if a fleet.toml was supplied, load and
	// apply it before any other subsystem touches the DB. Already-existing
	// rows are skipped (idempotent startup; create-only, never overwrite).
	if *configFile != "" {
		cfg, err := config.LoadFleetConfig(*configFile)
		if err != nil {
			log.Fatalf("FATAL: load fleet config: %v", err)
		}
		if err := config.ApplyFleetConfig(context.Background(), db, cfg); err != nil {
			log.Fatalf("FATAL: apply fleet config: %v", err)
		}
		log.Printf("Loaded %d projects, %d namespaces from %s",
			len(cfg.Projects), len(cfg.Namespaces), *configFile)
	}
	usagePoolsConfig := config.UsagePoolsConfig{}
	if *configFile != "" {
		rootCfg, cfgErr := config.LoadRootConfig(*configFile)
		if cfgErr != nil {
			log.Fatalf("FATAL: load usage-pool config: %v", cfgErr)
		}
		usagePoolsConfig = rootCfg.UsagePools
	}
	localUsagePoolID := strings.TrimSpace(usagePoolsConfig.LocalPoolID)
	if localUsagePoolID == "" {
		localUsagePoolID = "local:" + schedID
	}
	if usagePoolsConfig.Enabled {
		if len(usagePoolsConfig.Pools) == 0 {
			log.Fatalf("FATAL: usage_pools.enabled requires at least one configured pool")
		}
		pools := make([]database.UsagePool, 0, len(usagePoolsConfig.Pools))
		localPoolConfigured := false
		for _, pool := range usagePoolsConfig.Pools {
			enabled := pool.Enabled == nil || *pool.Enabled
			if pool.ID == localUsagePoolID && pool.Kind == "local" && enabled {
				localPoolConfigured = true
			}
			pools = append(pools, database.UsagePool{ID: pool.ID, Kind: pool.Kind, ActiveLimit: pool.ActiveLimit, Enabled: enabled})
		}
		if !localPoolConfigured {
			log.Fatalf("FATAL: usage_pools requires an enabled local pool %q", localUsagePoolID)
		}
		memberships := make(map[string][]string, len(usagePoolsConfig.Memberships))
		for _, membership := range usagePoolsConfig.Memberships {
			if _, exists := memberships[membership.Lane]; exists {
				log.Fatalf("FATAL: duplicate usage-pool membership for lane %q", membership.Lane)
			}
			memberships[membership.Lane] = membership.PoolIDs
		}
		if err := database.ConfigureUsagePools(context.Background(), db, pools, memberships); err != nil {
			log.Fatalf("FATAL: configure usage pools: %v", err)
		}
		if recovered, err := database.RecoverUsagePoolLeases(context.Background(), db); err != nil {
			log.Fatalf("FATAL: recover usage-pool leases: %v", err)
		} else if recovered > 0 {
			log.Printf("USAGE_POOL: startup recovery released %d terminal leases", recovered)
		}
	}

	// SCHED-GAP-1696: boot-time admission-law correction. A lane whose
	// LANE-LEVEL admission_mode contradicts its class is corrected to the class
	// value; a clean fleet logs nothing.
	applyAdmissionLaw(context.Background(), db)

	// ── Create the evaluation loop.
	// ADV-R09/G8: price-sticker refresh path. Applied BEFORE the loop is
	// created so every cost computation from the first tick uses the
	// refreshed maps. A bad file is a hard boot error — silently falling
	// back to stale builtin stickers while the operator believes their
	// refresh took effect would be exactly the G8 class of lie.
	if *modelRatesFile != "" {
		if err := scheduler.ApplyModelRatesFile(*modelRatesFile); err != nil {
			log.Fatalf("FATAL: %v", err)
		}
		log.Printf("Model rates: file %s applied (as-of %s)", *modelRatesFile, scheduler.PriceMapAsOf())
	}

	loop := scheduler.NewLoop(db, *minInterval, *maxInterval, *numLevels, *weightBudget, *maxConcurrent, *namespaceMode)
	if err := loop.SetForemanRoutingMode(foremanRoutingMode); err != nil {
		log.Fatalf("FATAL: configure foreman routing policy: %v", err)
	}
	// S13: arm lane hooks from the definition file. A parse error keeps the
	// fleet running with NO hooks rather than refusing to boot; the error is
	// logged loudly and surfaced again by the API's reload route.
	//
	// This block sits AFTER the routing-mode application on purpose: the
	// routing policy is validated immediately after Loop construction (pinned
	// by TestHarness001ProductionRoutingWiring, which reads this file as text).
	// Inserting the hooks block between the two broke that invariant when the
	// feature landed.
	hookPath := *hooksFile
	if v := os.Getenv("SCHEDULER_HOOKS_FILE"); v != "" {
		hookPath = v
	}
	var hookSet *lanehook.Set
	if hookPath != "" {
		hs, herr := lanehook.Open(hookPath)
		if herr != nil {
			log.Printf("HOOKS: %s rejected (%v) — running with NO hooks armed", hookPath, herr)
		} else {
			hookSet = hs
			loop.SetLaneHooks(hookSet)
			log.Printf("HOOKS: %d step(s) armed from %s", len(hookSet.Steps()), hookPath)
		}
	}
	if rootCfg, err := config.LoadRootConfig(*configFile); err == nil && len(rootCfg.Scheduler.BudgetExempt) > 0 {
		loop.SetBudgetExempt(rootCfg.Scheduler.BudgetExempt)
	}
	if usagePoolsConfig.Enabled {
		loop.SetUsagePoolPolicy(scheduler.UsagePoolPolicy{Enabled: true, ObserveOnly: usagePoolsConfig.ObserveOnly, LocalPoolID: localUsagePoolID})
		log.Printf("USAGE_POOL: enabled observe_only=%t local_pool=%s authority_db=%s", usagePoolsConfig.ObserveOnly, localUsagePoolID, *dbPath)
	}
	// SCHED-GAP-169: install the process clock (wall clock by default) and
	// propagate it to every component the loop owns — spawner, slot pool,
	// lifecycle tracker, sim spawner. The API and MCP servers are constructed
	// below, after this call, and inherit the same clock through loop.Clock().
	loop.SetClock(clk)
	// Apply the tick timeout to the real spawner so Wait()/scanner cleanup use it.
	loop.SetTickTimeout(*tickTimeout)
	// SCHED-GAP-117: apply the per-turn gateway deadline AFTER the tick
	// timeout (the turn ctx is a child of the session ctx, so the effective
	// POST deadline is min(flag, tick timeout)). The flag var already
	// carries the env override resolved above; 0 disables the per-turn
	// deadline (POST runs on the tick deadline alone, pre-117 behavior).
	loop.SetGatewayResponseTimeout(*gatewayResponseTimeout)
	// SCHED-GAP-1681: apply the bounded transient-retry count. The flag var
	// already carries the env + TOML overrides resolved above; negative
	// values are ignored by the spawner's setter.
	loop.SetGatewayTransientRetries(*gatewayTransientRetries)
	log.Printf("GATEWAY RETRIES: transient_retry_count=%d (SCHED-GAP-1681; 0 = single attempt)", *gatewayTransientRetries)
	// ADV-R08/G3: apply the configured slot-wait patience; the drop emits
	// a MEDIUM slot_pool event. The flag var already carries the env
	// override resolved above; <= 0 keeps the 5m default in the pool.
	loop.SetSlotPatience(*slotPatience)
	// SCHED-GAP-136: tasks-mode post-tick pacing (fleet default 60s + up
	// to 20% jitter via the flag; library default 0). The flag var carries
	// the env override; TOML [scheduler] tasks_pacing applies below only
	// when the flag was never set (same precedence as the load gate).
	scheduler.SetTasksPacing(*tasksPacing)
	// SCHED-GAP-125: load-average gate (opt-in; 0 = disabled). The flag var
	// carries the env override; TOML [scheduler] load_gate_threshold applies
	// below only when the flag was never set (same precedence as budget).
	scheduler.SetLoadGateHardThreshold(*loadGateHardThreshold)
	scheduler.SetLoadGateThreshold(*loadGateThreshold)
	// SCHED-GAP-170: load-scaled WAVE_BUDGET shares the load gate's threshold —
	// "for each load average point below 12 we can launch 1 worker, min 1, up to 12"
	// (Bane 2026-09-19). One knob, one number: when the gate is armed at N, waves
	// scale to N−load workers (floor 1); gate disabled → no load scaling at all.
	scheduler.SetWaveLoadCeiling(*loadGateThreshold)
	// ADV-R11: arm the per-spawn RLIMIT_AS cap (0 = off, the default — no
	// prlimit call at all). The flag var carries the env override; TOML
	// [scheduler] spawn_mem_limit_mb applies below only when the flag sat
	// at its 0 default (same precedence chain as the load gate).
	scheduler.SetSpawnMemLimitMB(*spawnMemLimitMB)
	// SCHED-GAP-1707: arm the session-silence watchdog (0 = off, the
	// default — embedding tests and unit suites keep byte-identical
	// behavior). The flag var carries the env override; the TOML
	// [scheduler] session_silence_grace applies later in the config block
	// below only when the flag sat at its 0 default.
	scheduler.SetSessionSilenceGrace(*sessionSilenceGrace)
	// SCHED-GAP-17042: arm capture-first gateway-hang diagnostics. The
	// env layer resolves here (default 3m; "0s" disables); the TOML
	// [scheduler] gateway_hang_capture_after applies later in the config
	// block below only when the env sat unset. Library default is OFF —
	// embedding tests never write artifacts.
	scheduler.SetGatewayHangCaptureAfter(scheduler.DefaultGatewayHangCaptureAfter)
	if v := os.Getenv(envGatewayHangCaptureAfter); v != "" {
		if d, derr := time.ParseDuration(v); derr == nil && d >= 0 {
			scheduler.SetGatewayHangCaptureAfter(d)
		} else {
			log.Printf("WARN: %s=%q invalid — using default %v", envGatewayHangCaptureAfter, v, scheduler.DefaultGatewayHangCaptureAfter)
		}
	}
	// SCHED-GAP-1698: arm the poll-loop idle guard (0 = off, the default —
	// embedding tests and unit suites keep byte-identical behavior). The
	// flag var carries the env override; the TOML [scheduler]
	// session_poll_loop_min_ticks applies later in the config block below
	// only when the flag sat at its 0 default.
	scheduler.SetSessionPollLoopMinTicks(*sessionPollLoopMinTicks)
	// SCHED-GAP-1678: arm the board-stasis spawn gate. The LOOP-level gate is
	// constructed DISABLED on purpose (see board_stasis.go) so embedders and
	// every existing unit test keep byte-identical selection until someone
	// arms it; the daemon arms it here from the flag/env layer. A tick on a
	// cooldown-mode BUILDER lane whose board has not moved since its previous
	// completed tick is excluded at selection time (no LLM tick, no tick row,
	// no cooldown consumed) and counted under board_unchanged on
	// /api/v1/status. Passing --board-stasis-gate=false (or
	// SCHEDULER_BOARD_STASIS_GATE=false) restores the pre-gate behavior.
	loop.SetBoardStasisGateEnabled(*boardStasisGate)
	if *boardStasisGate {
		log.Printf("BOARD-STASIS: gate armed (SCHED-GAP-1678) — stale-board builder lanes will not spawn")
	} else {
		log.Printf("BOARD-STASIS: gate disabled (SCHED-GAP-1678) — pre-gate scheduling")
	}
	// SCHED-GAP-1594: per-tick push behind a flag. Default false keeps the
	// SCHED-GAP-1694 push-at-exit behavior (backward compat). When enabled,
	// ticks only update the web dashboard — no git push at tick exit — and
	// the fleet-strand-push cron is the only remaining pusher.
	loop.SetTickPushDisabled(*disableTickPush)
	if *disableTickPush {
		log.Printf("TICK-PUSH: disabled (SCHED-GAP-1594) — web-primary updates; per-tick git push skipped")
	}
	loop.SetForemanHome(*foremanHome)
	loop.SetNoExecFallback(*noExecFallback)
	if *simulate {
		loop.SetSimulation(*simSuccess)
		loop.SetSimIdleRate(*simIdle)
	}

	// Load blackout windows from scheduler config (same TOML as fleet config).
	if *configFile != "" {
		rootCfg, err := config.LoadRootConfig(*configFile)
		if err == nil && len(rootCfg.Scheduler.BlackoutWindows) > 0 {
			loop.SetBlackoutWindows(rootCfg.Scheduler.BlackoutWindows)
			log.Printf("Blackout: loaded %d windows", len(rootCfg.Scheduler.BlackoutWindows))
		}
	}

	// ── REMOTE-004 (§3 visibility flow): the Crier bus ──
	// Config resolution follows the REMOTE-003 identity precedent: TOML
	// [crier] is the base layer, CRIER_* env vars override (env > TOML),
	// and there is deliberately NO CLI flag layer — the token is a
	// credential and credentials never live in argv (GAP-038). Defaults:
	// url http://127.0.0.1:8767, enabled=false (off is a pure no-op — no
	// connection is ever opened), subscriber topics sched.tick.>.
	crierCfg := config.CrierConfig{}
	if *configFile != "" {
		if rootCfg, err := config.LoadRootConfig(*configFile); err == nil {
			crierCfg = rootCfg.Crier
		}
	}
	if v := os.Getenv("CRIER_URL"); v != "" {
		crierCfg.URL = strings.TrimSpace(v)
	}
	if v := os.Getenv("CRIER_AUTH_TOKEN"); v != "" {
		crierCfg.Token = strings.TrimSpace(v)
	}
	if v := os.Getenv("CRIER_ENABLED"); v != "" {
		if b, perr := strconv.ParseBool(strings.TrimSpace(v)); perr == nil {
			crierCfg.Enabled = b
		} else {
			log.Printf("WARN: CRIER_ENABLED=%q not a bool — ignoring", v)
		}
	}
	crierClient := bus.NewClient(crierCfg.Enabled, crierCfg.URL, crierCfg.Token, schedID)
	if len(crierCfg.Topics) > 0 {
		crierClient.SetSubscribeTopics(crierCfg.Topics)
	}
	loop.SetSchedulerBus(scheduler.NewSchedulerBus(crierClient))
	// SCHED-GAP-1710: arm the scheduler's own bus inbox so a tick dispatched
	// to a named agent can receive the correlated ANSWER. Optional by design —
	// without CRIER_AGENT_ID + CRIER_AGENT_KEY_FILE the receive leg stays
	// unarmed, and a lane that declares a remote target then fails loudly at
	// dispatch time rather than handing out work whose answer could never be
	// matched. The failure is reported here, at boot, so it is not a surprise
	// in the tick log.
	if err := scheduler.SetDispatchIdentityFromEnv(crierClient); err != nil {
		log.Printf("CRIER: inbox identity NOT armed — %v (remote dispatch will refuse until this is fixed)", err)
	} else if id := crierClient.InboxAgentID(); id != "" {
		log.Printf("CRIER: inbox identity armed — agent=%s (dispatch replies are correlated here)", id)
	}
	if crierClient.Enabled() {
		log.Printf("CRIER: bus enabled — url=%s topic=%s subscribe=%v",
			crierCfg.URL, crierClient.Topic(), strings.Join(crierClient.Topics(), ","))
	} else {
		log.Printf("CRIER: bus disabled (no-op)")
	}
	// The subscriber runs one long-lived connection per topic pattern.
	// The autonomy law covers it too: a down relay is a backoff-and-retry
	// loop inside Run, never an error; a disabled client never dials.
	crierSubscriber := bus.NewSubscriber(crierClient)
	if crierClient.Enabled() {
		go crierSubscriber.Run(context.Background())
		// REMOTE-004 deliverable 3: ingest = store. Each valid,
		// deduped peer event is persisted as a local bus audit row
		// (component "bus") so it is visible on /api/v1/events — the
		// merged/federated view and the durable replay dedupe remain
		// REMOTE-006's job (§4: foreign rows are read-only, displayed,
		// never mutated). A failed insert costs a log line, never the
		// receive path (autonomy law). The goroutine exits when Close
		// closes the channel during shutdown.
		// REMOTE-006 deliverable 1: the durable idempotent ingest. Each
		// valid, deduped peer event is persisted into remote_events keyed by
		// (scheduler_id, event_id) — a duplicate is a COUNTED dedupe drop,
		// never an error. The bus audit row (component "bus") is kept so the
		// event stream stays visible; the durable store is what replay and
		// the Remote section read.
		remoteIngest := bus.NewIngestStore(db)
		go func() {
			for ev := range crierSubscriber.Events() {
				res, err := remoteIngest.IngestEvent(context.Background(), ev, database.RemoteSourceLive)
				if err != nil {
					continue // logged inside the store wrapper (autonomy law)
				}
				_ = res // Stored / DedupeDrop are surfaced via remote_events_stats
				details, merr := json.Marshal(map[string]string{
					"scheduler_id": ev.SchedulerID,
					"event_id":     ev.EventID,
					"kind":         ev.Kind,
					"project":      ev.Project,
					"tick_id":      ev.TickID,
					"status":       ev.Status,
					"topic":        ev.Topic,
					"pattern":      ev.Pattern,
					"ts":           ev.TS,
				})
				if merr != nil {
					details = []byte(`{}`)
				}
				if err := database.LogEvent(context.Background(), db, &database.Event{
					Severity:  database.SeverityLow,
					Component: "bus",
					Message: fmt.Sprintf("peer %s: %s/%s project=%s tick=%s status=%s",
						ev.Kind, ev.SchedulerID, ev.EventID, ev.Project, ev.TickID, ev.Status),
					Details: string(details),
				}); err != nil {
					log.Printf("CRIER: peer event audit dropped: %v", err)
				}
			}
		}()
	}

	// SCHED-GAP-018: auto-disable + failure-rate window. Apply TOML values
	// first (Layer 1), then CLI/env overrides (already resolved above) win.
	if *configFile != "" {
		if rootCfg, err := config.LoadRootConfig(*configFile); err == nil {
			if rootCfg.Scheduler.AutoDisableWindow > 0 && *autoDisableWindow == 100 {
				*autoDisableWindow = rootCfg.Scheduler.AutoDisableWindow
			}
			if rootCfg.Scheduler.AutoDisableMinTicks > 0 && *autoDisableMinTicks == 50 {
				*autoDisableMinTicks = rootCfg.Scheduler.AutoDisableMinTicks
			}
			if rootCfg.Scheduler.FailureWindow > 0 && *failureWindow == 100 {
				*failureWindow = rootCfg.Scheduler.FailureWindow
			}
			if rootCfg.Scheduler.AutoDisableFailureRate > 0 && *autoDisableRate == 0 {
				*autoDisableRate = rootCfg.Scheduler.AutoDisableFailureRate
			}
			// ADV-R09/G8: TOML layer for the weight budget — the same
			// default-guard pattern (applied only when the flag sits at its
			// 100 default AND no env var set it), so CLI and env keep
			// precedence. Provenance: TOML wins only when no higher layer
			// configured the budget.
			if rootCfg.Scheduler.WeightBudget > 0 && *weightBudget == 100 && budgetSource == "flag-default" {
				*weightBudget = rootCfg.Scheduler.WeightBudget
				budgetSource = "toml"
			}
		}
		// SCHED-GAP-117: TOML layer for the per-turn gateway deadline —
		// applied only when the flag sits at its default (the same
		// default-guard pattern as the auto-disable knobs above), so CLI
		// and env keep precedence.
		if rootCfg, err := config.LoadRootConfig(*configFile); err == nil {
			if rootCfg.Scheduler.GatewayResponseTimeout != "" && *gatewayResponseTimeout == 30*time.Minute {
				if d, derr := time.ParseDuration(rootCfg.Scheduler.GatewayResponseTimeout); derr == nil && d >= 0 {
					*gatewayResponseTimeout = d
				} else {
					log.Printf("WARN: scheduler.gateway_response_timeout=%q invalid — using %v", rootCfg.Scheduler.GatewayResponseTimeout, *gatewayResponseTimeout)
				}
			}
			// SCHED-GAP-1681: TOML layer for the transient-retry count —
			// same default-guard pattern (applies only while the flag sits
			// at its 3 default, so CLI and env keep precedence). A
			// non-negative int wins (0 = single attempt); negative/invalid
			// WARN and keep the default.
			if rootCfg.Scheduler.GatewayTransientRetries != nil && *gatewayTransientRetries == 3 {
				if n := *rootCfg.Scheduler.GatewayTransientRetries; n >= 0 {
					*gatewayTransientRetries = n
				} else {
					log.Printf("WARN: scheduler.gateway_transient_retries=%d invalid — using %d", n, *gatewayTransientRetries)
				}
			}
		}
		// SCHED-GAP-1575-B: TOML layer for the heavy-read API deadline
		// ([api] read_timeout) — the same default-guard pattern (applied
		// only while the flag sits at its 5s default, so CLI and env keep
		// precedence). Only a strictly positive duration is accepted: the
		// deadline is the point of the row, and the flag layer treats <= 0
		// as "keep default", so a TOML "0s" would otherwise be a silent
		// no-op.
		if rootCfg, err := config.LoadRootConfig(*configFile); err == nil {
			if rootCfg.API.ReadTimeout != "" && *apiReadTimeout == 5*time.Second {
				if d, derr := time.ParseDuration(rootCfg.API.ReadTimeout); derr == nil && d > 0 {
					*apiReadTimeout = d
				} else {
					log.Printf("WARN: api.read_timeout=%q invalid — using %v", rootCfg.API.ReadTimeout, *apiReadTimeout)
				}
			}
			// SCHED-GAP-1602: TOML layer for the operator credentials —
			// token mode wins when both are configured (one credential to
			// rotate beats two); basic mode is the fallback when no token
			// exists anywhere (env or TOML). There is no flag layer by
			// design (GAP-038).
			if rootCfg.API.OperatorToken != "" && operatorToken == "" {
				operatorToken = strings.TrimSpace(rootCfg.API.OperatorToken)
			}
			if operatorToken == "" {
				if rootCfg.API.OperatorUser != "" {
					operatorUser = strings.TrimSpace(rootCfg.API.OperatorUser)
				}
				if rootCfg.API.OperatorPassword != "" {
					operatorPassword = rootCfg.API.OperatorPassword
				}
			}
		}
		// ADV-R08/G3: TOML layer for the slot-wait patience — same
		// default-guard pattern (applied only when the flag sits at its
		// 5m default, so CLI and env keep precedence). Only a strictly
		// positive duration is accepted: the drop always exists, and the
		// flag layer treats <= 0 as "keep default", so a TOML "0s" would
		// otherwise be a silent no-op.
		if rootCfg, err := config.LoadRootConfig(*configFile); err == nil {
			if rootCfg.Scheduler.SlotPatience != "" && *slotPatience == 5*time.Minute {
				if d, derr := time.ParseDuration(rootCfg.Scheduler.SlotPatience); derr == nil && d > 0 {
					*slotPatience = d
				} else {
					log.Printf("WARN: scheduler.slot_patience=%q invalid — using %v", rootCfg.Scheduler.SlotPatience, *slotPatience)
				}
			}
			// SCHED-GAP-125: TOML layer for the load gate — same
			// default-guard pattern (only when the flag sits at its 0
			// default, so CLI and env keep precedence). Positive values
			// enable the gate; a TOML 0 keeps it off.
			if !hardThresholdSet {
				*loadGateHardThreshold = rootCfg.Scheduler.LoadGateHardThreshold
				scheduler.SetLoadGateHardThreshold(*loadGateHardThreshold)
			}
			if rootCfg.Scheduler.LoadGateThreshold > 0 && *loadGateThreshold == 0 {
				*loadGateThreshold = rootCfg.Scheduler.LoadGateThreshold
				// SCHED-GAP-220: re-arm the gate AND the wave-load ceiling —
				// the wiring setters at main.go:373/378 ran BEFORE this TOML
				// block, so without the re-arm a [scheduler]
				// load_gate_threshold value armed nothing (the config
				// surface reported the TOML number while the runtime stayed
				// off). Same dead-TOML-layer shape as tasks_pacing below.
				scheduler.SetLoadGateThreshold(*loadGateThreshold)
				scheduler.SetWaveLoadCeiling(*loadGateThreshold)
				log.Printf("LOAD-GATE: enabled from config — threshold=%.1f (1m loadavg; namespaces may opt out via load_gate=\"off\")", *loadGateThreshold)
			}
			// SCHED-GAP-127: TOML is the lowest-precedence layer. Any valid
			// env value (including explicit false) blocks this opt-in.
			if rootCfg.Scheduler.MeteredBudgetEnabled && meteredBudgetSource == "default" {
				meteredBudgetEnabled = true
				meteredBudgetSource = "toml"
			}
			// SCHED-GAP-136: TOML layer for tasks-mode post-tick pacing —
			// same default-guard pattern (only when the flag sits at its
			// 60s default, so CLI and env keep precedence). A TOML 0s
			// DISABLES pacing explicitly.
			if rootCfg.Scheduler.TasksPacing != "" && *tasksPacing == 60*time.Second {
				if d, derr := time.ParseDuration(rootCfg.Scheduler.TasksPacing); derr == nil && d >= 0 {
					*tasksPacing = d
					// SCHED-GAP-220: re-arm the pacing floor. The wiring
					// call at main.go:369 ran BEFORE this TOML block, so a
					// [scheduler] tasks_pacing value was silently DEAD —
					// the config surface reported the TOML number while the
					// running scheduler kept pacing at the flag default.
					scheduler.SetTasksPacing(*tasksPacing)
					log.Printf("TASKS-PACING: set from config — %v (+up to 20%% jitter; 0 = disabled)", d)
				} else {
					log.Printf("WARN: scheduler.tasks_pacing=%q invalid — using %v", rootCfg.Scheduler.TasksPacing, *tasksPacing)
				}
			}
			// ADV-R11: TOML layer for the per-spawn memory cap — same
			// default-guard pattern (only when the flag sits at its 0
			// default, so CLI and env keep precedence). Positive values
			// arm the RLIMIT_AS cap; a TOML 0 keeps it off.
			if rootCfg.Scheduler.SpawnMemLimitMB > 0 && *spawnMemLimitMB == 0 {
				*spawnMemLimitMB = rootCfg.Scheduler.SpawnMemLimitMB
				scheduler.SetSpawnMemLimitMB(*spawnMemLimitMB)
				log.Printf("ADV-R11: spawn mem limit enabled from config — %d MiB RLIMIT_AS per spawned process", *spawnMemLimitMB)
			}
			// SCHED-GAP-1707: TOML layer for the session-silence watchdog
			// grace — same default-guard pattern (only when the flag sits
			// at its 0 default, so CLI and env keep precedence). Positive
			// values arm the watchdog; a TOML 0 keeps it off.
			// SCHED-GAP-220 re-arm rule (the tasks_pacing lesson): the
			// SetSessionSilenceGrace wiring call ran BEFORE this TOML
			// block, so a TOML-only grace was silently DEAD — the config
			// snapshot reported the TOML number while the running
			// watchdog stayed off. Re-arm the setter here.
			if rootCfg.Scheduler.SessionSilenceGrace != "" && *sessionSilenceGrace == 0 {
				if d, derr := time.ParseDuration(rootCfg.Scheduler.SessionSilenceGrace); derr == nil && d > 0 {
					*sessionSilenceGrace = d
					scheduler.SetSessionSilenceGrace(*sessionSilenceGrace)
					log.Printf("SESSION-SILENCE: watchdog armed from config — grace %v (0 = off; never kills a producing session)", d)
				} else {
					log.Printf("WARN: scheduler.session_silence_grace=%q invalid — using %v", rootCfg.Scheduler.SessionSilenceGrace, *sessionSilenceGrace)
				}
			}
			// SCHED-GAP-1698: TOML layer for the poll-loop idle guard —
			// same default-guard + re-arm pattern (the setter call ran
			// before this block). A value >= 1 arms the guard (1-5 clamp
			// up to the built-in floor of 6 at the setter); a TOML 0 keeps
			// it off.
			if rootCfg.Scheduler.SessionPollLoopMinTicks != 0 && *sessionPollLoopMinTicks == 0 {
				if n := rootCfg.Scheduler.SessionPollLoopMinTicks; n > 0 {
					*sessionPollLoopMinTicks = n
					scheduler.SetSessionPollLoopMinTicks(*sessionPollLoopMinTicks)
					log.Printf("POLL-LOOP: guard armed from config — %d tool calls per 5-minute stride (0 = off; never kills a producing session)", n)
				} else {
					log.Printf("WARN: scheduler.session_poll_loop_min_ticks=%d invalid — using %d", rootCfg.Scheduler.SessionPollLoopMinTicks, *sessionPollLoopMinTicks)
				}
			}
			// SCHED-GAP-17042: TOML layer for the gateway-hang capture
			// threshold — applies only when the env sat unset, so the
			// env keeps precedence. "0s" in TOML disables capture.
			if rootCfg.Scheduler.GatewayHangCaptureAfter != "" && os.Getenv(envGatewayHangCaptureAfter) == "" {
				if d, derr := time.ParseDuration(rootCfg.Scheduler.GatewayHangCaptureAfter); derr == nil && d >= 0 {
					scheduler.SetGatewayHangCaptureAfter(d)
					log.Printf("GATEWAY-HANG-CAPTURE: threshold set from config — %v (0 = off; best-effort, never masks the tick failure)", d)
				} else {
					log.Printf("WARN: scheduler.gateway_hang_capture_after=%q invalid — keeping the armed value", rootCfg.Scheduler.GatewayHangCaptureAfter)
				}
			}
		}
	}
	// REMOTE-003 (§2): env layer for the peer freshness window (same shape
	// as the flag's env-echo convention; the flag's default IS the named
	// database constant, so an env-set path surfaces in the resolved value).
	if v := os.Getenv("SCHEDULER_PEER_FRESHNESS_WINDOW"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && *peerWindow == database.PeerFreshnessWindowDefault {
			*peerWindow = n
		}
	}
	// SCHED-GAP-127: arm the budget reader only after every config layer has
	// resolved. The dedicated foreman HERMES_HOME is the fleet cash ledger;
	// default false keeps the historical ticks.cost_usd query unchanged.
	scheduler.SetMeteredBudgetEnabled(meteredBudgetEnabled, filepath.Join(*foremanHome, "state.db"))
	log.Printf("METERED-BUDGET: enabled=%v source=%s", meteredBudgetEnabled, meteredBudgetSource)
	loop.SetAutoDisablePolicy(*autoDisableRate, *autoDisableWindow, *autoDisableMinTicks)
	if *autoDisableRate > 0 {
		log.Printf("AUTO-DISABLE: enabled — rate=%.2f window=%d min_ticks=%d", *autoDisableRate, *autoDisableWindow, *autoDisableMinTicks)
	} else {
		log.Printf("AUTO-DISABLE: off (rate=0)")
	}

	// Wire gateway HTTP client with retry (FEAT-003).
	// SCHED-GAP-17097: an unconfigured endpoint/key used to be silent here —
	// the only signal was the health gate's "NOT ARMED" line, while every
	// admission deferred with "no gateway client and exec fallback disabled".
	// Name the missing input once, at the same moment the client would have
	// been built, so the cause is readable from the first deferral.
	if *gatewayURL == "" || *gatewayKey == "" {
		log.Printf("GATEWAY-CLIENT: NOT CONFIGURED — gateway-url=%s gateway-key=%s; spawns will defer with "+
			"'no gateway client and exec fallback disabled' until a client is installed (SCHED-GAP-17097)",
			presenceLabel(*gatewayURL), presenceLabel(*gatewayKey))
	}
	if *gatewayURL != "" && *gatewayKey != "" {
		gwClient := scheduler.NewGatewayClient(*gatewayURL, *gatewayKey, *tickTimeout)
		gwClient.SetClock(clk)
		// Retry gateway connection with backoff — gateway may not be ready
		// when schedulerd starts (systemd ordering). Once connected, keep
		// retrying in the background if it ever drops.
		var gwConnected atomic.Bool
		for attempt := 0; attempt < 10; attempt++ {
			if err := gwClient.Ping(context.Background()); err != nil {
				wait := time.Duration(attempt+1) * 2 * time.Second
				log.Printf("WARN: gateway %s not reachable (attempt %d/10, retry in %v): %v", *gatewayURL, attempt+1, wait, err)
				clk.Sleep(wait)
			} else {
				loop.SetGatewayClient(gwClient)
				log.Printf("GATEWAY: connected to %s — using HTTP API instead of exec.Command", *gatewayURL)
				gwConnected.Store(true)
				break
			}
		}
		// GAP-048: when the gateway is unreachable at startup, the daemon
		// must honor --no-exec-fallback instead of silently degrading to
		// exec.Command spawns. With the flag set (the default), the spawner
		// has no HTTP client and drops ticks until the background reconnector
		// re-engages HTTP. Without the flag, fall back to exec as before.
		if !gwConnected.Load() {
			// SCHED-GAP-17097: name the consequence in fleet terms. The
			// existing WARNs describe the retry ladder; this line states
			// what an operator will actually see for the next hours.
			log.Printf("GATEWAY-CLIENT: startup warm-up FAILED after 10 attempts — endpoint=%s key_source=%s; "+
				"every admission defers with 'no gateway client and exec fallback disabled' until the "+
				"background reconnector (60s cadence) derives one (SCHED-GAP-17097)",
				*gatewayURL, keySourceLabel(*gatewayKey))
			if *noExecFallback {
				log.Printf("WARN: gateway %s unreachable after 10 retries — exec fallback disabled (--no-exec-fallback), staying idle", *gatewayURL)
				loop.EmitHighEvent("gateway", "gateway unreachable at startup and exec fallback disabled — staying idle", map[string]any{
					"gateway_url":      *gatewayURL,
					"no_exec_fallback": true,
					"retries":          10,
				})
			} else {
				log.Printf("WARN: gateway %s unreachable after 10 retries — falling back to exec.Command", *gatewayURL)
			}
		}
		// Launch background reconnector (GAP-048 fix): keeps trying if the
		// gateway drops later AND when the daemon started in fallback mode.
		// The original code skipped reconnection when gwConnected==false,
		// so a fallback-start daemon never re-engaged HTTP even after the
		// gateway recovered. Now the reconnector pings every 60s regardless
		// and calls SetGatewayClient on success.
		runGatewayReconnector(context.Background(), gwClient, func() {
			loop.SetGatewayClient(gwClient)
		}, &gwConnected, *gatewayURL, clk)
	}
	// SCHED-GAP-170: the gateway-health admission gate's boot line. The install
	// path logs its own line, so this call exists for the shape where NO client
	// was ever installed — an empty --gateway-url/--gateway-key, or a gateway
	// that stayed unreachable through startup's retries. Those are exactly the
	// hosts where the gate is unarmed and every spawn goes straight to the
	// gateway, so the first seconds of scheduler.log must SAY so instead of
	// staying silent. No-op once a boot line has been logged (never two lines).
	scheduler.LogGatewayHealthGateBootState()

	// Simulation count mode: generate N ticks and exit.
	if *simCount > 0 {
		// SCHED-GAP-1629: the window derives from the requested tick count.
		// RunBulkSim fires at most 8 ticks per 500ms ticker beat
		// (min(8, len(projects)) per fire), so ceil(count/8) beats are
		// needed on ANY clock — a real-clock run simply burns them as wall
		// time. ceil(count/8)*500ms + fixed headroom (fixture load + the
		// 1s simulated-completion sleep) replaces the old flat 30s window,
		// which FATALed "context deadline exceeded" for --sim-count 2000
		// (~480-tick ceiling) even though the run itself was healthy.
		window := BulkSimWindow(*simCount)
		simCtx, simCancel := context.WithTimeout(context.Background(), window)
		defer simCancel()
		if err := loop.RunBulkSim(simCtx, *simCount); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				log.Fatalf("FATAL: simulation: %v — %ds window supports ~%d ticks (8/fire, 500ms each); use SCHEDULER_TIME_MODE=sim SCHEDULER_TIME_SCALE=1000 or a lower --sim-count",
					err, int(window.Seconds()), 8*int(window/BulkSimBeat))
			}
			log.Fatalf("FATAL: simulation: %v", err)
		}
		log.Printf("SIM: generated %d ticks", *simCount)
		return
	}

	// Simulation fixture mode: create test projects, run multi-tick, report.
	if *simSetup {
		fixture := scheduler.NewSimFixture(db)
		runner := scheduler.NewSimRunner(loop, fixture)
		runner.SetIdleRate(*simIdle)
		// SCHED-GAP-1630: thread --sim-success into the runner. The flag
		// value used to be parsed and dropped here (SetSuccessRate had no
		// production call site), so every run simulated the hardcoded 0.85
		// default regardless of the operator's flag. RunMultiTick applies
		// the caller-set rate when it enables simulation — its precedence
		// (caller-set wins, else 0.85) is unchanged. SetSuccessRate accepts
		// only values in (0, 1], so an out-of-range flag value keeps the
		// 0.85 default instead of simulating a 0%-success fleet.
		runner.SetSuccessRate(*simSuccess)

		simCtx, simCancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer simCancel()

		report, err := runner.RunMultiTick(simCtx, *simTicks)
		if err != nil {
			log.Fatalf("FATAL: sim setup: %v", err)
		}
		fmt.Print(report.Summary())
		return
	}

	// Create all components.
	// DuckBrain sync is created up-front so its health can be surfaced in
	// /api/v1/status (fallback state: reachable, spool depth). Its Run loop
	// starts later in background (see below).
	duckbrain := sync.NewDuckBrainSync(db, *duckbrainNS, *duckbrainURL)
	duckbrain.SetClock(clk)
	duckbrain.SetInterval(*duckbrainInterval)
	apiServer := api.NewServer(db, loop)
	// PERF-001-R3-R3: route the DB-backed read surfaces through the
	// read-only pool (nil-safe: without it rdb() falls back to the shared
	// handle), and warm the /api/v1/health snapshot from boot so the first
	// second of the window serves it with no cold SELECT. Started BEFORE the
	// HTTP listener wires up below, so the first compute has usually already
	// landed by the time the first probe arrives.
	if readPool != nil {
		apiServer.SetReadDB(readPool)
		apiServer.StartHealthRefresher(readPoolCtx, 0)
	}
	// QA-CHS-195: surface the boot integrity probe verdict on /api/v1/health.
	apiServer.SetDBIntegrity(dbIntegrity.Status, dbIntegrity.Detail)
	apiServer.SetFailureWindow(*failureWindow)
	if hookSet != nil {
		apiServer.SetHooks(hookSet)
	}
	// REMOTE-003 (§2): the peer freshness window for the /api/v1/peers
	// surfaces (rendering law: stale + last_contact, never "down").
	apiServer.SetPeerFreshnessWindow(*peerWindow)
	// SCHED-GAP-131: the dead-feature reaper's prune window (weeks).
	apiServer.SetFeaturePruneWeeks(*featurePruneWeeks)
	// SCHED-GAP-1602: arm the operator-credential gate. Token mode wins when
	// both credentials are configured; basic mode is the browser path. An
	// EMPTY credential set leaves authOff, which is fail-closed — every
	// mutating route answers 503 until the operator configures one. Reads
	// are never gated.
	apiServer.SetAuthConfig(api.ResolveAuthConfig(operatorToken, operatorUser, operatorPassword))
	// REMOTE-013 (federation-query-spec §4): arm the per-caller READ policy
	// from the [federation] layer of the same root config. Empty/absent =
	// the deny-all policy — every federation read on every transport is
	// refused op_not_allowed until the operator publishes ops. Resolved
	// once at boot, immutable after arming (the auth-config shape).
	//
	// SCHED-GAP-17015: resolve the path before loading. A bare first boot has
	// no --config, and passing the empty flag value made the diagnostic name
	// "config" without a location and print a doubled "stat : stat :". The
	// historical default is named instead; a missing default is a normal
	// first-run state (INFO), while a missing explicit --config stays loud.
	fedConfigPath, fedConfigExplicit := resolveFederationConfigPath(*configFile)
	if rootFed, err := config.LoadRootConfig(fedConfigPath); err == nil {
		grants := make([]api.FederationReadGrant, 0, len(rootFed.Federation.Allow))
		for caller, g := range rootFed.Federation.Allow {
			grants = append(grants, api.FederationReadGrant{Caller: caller, Ops: g.Ops})
		}
		apiServer.SetFederationReadPolicy(api.ResolveFederationReadPolicy(grants))
		log.Printf("FEDERATION: read policy armed (%d caller grant(s))", len(grants))
	} else {
		log.Print(federationConfigUnavailableLine(fedConfigPath, fedConfigExplicit, err))
	}
	// SCHED-GAP-1575-B: arm the heavy-read request deadline BEFORE the
	// resolved-config snapshot below, so the deadline actually enforced and
	// the value GET /api/v1/config reports are one number (both write
	// api_read_timeout from the same resolved *apiReadTimeout).
	apiServer.SetReadTimeout(*apiReadTimeout)

	// ── REMOTE-009 (federation-query-spec §3, bus row): the query ANSWER side ──
	// The responder subscribes to fed.query.<self> and answers every
	// envelope through the SAME internal query entry point the HTTP
	// surface uses (api.Server.FederationBusHandler → federationOps +
	// the shared replay window), so a bus answer is the HTTP answer's
	// sibling by construction. Autonomy law: a disabled bus yields a nil
	// responder (a logged no-op — nothing ever dials); every runtime
	// failure inside Run is log-and-retry; neither boot nor a tick can
	// block on it. Closed with the subscriber at shutdown.
	federationResponder := federationQueryResponder(crierClient, apiServer)
	startFederationQueryResponder(federationResponder)

	// Deploy blocks (groups/templates) JSONL store: default paths next to the
	// DB when either flag is unset, overridable via --groups-file/--templates-file.
	// Deploy blocks store: resolve default JSONL paths next to the DB when flags are empty.
	groupsPath, templatesPath := *groupsFile, *templatesFile
	if groupsPath == "" {
		groupsPath = filepath.Join(filepath.Dir(*dbPath), "groups.jsonl")
	}
	if templatesPath == "" {
		templatesPath = filepath.Join(filepath.Dir(*dbPath), "templates.jsonl")
	}
	apiServer.SetBlocksStore(blocks.NewStore(groupsPath, templatesPath))
	// SCHED-GAP-17084: the delivery-time destination guard reads the SAME
	// groups.jsonl the deploy-block API writes, so an APPROVED destination_policy
	// is enforced on every tick report and timeout alert. No approved policy →
	// delivery is unchanged (the guard passes the configured target through).
	deliveryGroups := blocks.NewStore(groupsPath, templatesPath)
	scheduler.SetDestinationPolicySource(func() ([]blocks.Group, error) {
		return deliveryGroups.ListGroups()
	})
	// SCHED-GAP-17084 rework: there is NO sync path for groups.jsonl — the file
	// IS the source of truth, so a node started with a different --groups-file
	// (or an older copy of the same file) enforces a different mapping with no
	// signal at all. Log the resolved path and the sanitized policy fingerprint
	// at boot: two nodes with the same fingerprint enforce the same mapping, and
	// a mismatch is visible instead of silent. Nothing here prints a
	// destination (the fingerprint is a one-way <sha256:16> digest).
	if bootGroups, bootErr := deliveryGroups.ListGroups(); bootErr != nil {
		log.Printf("DEST-STORE: groups=%s UNREADABLE (%v) — delivery falls back to configured targets", groupsPath, bootErr)
	} else {
		log.Printf("DEST-STORE: groups=%s approved_policies=%d policy_fingerprint=%s",
			groupsPath, countApprovedPolicies(bootGroups), blocks.DestinationPolicyFingerprint(bootGroups))
	}
	// SCHED-GAP-219: the config_drift probe reads the seed file the daemon
	// actually booted from (the same --config resolution as above).
	apiServer.SetFleetTomlPath(*configFile)
	// SCHED-GAP-034: snapshot the ACTIVE three-layer config (TOML < env <
	// CLI) for GET /api/v1/config. By this point the flag vars carry the
	// resolved values — TOML overrides were applied above where flags sat
	// at their defaults, and SCHEDULER_* env overrides were applied earlier.
	// The gateway key is masked by SetResolvedConfig; it never reaches the wire.
	apiServer.SetResolvedConfig(api.ResolvedConfig{
		DBPath:                 *dbPath,
		Listen:                 *listen,
		PublicURL:              *publicURL,
		MinInterval:            minInterval.String(),
		MaxInterval:            maxInterval.String(),
		NumLevels:              *numLevels,
		WeightBudget:           *weightBudget,
		BudgetSource:           budgetSource,
		MaxConcurrent:          *maxConcurrent,
		TickTimeout:            tickTimeout.String(),
		GatewayResponseTimeout: gatewayResponseTimeout.String(),
		// SCHED-GAP-1681: the ARMED transient-retry count, so /api/v1/config
		// reports the same number the retry loop enforces.
		GatewayTransientRetries: *gatewayTransientRetries,
		// SCHED-GAP-1575-B: the ARMED heavy-read request deadline, so
		// /api/v1/config reports the same duration the handlers enforce.
		APIReadTimeout:          apiReadTimeout.String(),
		SlotPatience:            slotPatience.String(),
		TasksPacing:             tasksPacing.String(),
		LoadGateThreshold:       *loadGateThreshold,
		LoadGateHardThreshold:   *loadGateHardThreshold,
		SpawnMemLimitMB:         *spawnMemLimitMB,
		SessionSilenceGrace:     sessionSilenceGrace.String(),
		SessionPollLoopMinTicks: *sessionPollLoopMinTicks,
		GatewayHangCaptureAfter: scheduler.GatewayHangCaptureAfter().String(),
		ForemanRoutingMode:      foremanRoutingMode,
		ModelRatesFile:          *modelRatesFile,
		NamespaceMode:           *namespaceMode,
		AutoDisableFailureRate:  *autoDisableRate,
		AutoDisableWindow:       *autoDisableWindow,
		AutoDisableMinTicks:     *autoDisableMinTicks,
		FailureWindow:           *failureWindow,
		Gateway: api.GatewayConfigSnapshot{
			URL:            *gatewayURL,
			Key:            *gatewayKey,
			ForemanHome:    *foremanHome,
			NoExecFallback: *noExecFallback,
		},
		DuckBrain: api.DuckBrainConfigSnapshot{
			Namespace: *duckbrainNS,
			URL:       *duckbrainURL,
		},
	})
	apiServer.SetDuckBrainHealth(func() map[string]interface{} {
		h := duckbrain.Health()
		return map[string]interface{}{
			"reachable":            h.Reachable,
			"consecutive_failures": h.ConsecutiveErr,
			"last_error":           h.LastError,
			"last_ok_at":           h.LastOKAt,
			"spooled_pending":      h.Spooled,
			"duplicates_skipped":   h.DuplicatesSkipped,
			"disabled":             h.Disabled,
			"base_url":             h.BaseURL,
			"interval":             h.Interval,
		}
	})
	mcpServer := mcp.NewServer(db, loop)
	// S13: the hooks MCP tools read and write the SAME armed set the tick path
	// uses; without this the five tools would answer a configuration error.
	if hookSet != nil {
		mcpServer.SetHooks(hookSet)
	}
	// SCHED-GAP-1619: MCP mutations run behind the SAME resolved
	// operator-credential contract the REST gate (SCHED-GAP-1602) was armed
	// with above — one credential, one rotation, one decision ladder. Nil
	// (never armed) is the fail-closed arm: mutating tools/call refused,
	// reads open.
	mcpServer.SetOperatorAuth(api.ResolveAuthConfig(operatorToken, operatorUser, operatorPassword))
	// MCP serves the SAME JSONL block stores as the REST API (CTL-001):
	// both transports read/write one groups.jsonl + templates.jsonl.
	mcpServer.SetBlocksStore(blocks.NewStore(groupsPath, templatesPath))
	// REMOTE-010: the fed_* MCP tools route through the ONE internal query
	// entry point the HTTP surface runs (apiServer's
	// FederationQueryHandler) — one replay window, one freshness clock,
	// one audit row shared by every transport (federation-query-spec §3).
	mcpServer.SetFederationQueryHandler(apiServer.FederationQueryHandler)
	// REMOTE-012 (federation-query-spec §5): the aggregate's ask-side
	// transport is the bus client's Query — the SAME library entry the
	// CLI consumes. A disabled bus never dials: every aggregate leg then
	// degrades to a named transport-level error row and the aggregate
	// still answers (the §5 law — the primary answers with what it has).
	apiServer.SetAggregateTransport(crierClient.Query)
	// SCHED-GAP-174: /queue and /api/v1/queue must answer with ONE urgency.
	// The dashboard ranks with the same calculator the API server builds from
	// the resolved interval range (SetResolvedConfig →
	// newUrgencyCalculatorFromConfig over the min-interval/max-interval/
	// num-levels values snapshotted above) — one formula, one source, so the
	// two surfaces cannot disagree. These are the same resolved values that
	// became cfg.MinInterval/cfg.MaxInterval/cfg.NumLevels; duration strings
	// round-trip exactly through ParseDuration, so both derivations are equal.
	dashGen := dashboard.NewGenerator(db, scheduler.NewUrgencyCalculator(*minInterval, *maxInterval, *numLevels), *gatewayURL)
	// PERF-001-R3-R3: the dashboard's collect reads move to the read-only
	// pool too (Generator.SetDB, all read-only QueryContext/QueryRowContext
	// call sites) — db-projects/db-lanes/fleet-learned were the stages the
	// boot-window partial page named. Nil-safe: without a pool the generator
	// keeps the shared handle.
	if readPool != nil {
		dashGen.SetDB(readPool)
	}
	dashGen.SetClock(clk)
	dashGen.SetDuckBrainURL(*duckbrainURL)
	dashGen.SetSpawnCounts(loop.SpawnMethodCounts)
	// SCHED-GAP-1592: the Observatory's live data flows through the API —
	// the generator collects (one code path for the page, the SSE stream,
	// and the poll fallback), the API Server frames and pushes. The adapter
	// satisfies api.observatorySnapshotter without either package importing
	// the other.
	apiServer.SetObservatorySnapshot(dashGen)
	// SCHED-GAP-1592: the observatory_snapshot MCP tool collects through the
	// SAME Generator adapter the API's /api/v1/observatory routes use.
	mcpServer.SetObservatoryCollector(dashGen)
	// SCHED-GAP-1593: the tick drill-down resolves gateway_trace.session_id
	// into the agent's own state database to show what the agent generated.
	// Default path matches the Hermes state database; opened lazily and
	// read-only inside the dashboard (missing/unreachable degrades to an
	// explicit notice, never a failed render). The agentlog package holds
	// the read-only contract.
	agentStatePath := strings.TrimSpace(os.Getenv("SCHEDULER_AGENT_STATE_DB"))
	if agentStatePath == "" {
		agentStatePath = os.ExpandEnv("$HOME/.hermes/state.db")
	}
	dashGen.SetAgentStateDB(agentlog.NewReader(agentStatePath))
	// ADV-R09/G8: the dashboard renders the SAME effective budget the loop
	// was built with — never an independent literal.
	dashGen.SetWeightBudget(loop.WeightBudget())
	// SCHED-GAP-1594: the health panel's live/pushed card reads the same
	// resolved flag the Loop was armed with — one resolution, both consumers.
	dashGen.SetTickPushDisabled(*disableTickPush)
	// SCHED-GAP-1601: the operator console proxies every control through the
	// IN-PROCESS API handler (identical auth gate, identical handlers,
	// identical audit — the API is the single mutation point), and reads the
	// loop's authoritative paused flag for the console badge. The blocks
	// console lists the same JSONL store the API serves read-only; writes
	// flow through the proxy, so there is exactly one audit path.
	dashGen.SetControlAPIHandler(apiServer.Handler())
	dashGen.SetFleetPaused(loop.IsPaused)
	dashGen.SetBlocksStore(blocks.NewStore(groupsPath, templatesPath))
	// REMOTE-006: the dashboard's Remote section reads the SAME freshness
	// window the API's peer surfaces resolve, so "stale" means one thing.
	dashGen.SetPeerFreshnessWindow(*peerWindow)
	// PERF-001-R3-R3: warm the fleet-overview snapshot at boot, before any
	// render can ask for it. The collect pipeline's tail is subprocess work
	// (ci-warm gh probes, per-lane git enrichment) that cannot fit the 2.5s
	// render budget cold on an 880-lane fleet — measured rework1:
	// stages=db-projects[820ms],ci-warm[1.2s,in-flight] → served=partial on
	// the very first render even with DB reads on the read pool. A few
	// background passes right after wiring (bounded, detached, converged on
	// the CI cache) put the full snapshot in place before the boot window's
	// probes arrive, so GET / serves full pages instead of degrading.
	if readPool != nil {
		go dashGen.WarmOverviewBoot(readPoolCtx, 0)
	}

	// Compose all handlers into one mux.
	mux := http.NewServeMux()

	// Dashboard at /. Supports the per-table server-side controls
	// (SCHED-GAP-1598): each of the four stacked tables takes its own
	// search / sort / page / size params — projects (q/project/outcome/
	// sort/dir/size/page), recent ticks (tq/tsort/tsize/tpage), namespaces
	// (nq/nsort/nsize/npage) and utilization history (hq/hsort/hsize/hpage).
	// All optional; unknown values fall back to the documented defaults.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" && r.URL.Path != "/dashboard" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		q := r.URL.Query()
		params := dashboard.ParseFleetTableQuery(q)
		// PERF-001-R3-R2: the request context carries the render trace (so a
		// slow render logs its stage breakdown) and the client's cancellation.
		if err := dashGen.GenerateParamsFrom(r.Context(), w, params); err != nil {
			http.Error(w, err.Error(), 500)
		}
	})

	// htmx partial: rendered for the main dashboard's tbody every 10s, and
	// on every autorefresh with the SAME query params the page was rendered
	// with (the tbody's hx-get carries the operator's current table state),
	// so a refresh preserves search / page / sort instead of resetting it
	// (SCHED-GAP-1598).
	mux.HandleFunc("GET /dashboard/partial", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := dashGen.GenerateFleetTableParamsFrom(r.Context(), w, r.URL.Query()); err != nil {
			http.Error(w, err.Error(), 500)
		}
	})

	// Static assets bundled via Go embed (htmx.min.js).
	mux.HandleFunc("GET /static/htmx.min.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=300")
		_, _ = w.Write(dashGen.HTMXJS())
	})

	// SCHED-GAP-1599: the live-event toast client. The pattern is written as a
	// literal because the endpoint-table parity guard (internal/mcp) reads
	// route patterns from this source; internal/dashboard's tests pin the
	// literal, the dashboard constant (EventsToastAssetPath) and the layout's
	// <script src> to the same string, so the three cannot drift apart.
	mux.HandleFunc("GET /static/js/events-toast.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=300")
		_, _ = w.Write(dashGen.EventsToastJS())
	})

	// Project detail page: /projects/{name}.
	mux.HandleFunc("GET /projects/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		resolved, redirect, err := dashGen.ResolveProjectDetailName(name)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if resolved == "" {
			http.Error(w, "project not found: "+name, http.StatusNotFound)
			return
		}
		if redirect {
			http.Redirect(w, r, "/projects/"+resolved, http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := dashGen.GenerateProjectDetail(w, name); err != nil {
			if errors.Is(err, database.ErrProjectNotFound) {
				http.Error(w, "project not found: "+name, http.StatusNotFound)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})

	// Queue page: /queue.
	mux.HandleFunc("GET /queue", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := dashGen.GenerateQueue(w); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})

	// Lane tree page: /lanes/tree (SCHED-GAP-1587) — the fleet's lane
	// hierarchy rendered as a nested view: primaries at level 0, satellites
	// indented under their parents, per-row depth, dangling parents marked.
	mux.HandleFunc("GET /lanes/tree", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := dashGen.GenerateLaneTree(w); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})

	// Tick history page: /ticks (paginated, global tick log). Supports
	// server-side search/filter (SCHED-GAP-1593): q (substring against tick
	// id / project name), project, status, outcome — all optional, all
	// preserved across pagination links.
	// htmx polls return the #tick-history fragment only (HX-Request) — the
	// full page must never be swapped into its own poller.
	mux.HandleFunc("GET /ticks", func(w http.ResponseWriter, r *http.Request) {
		page := 1
		if p := r.URL.Query().Get("page"); p != "" {
			if n, err := strconv.Atoi(p); err == nil && n > 0 {
				page = n
			}
		}
		filter := database.TickFilter{
			Query:   r.URL.Query().Get("q"),
			Project: r.URL.Query().Get("project"),
			Status:  r.URL.Query().Get("status"),
			Outcome: r.URL.Query().Get("outcome"),
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		var err error
		if r.Header.Get("HX-Request") != "" {
			err = dashGen.GenerateTickHistoryPartial(w, page, filter)
		} else {
			err = dashGen.GenerateTickHistory(w, page, filter)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})

	// Tick detail page: /ticks/{id} (SCHED-GAP-1593) — the tick's own row,
	// its scheduler log events, and the agent's generated text resolved via
	// gateway_trace.session_id → the agent state database (read-only).
	mux.HandleFunc("GET /ticks/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := dashGen.GenerateTickDetail(w, id); err != nil {
			if errors.Is(err, database.ErrTickNotFound) {
				http.Error(w, "tick not found: "+id, http.StatusNotFound)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})

	// Namespace view page: /namespaces/{id}.
	mux.HandleFunc("GET /namespaces/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := dashGen.GenerateNamespaceView(w, id); err != nil {
			if errors.Is(err, database.ErrNamespaceNotFound) {
				http.Error(w, "namespace not found: "+id, http.StatusNotFound)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})

	// Health page: /health (daemon, db, gateway status); /healthz is an alias.
	// htmx polls return the .cards fragment only (HX-Request) — the full page
	// must never be swapped into its own poller.
	healthHandler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		var err error
		if r.Header.Get("HX-Request") != "" {
			err = dashGen.GenerateHealthPartial(w)
		} else {
			err = dashGen.GenerateHealth(w)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	}
	mux.HandleFunc("GET /health", healthHandler)
	mux.HandleFunc("GET /healthz", healthHandler)

	// Observatory page: /observatory (SCHED-GAP-1592) — live graphs over the
	// tick history. The query carries the filter (?window=&namespace=); the
	// page's controls reload with new params and the SSE stream
	// (/api/v1/observatory/stream, wired below) pushes re-computed
	// snapshots for the same filter.
	mux.HandleFunc("GET /observatory", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		q := r.URL.Query()
		if err := dashGen.GenerateObservatory(w, q.Get("window"), q.Get("namespace")); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})

	// REMOTE-006: the Remote section — every registered peer with its
	// last-seen event + staleness (the registry's window; stale ≠ down).
	// htmx polls return the peer-rows fragment only (HX-Request) — the same
	// contract as /health and /ticks.
	mux.HandleFunc("GET /remote", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		var err error
		if r.Header.Get("HX-Request") != "" {
			err = dashGen.GenerateRemoteRows(w)
		} else {
			err = dashGen.GenerateRemote(w)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})
	mux.HandleFunc("GET /remote/partial", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := dashGen.GenerateRemoteRows(w); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})

	// SCHED-GAP-1746: the Cadence & Residue page (/cadence) — configured
	// vs achieved starts/day plus the cooldown-pin residue detector. htmx
	// polls return the residue-rows fragment only (HX-Request) — the same
	// fragment contract as /remote and /health.
	mux.HandleFunc("GET /cadence", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		var err error
		if r.Header.Get("HX-Request") != "" {
			err = dashGen.GenerateCadenceResidueRows(w)
		} else {
			err = dashGen.GenerateCadence(w)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})
	mux.HandleFunc("GET /cadence/partial", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := dashGen.GenerateCadenceResidueRows(w); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})

	// SCHED-GAP-1601: the deploy blocks console page (/blocks) — groups +
	// templates listed read-only; every write goes through /dashboard/control.
	mux.HandleFunc("GET /blocks", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := dashGen.GenerateBlocksConsole(w, nil); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})

	// SCHED-GAP-1601: the control proxy — POST /dashboard/control carries a
	// urlencoded instruction (action + target + confirm/reason/…) and is
	// served by the API handler the generator holds (same auth gate, same
	// audit, same status codes). GET is refused (405) by the proxy itself.
	mux.HandleFunc("/dashboard/control", dashGen.ControlProxy)

	// Fleet Tape page: /tape (SCHED-GAP-1596) — the fleet as one instrument.
	// htmx polls return the board-rows fragment only (HX-Request) — the full
	// page must never be swapped into its own poller (same contract as
	// /ticks and /health). The browser JS drives updates from the SSE stream
	// (/api/v1/events/stream) with the shared auto-refresh cadence as
	// fallback; no poll against /api/v1/status or /api/v1/queue exists by
	// design (both wedge under load).
	mux.HandleFunc("GET /tape", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		var err error
		if r.Header.Get("HX-Request") != "" {
			err = dashGen.GenerateTapeRows(w)
		} else {
			err = dashGen.GenerateTape(w)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})

	// API at /api/
	mux.Handle("/api/", apiServer.Handler())

	// MCP at /mcp
	mux.Handle("/mcp", mcpServer.Handler())
	mux.Handle("/mcp/", mcpServer.Handler())

	// Start HTTP server with pprof on DefaultServeMux.
	// Custom mux handles API/MCP/dashboard. /debug/pprof/ falls through to DefaultServeMux.
	pprofMux := http.NewServeMux()
	pprofMux.Handle("/debug/pprof/", http.DefaultServeMux)
	pprofMux.Handle("/", mux)

	// SCHED-GAP-1607: arm the tick-permalink base for link-mode delivery.
	// Empty (unset) keeps link mode degrading to full at delivery time.
	scheduler.SetPublicBaseURL(*publicURL)
	if *publicURL != "" {
		log.Printf("DELIVER: public URL %s — deliver_mode=link builds tick permalinks against it", *publicURL)
	}
	if *tlsCert != "" && *tlsKey != "" && strings.HasPrefix(*publicURL, "http://") {
		// A cleartext permalink base while TLS is on hands operators
		// http://-scheme tick links: those pages load on an INSECURE origin,
		// so their notification affordances stay dead. WARN rather than
		// rewrite — the operator may front the daemon with a TLS proxy whose
		// public URL this flag is pinning.
		log.Printf("WARN: --public-url is http:// while TLS is enabled — permalinks would point at the cleartext origin")
	}

	// SCHED-GAP-1600: one scheme for every boot line, so "is the dashboard on a
	// secure origin?" is answerable from the log rather than guessed.
	scheme := "http"
	if *tlsCert != "" && *tlsKey != "" {
		scheme = "https"
	}
	// DOGFOOD-045: the MCP transport refuses cross-origin requests (DNS
	// rebinding). Arm it with the daemon's own origins — the configured
	// bind address (loopback aliases for wildcard binds) and the advertised
	// public URL — so a same-origin dashboard page passes while a rebound
	// attacker origin is refused with 403 before any protocol handling.
	mcpServer.SetAllowedOrigins(mcp.DaemonOrigins(scheme, *listen, *publicURL))
	server := &http.Server{
		Addr: *listen,
		// PERF-001-R3-R2: the slow-request observer wraps the whole mux. It
		// installs the per-request render trace the dashboard marks its stages
		// on, and prints one SLOW-REQ line (path, duration, bytes, wait
		// reason) for any request over SCHEDULER_SLOW_REQUEST_MS. Before this,
		// the 79.7s cold GET / left NO record in the log at all.
		Handler: slowRequests(pprofMux),
	}
	// QA-CHS-194: the listener is created SYNCHRONOUSLY, before a single
	// announcement line. A restart onto an occupied port used to log
	// "HTTP: listening on ..." (plus Dashboard/API/MCP/Auth) and then die
	// with "bind: address already in use", so the restart log of a failed
	// start was indistinguishable from a good one — and /api/v1/health kept
	// answering from the OLD process. Now a bind failure exits non-zero with
	// the address and errno, and no readiness line anywhere in that log.
	if err := tlsPairValid(*tlsCert, *tlsKey); err != nil {
		log.Fatalf("%s: %v", strings.ToUpper(scheme), err)
	}
	ln, bindErr := net.Listen("tcp", *listen)
	if bindErr != nil {
		log.Fatalf("%s: bind failed on %s: %v — no listener bound, no readiness line emitted, not serving", strings.ToUpper(scheme), *listen, bindErr)
	}
	go func() {
		log.Printf("%s: listening on %s", strings.ToUpper(scheme), *listen)
		log.Printf("  Dashboard: %s://%s/", scheme, *listen)
		log.Printf("  API:       %s://%s/api/v1/health", scheme, *listen)
		log.Printf("  MCP:       %s://%s/mcp", scheme, *listen)
		if scheme == "https" {
			// The whole point of the flag pair: browsers require a secure
			// context for Notification and serviceWorker, and an https origin
			// is one. Name it so the property is not assumed.
			log.Printf("  Origin:    SECURE CONTEXT (TLS) — cert %s", *tlsCert)
		}
		// SCHED-GAP-1602: one boot line that answers "are mutations gated?" —
		// NEVER prints the credential itself.
		switch {
		case operatorToken != "":
			log.Printf("  Auth:      operator token REQUIRED for mutating routes")
		case operatorUser != "":
			log.Printf("  Auth:      operator basic auth REQUIRED for mutating routes")
		default:
			log.Printf("  Auth:      FAIL-CLOSED — no operator credential configured; every mutating route answers 503 until SCHEDULER_OPERATOR_TOKEN/[api] operator_token is set")
		}
		if err := serveDashboard(server, ln, *tlsCert, *tlsKey); err != nil && err != http.ErrServerClosed {
			log.Fatalf("%s: %v", strings.ToUpper(scheme), err)
		}
	}()

	// Start the evaluation loop in background.
	go loop.Run()

	// ADV-R07: board-driven wake. The watcher polls enabled projects'
	// board files and forces a re-evaluation ~5 min after a board write
	// (bounded debounce). Ordering-only by law: cooldown stays the sole
	// admission authority, and every watcher failure fails open to the
	// clock cadence. A nil gateway/exec-less run keeps it armed — it
	// only adds evaluation triggers.
	boardWatcher := scheduler.NewBoardWakeWatcher(db, loop.ForceEvaluate)
	boardWatcher.SetClock(clk)
	// SCHED-GAP-1764 wake coalescing: after a lane concludes dry_run/
	// no_changes, board-wake-triggered re-ticks are suppressed for 1x its
	// cooldown_s. `[scheduler] wake_coalesce_s` is the fleet-wide override
	// (0 = keep the built-in 1x cooldown_s); a per-lane persisted window is a
	// schema follow-up — the per-lane in-memory seam is
	// SetWakeCoalesceWindowFor. Read-only knob: nothing here changes a
	// cooldown or admits/skips a spawn.
	if rootCfg, cfgErr := config.LoadRootConfig(*configFile); cfgErr == nil && rootCfg.Scheduler.WakeCoalesceS > 0 {
		boardWatcher.SetWakeCoalesceWindow(time.Duration(rootCfg.Scheduler.WakeCoalesceS) * time.Second)
		log.Printf("Board wake coalescing: window %ds (scheduler.wake_coalesce_s)", rootCfg.Scheduler.WakeCoalesceS)
	}
	boardWatcher.Start()

	// SCHED-GAP-17002: wake tables. The runner fires persisted promises to
	// run a lane at a set time (or on an external POST). A fired wake spawns
	// through the operator path (manual bypass (e)) with wake_table
	// provenance; a blackout window defers it. Same fail-open family as the
	// board watcher: a DB error leaves wakes pending, cadence unaffected.
	wakeRunner := scheduler.NewWakeTableRunner(db, loop.SpawnForWakeTable)
	wakeRunner.SetClock(clk)
	wakeRunner.Start()
	defer wakeRunner.Stop()
	// The API's /fire endpoint routes through the runner (nil-wired = 503).
	apiServer.SetWakeFirer(func(ctx context.Context, id string) (any, bool, error) {
		return wakeRunner.FireExternal(ctx, id)
	})
	// CTL-003: the MCP wake tools fire through the SAME runner — one copy of
	// the truth, no second fire path.
	mcpServer.SetWakeFirer(func(ctx context.Context, id string) (any, bool, error) {
		return wakeRunner.FireExternal(ctx, id)
	})

	// Start DuckBrain sync in background.
	go func() {
		duckbrain.Run(context.Background())
	}()

	// Wait for the shutdown signal — armed BEFORE the "ready" line below so
	// that line is a true "handlers installed" barrier. The subprocess test
	// (cmd/schedulerd/instance_identity_subproc_test.go) and any supervisor
	// that greps the log FILE for "schedulerd ready" may then deliver SIGTERM
	// with no window in which the default disposition kills the daemon
	// mid-boot instead of running this graceful path. Registering it after
	// printStatus() left such a window (wider under CI/host load) and was the
	// INT-CI-178 flake: the child died with no "Shutdown complete".
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	// SCHED-GAP-148: the startup announcement carries the build identity, so
	// one grep of the boot log answers "which commit is this daemon running?"
	// — the same sha this daemon serves as /api/v1/status build_sha, which
	// ops/check-daemon-freshness.sh compares against the newest commit
	// touching admission/scheduling code. Shape:
	//   build version=<ver> sha=<8-char-or-injected-scope> built=<rfc3339>
	log.Printf("schedulerd ready — build version=%s sha=%s built=%s",
		version.Current(), version.CurrentCommit(), version.CurrentBuildDate())
	printStatus(db)

	sig := <-sigCh
	log.Printf("Received %v, shutting down...", sig)

	// ADV-R07: stop the board watcher before the loop drains.
	boardWatcher.Stop()

	// PERF-001-R3-R3: stop the health snapshot refresher first so its
	// in-flight compute lands before the read pool closes.
	readPoolCancel()

	// REMOTE-004: stop the bus subscriber before the loop drains — Close
	// tears the connections down and joins the loops (no-op when disabled).
	// REMOTE-009: the query responder (same no-op-when-disabled law) is
	// torn down alongside it.
	federationResponder.Close()
	crierSubscriber.Close()

	loop.Stop()
	// Wait for in-flight ticks to complete (with a generous timeout).
	// Spawned ticks can run up to tickTimeout; we give them a chance to
	// finish naturally before the HTTP server begins its own drain.
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Printf("HTTP shutdown: %v", err)
	}
	log.Println("Shutdown complete")
}

// SCHED-GAP-1647 canonical paths — the production identity, not the flag
// defaults. defaultLogPath is the documented production log
// (~/.hermes/coding-hermes/scheduler.log) and defaultDBPath is the
// production --db; resolving them at call time (not package init) keeps
// $HOME-dependent paths testable under t.Setenv.
var (
	defaultDBPath  = func() string { return os.ExpandEnv("$HOME/.hermes/coding-hermes/scheduler.db") }
	defaultLogPath = func() string { return os.ExpandEnv("$HOME/.hermes/coding-hermes/scheduler.log") }
)

// resolveLogFile returns the effective log path for a schedulerd instance
// (SCHED-GAP-1647). The precedence is: an explicitly-passed --log-file wins
// verbatim (explicitSet; an explicit empty value keeps its documented
// meaning — empty disables the file log). Otherwise the path is DERIVED
// from the db path: the default --db keeps the documented production log
// path, and any other db derives <db>.log so a scratch instance started
// with its own -db (and --listen) never appends its boot/shutdown lines —
// including its "Shutdown complete" — into the production log. A shutdown
// line in the production log therefore means the production daemon.
//
// The production-safe property is proven, not assumed: the systemd unit
// passes -db <production db>, which equals defaultDBPath(), so the derived
// branch returns defaultLogPath() — the same path the flag default used to
// carry (tests: resolveLogFile uses the same production pair).
func resolveLogFile(dbPath, logFile string, explicitSet bool) string {
	if explicitSet {
		return logFile
	}
	prodDB, prodLog := defaultDBPath(), defaultLogPath()
	if filepath.Clean(dbPath) == filepath.Clean(prodDB) {
		return prodLog
	}
	return dbPath + ".log"
}

func printStatus(d *sql.DB) {
	ctx := context.Background()
	projects, err := database.ListProjects(ctx, d, false)
	if err != nil {
		return
	}
	enabled := 0
	for _, p := range projects {
		if p.Enabled {
			enabled++
		}
	}
	sep := strings.Repeat("─", 50)
	log.Print(sep)
	log.Printf("Fleet: %d projects (%d enabled)", len(projects), enabled)
	var n int
	_ = d.QueryRowContext(ctx, `SELECT COUNT(*) FROM ticks WHERE status='running'`).Scan(&n)
	log.Printf("Active ticks: %d", n)
	log.Print(sep)
}

// countApprovedPolicies counts the groups carrying an APPROVED destination
// policy — the ones the delivery guard treats as authoritative (SCHED-GAP-17084).
func countApprovedPolicies(groups []blocks.Group) int {
	approved := 0
	for _, group := range groups {
		if group.DestinationPolicy != nil && group.DestinationPolicy.Approved {
			approved++
		}
	}
	return approved
}
