package scheduler

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coding-hermes/scheduler/internal/clock"
	"github.com/coding-hermes/scheduler/internal/config"
	"github.com/coding-hermes/scheduler/internal/database"
)

// Cost estimation constants for real ticks where session export is unavailable
// (ADV-R09/G8). estTokensIn/estTokensOut were recalibrated 2026-09-16 from
// MEASURED fleet actuals in scheduler.db (ticks with recorded usage, Sep-2026
// window: avg ~435K in / ~3.5K out; all-time completed avg ~888K in / ~6.5K
// out). The prior 8000/2000 literal understated measured input ~9.3x-111x,
// making "recorded spend vs budget" fiction. These remain ESTIMATES for
// tick-less/telemetry-less projects only — every tick with real usage records
// its measured tokens (cost_source=measured/gateway), and surfaces mark the
// difference.
const (
	estTokensIn  = 435000 // estimated input tokens per tick (measured avg 2026-09)
	estTokensOut = 3500   // estimated output tokens per tick (measured avg 2026-09)
	// estCostPerIn/Out: per-token USD for the LEGACY estimate tier and the
	// gitreins judge usage conversion (cost.go). $2/$8 per 1M — the same
	// documented blend as unknownModelFallbackRate.
	estCostPerIn   = 0.000002
	estCostPerOut  = 0.000008
	estCostPerTick = float64(estTokensIn)*estCostPerIn + float64(estTokensOut)*estCostPerOut
)

// Cost source classifications (ADV-R09/G8). Every persisted tick row carries
// one of these in ticks.cost_source so any spend surface can distinguish
// measured money from estimated money instead of laundering the estimate
// through as fact:
//
//	measured  — exec-path tick; real USD from Hermes state.db telemetry AND
//	            the session's real input/output tokens (recorded since
//	            ADV-R09; previously these rows wrote 0/0 tokens).
//	gateway   — gateway-path tick; the gateway response's own usage block
//	            (input/output tokens + router-priced cost).
//	estimated             — no telemetry was available; the recalibrated
//	                        estTokens* constants above stand in on a PAYG lane.
//	estimated_subincluded — no telemetry was available and the resolved lane
//	                        is prepaid/subscription-backed: $0 marginal spend.
//	simulated             — dry-run sim ticks (sim_spawn.go).
//	legacy                — migration v36 marker for rows written before
//	                        cost_source existed.
const (
	CostSourceMeasured             = "measured"
	CostSourceGateway              = "gateway"
	CostSourceEstimated            = "estimated"
	CostSourceEstimatedSubincluded = "estimated_subincluded"
	CostSourceSimulated            = "simulated"
)

// estimateTickCost returns estimated token counts and cost for a real tick.
// Real session export (hermes sessions export) is a future task; for now we
// use the measured-average constants so cost aggregation works from day one,
// marked estimated (never presented as measured spend).
func estimateTickCost() (tokensIn, tokensOut int, costUSD float64) {
	return estTokensIn, estTokensOut, estCostPerTick
}

// Spawner launches coding-hermes foreman processes.
type Spawner struct {
	foremanRoutingMode string // frozen after boot wiring; empty retains router policy
	// clk is this component's time seam (SCHED-GAP-169). The zero value
	// reads as the wall clock; NewLoop propagates its own clock here so a
	// test that installs a simulator clock drives the whole component tree,
	// not just evaluate().
	clk           clockSeam
	db            *sql.DB
	maxConcurrent int
	active        map[string]*exec.Cmd // tickID -> running process
	mu            sync.Mutex
	timeout       time.Duration
	// gatewayResponseTimeout (SCHED-GAP-117) is the per-turn deadline applied
	// to a single gateway /v1/responses POST — deliberately SHORTER than the
	// tick deadline (timeout / effectiveTickTimeout). A hung POST previously
	// consumed the whole --tick-timeout slot undetected (measured:
	// completed_at = spawned_at + exactly 7200s, zero tool calls in the
	// foreman's agent.log). The turn ctx is a child of the session ctx, so
	// the effective POST deadline is min(gatewayResponseTimeout,
	// effectiveTickTimeout); a trip while the tick deadline is still alive
	// classifies the tick as a stalled failure instead of waiting for the 2h
	// backstop.
	gatewayResponseTimeout time.Duration
	// idleIntervention (SCHED-GAP-1688) arms the end-of-tick hook: when true,
	// a tick that completes with ZERO artifacts (no commits AND no new board
	// rows in the tick window) gets ONE extra bounded turn fired into the SAME
	// live gateway session before it closes — do the work now, or write WHY
	// not (persisted in DuckBrain). Global, default OFF (env
	// SCHEDULER_IDLE_INTERVENTION). The extra turn is never counted as work:
	// the tick's outcome is still decided by the artifacts re-measured after
	// it, so an explained idle tick stays an idle tick.
	idleIntervention bool
	// gatewayTransientRetries (SCHED-GAP-1681) is the bounded transient-retry
	// count for the GAP-080 loop: how many times a transient gateway failure
	// (5xx, refused dial, SSE stream ended without a terminal event, body
	// read/unmarshal) is retried on the SAME model/provider pair with the
	// SAME session key (X-Hermes-Session-Key: tickID) before the spawn path
	// classifies the tick (stalled / deferred / drop / exec fallback).
	// Default gatewayRetryDefaultMax (3, the pre-1681 hardcoded value);
	// 0 = single attempt, the retry loop is skipped entirely; negative
	// values are ignored by the setter. The session-key reuse on every
	// attempt IS the session continuation: the gateway scopes the run under
	// the tick id, so a retry re-attaches to the same session instead of
	// starting a fresh one (see gateway_client.go's SendResponse docs).
	gatewayTransientRetries int
	// delivered (SCHED-GAP-17038) is the per-spawner registry of tick ids
	// whose gateway session already streamed output on an exhausted transient
	// retry sequence. The exhaustion sites below mark it (and append the
	// delivered-once marker to the row's error text); Spawn consults it at
	// entry and refuses a same-tick-id respawn, so delivered work is never
	// re-run under its tick id. Zero value is usable (lazily initialized).
	delivered deliveredTickRegistry
	model     string
	provider  string
	// SCHED-GAP-064: global (env) fallback tier for the spawn model/provider
	// chain. Applied AFTER the project's primary and fallback tiers; skipped
	// entirely when a project sets NoGlobalFallback.
	fallbackModel    string
	fallbackProvider string
	// SCHED-GAP-065: idle-lane tiers for ticks on boards with ZERO pending
	// tasks. The project's idle tier (fleet.toml idle_model/idle_provider)
	// is prepended to the regular chain; the env tier below is the global
	// idle lane behind it — gated by NoGlobalFallback like the other
	// spawner-level (env) tiers. Empty = no idle lane (idle ticks resolve
	// exactly like work ticks).
	idleModel    string
	idleProvider string
	// router resolves the spawn model/provider to the task router's
	// cheapest HEALTHY head at spawn time (TASK-ROUTER-001). Wired from
	// SCHEDULER_ROUTER_CMD in NewSpawner; nil (the default in tests and
	// on hosts without the env var) = router disabled, spawns resolve
	// exactly as before the router (fail-open).
	router *RouterClient
	// circuit records (provider, model) spawn outcomes into the shared
	// circuit-breaker state via router_circuit.py (TASK-ROUTER-002).
	// Wired from SCHEDULER_CIRCUIT_CMD in NewSpawner; nil (the default
	// in tests and on hosts without the env var) = recording disabled,
	// spawns behave exactly as before the breaker (fail-open — the
	// circuit script is a side effect, never a gate).
	circuit *CircuitClient
	// pendingCounter reads board pending counts for idle-tick routing
	// (SCHED-GAP-065). Defaults to the package-level shared instance; nil
	// (tests, tooling) biases every spawn to the work chain — the
	// conservative default that never cheap-routes real work.
	pendingCounter *PendingTaskCounter
	foremanHome    string         // HERMES_HOME for foreman config
	gateway        *GatewayClient // HTTP API client (nil = use exec.Command)
	noExecFallback bool           // disable exec.Command fallback on gateway failure

	// SCHED-GAP-1594: per-tick git push behind a flag. Default false — the
	// pre-flag behavior (push at tick exit) is kept for backward compat.
	// When true, Wait()'s completed branch skips pushTickWork entirely: the
	// web dashboard becomes the primary update surface, and the strand-push
	// cron is the only remaining pusher. Never fails a tick either way.
	tickPushDisabled bool // SCHED-GAP-1594: skip the per-tick git push at tick exit

	// SCHED-GAP-1712: the GLOBAL tier of the endpoint resolution — captured
	// from the client SetGatewayClient installed, so the resolver can name
	// the global source without re-deriving it. Empty means this daemon has
	// no global endpoint at all (exec-fallback shape).
	gatewayURL string
	gatewayKey string
	// gatewayEndpoints caches the derived per-endpoint clients: one
	// GatewayClient per non-global resolved URL, created on first use and
	// kept for the daemon's lifetime (same timeout + clock as the daemon
	// client, empty implicit key — the resolved key is passed per request).
	// Guarded by gwMu, deliberately NOT s.mu: the dispatch path must never
	// contend on the active-tick lock to read an endpoint. nil until the
	// first non-global endpoint is seen.
	gatewayEndpoints map[string]*GatewayClient
	gwMu             sync.Mutex

	// SCHED-GAP-17097: the fleet-level voice for a nil client. The per-tick
	// DEFERRED line and HIGH event already exist; this adds ONE line per
	// window naming the missing endpoint/key source, so hours of deferrals
	// read as one outage instead of routine lane noise.
	gwMissingWarn gatewayClientMissingWarner

	// events is an optional EventLogger. When set, terminal gateway-key
	// rejections (GAP-035) emit a HIGH event so a key regression is
	// immediately visible instead of producing thousands of silent failed
	// ticks. Nil is safe — tests and tooling construct Spawners standalone.
	events *EventLogger

	// heartbeatInterval is the cadence at which a running tick's row gets its
	// heartbeat_at refreshed (S-GAP-003). The gateway zombie reaper treats a
	// pid=0 row whose heartbeat is stale as orphaned. Tests shrink this.
	heartbeatInterval time.Duration

	// Prometheus-style spawn counters since last restart.
	spawnCountHTTP int64
	spawnCountExec int64

	// spawnGatewayErrors counts transient gateway spawn failures (HTTP 5xx,
	// network/timeout, read/unmarshal) since last restart (SCHED-GAP-080).
	// Auth rejections (401/403, ErrGatewayKeyRejected) are NEVER counted —
	// they are terminal, not transient. Exposed via GatewayErrorCount().
	spawnGatewayErrors int64

	// consecutiveGatewayDrops counts CONSECUTIVE gateway-failed spawn DROPS
	// per project (GAP-050): a spawn that fails with a non-auth gateway error
	// while exec fallback is disabled drops the tick, and each such drop
	// increments this project's counter. Reset to zero by the next
	// successful spawn; at exactly 2 consecutive drops an alert HIGH event
	// fires (never re-firing beyond the threshold until a reset). Auth
	// rejections (ErrGatewayKeyRejected) NEVER touch this map — they stay
	// terminal on the GAP-035 path. Guarded by s.mu.
	consecutiveGatewayDrops map[string]int

	// tickSessionCancels (SCHED-GAP-1674) is the per-tick session-context
	// cancel registry for RUNNING gateway ticks: tickID -> the cancel of the
	// session ctx created in Spawn(). The builder no-artifact guard cancels
	// a session through here — the identical mechanism the session deadline
	// uses — so the in-flight POST aborts and the spawn path's existing
	// completion handling closes the row. Entries are removed on every
	// return path (defer in the gateway block). Guarded by s.mu.
	tickSessionCancels map[string]context.CancelFunc

	// guardAbortedTicks (SCHED-GAP-1674) marks ticks whose session the
	// builder no-artifact guard cancelled, consumed exactly once by the
	// spawn path to classify the outcome. Guarded by s.mu.
	guardAbortedTicks map[string]bool

	// silenceTicks (SCHED-GAP-1707) marks ticks the session-silence
	// watchdog terminated, carrying the session_silent partial-telemetry
	// tuple (with the measured quiet duration). Consumed exactly once by
	// the spawn path's classification site — the same consume-once
	// contract as guardAbortedTicks. Guarded by s.mu.
	silenceTicks map[string]partialTelemetry

	// pollLoopTicks (SCHED-GAP-1698) marks ticks the poll-loop idle guard
	// terminated, carrying the sleep_poll partial-telemetry tuple (with the
	// confirmed polling span on silenceS). Consumed exactly once by the
	// spawn path's classification site — the same consume-once contract as
	// silenceTicks. Guarded by s.mu.
	pollLoopTicks map[string]partialTelemetry
}

// sendTurn (SCHED-GAP-119) is the single dispatch seam for one gateway
// /v1/responses POST. When supervise is true (per-turn knob armed and below
// the tick deadline) the POST is activity-aware: SendResponseStream sends
// stream:true and applies an IDLE deadline reset by every real SSE event,
// so a demonstrably active turn never trips it and a byte-silent hang
// aborts at the same deadline as GAP-117. When supervise is false the
// legacy non-streaming POST runs under turnCtx — byte-for-byte pre-119.
//
// turnDeadline is THIS tick's resolved per-turn deadline (SCHED-GAP-1755):
// the namespace's turn_deadline override when one is armed, the global knob
// otherwise. It must be passed in rather than re-read from the Spawner — the
// per-namespace tier means the knob is a PER-TICK fact, and reading the
// global field here would apply the fleet-wide 30m to a namespace that
// overrode it (the text would name one value while the wire enforced
// another). Zero means "no per-turn deadline for this tick" (the exempt
// family): the supervised branch is not taken at all.
//
// Every attempt (primary + GAP-080 retry + chain hops) merges its
// GatewayPOSTTrace into *tickTrace; logPOSTTrace persists + logs it (AC 1).
func (s *Spawner) sendTurn(gw *GatewayClient, sessionCtx, turnCtx context.Context, supervise bool, turnDeadline, effectiveTimeout time.Duration,
	prompt, model, provider, key, tickID, project string, tickTrace **GatewayPOSTTrace, stall *bool) (*Response, error) {
	if supervise {
		deadline := turnDeadline
		if deadline > effectiveTimeout {
			deadline = effectiveTimeout
		}
		// SCHED-GAP-17042: register the lane/project under this tick id so
		// the stream-level hang capture (which only sees the session key)
		// can name the project in the request-dump artifact.
		registerGatewayHangContext(tickID, project)
		defer unregisterGatewayHangContext(tickID)
		r, trace, err := gw.SendResponseStream(sessionCtx, prompt, model, provider, key, tickID, deadline)
		trace.Model, trace.Provider = model, provider
		trace.TickID, trace.Project = tickID, project
		mergePostTrace(tickTrace, trace)
		// Fold the stall classification HERE, while the session ctx is
		// still alive — the closure's deferred cancel() would otherwise
		// make ctx.Err()==nil unsatisfiable by the time Spawn checks it
		// (the exact trap the GAP-117 capture-defer comment describes).
		// Also stamp the deadline-abort classification on the merged
		// trace for the JSON-fallback path (the SSE path sets it inline).
		var turnAbort *TurnDeadlineError
		if errors.As(err, &turnAbort) {
			if sessionCtx.Err() == nil {
				*stall = true
			}
			if *tickTrace != nil {
				(*tickTrace).Classification = "aborted-by-turn-deadline"
				(*tickTrace).IdleFired = true
			}
		} else if errors.Is(err, ErrTickDeadlineExceeded) {
			// SCHED-GAP-1684: the TICK wall (session ctx) tore the POST
			// down — name it in the trace so gateway_trace audits a
			// self-timeout instead of a generic transport error.
			if *tickTrace != nil {
				(*tickTrace).Classification = "aborted-by-tick-deadline"
			}
		}
		return r, err
	}
	// SCHED-GAP-1681: the legacy path records a trace for EVERY attempt —
	// failed ones included — so the merged tick trace's Attempts count is
	// honest on every outcome (the GAP-080 retry loop re-sends through this
	// seam, and a failed retry used to vanish: postTrace showed 1 attempt
	// even when 4 POSTs were made). A failed attempt carries
	// classification=transport-error (the same string SendResponseStream
	// stamps); a successful one completed/wall, unchanged. The session-key
	// contract is the same on both paths: tickID rides X-Hermes-Session-Key
	// (SendResponseWithSessionKey), so a retry CONTINUES the tick's gateway
	// session instead of minting a new one.
	start := s.clock().Now()
	r, err := gw.SendResponseWithSessionKey(turnCtx, prompt, model, provider, key, tickID)
	now := s.clock().Now()
	attemptTrace := &GatewayPOSTTrace{
		TickID:   tickID,
		Project:  project,
		Model:    model,
		Provider: provider,
		Start:    start,
		Finish:   now,
		// DeadlineMode "wall": no activity signal on the legacy path.
		DeadlineMode: "wall",
		Attempts:     1,
	}
	if err != nil {
		attemptTrace.Classification = "transport-error"
	} else {
		attemptTrace.Classification = "completed"
	}
	mergePostTrace(tickTrace, attemptTrace)
	return r, err
}

// logPOSTTrace (SCHED-GAP-119 AC 1) stamps the tick/project on the merged
// trace, persists it on the ticks row (gateway_trace JSON column, migration
// v28) and emits the stable grep-able scheduler.log line. Best-effort: a
// failed UPDATE logs a WARN and never fails the tick on its own.
func (s *Spawner) logPOSTTrace(tickID string, trace *GatewayPOSTTrace) {
	if trace == nil {
		return
	}
	trace.Finish = s.clock().Now()
	trace.Elapsed = trace.Finish.Sub(trace.Start)
	trace.ElapsedMS = trace.Elapsed.Milliseconds()
	trace.DeadlineMS = trace.Deadline.Milliseconds()
	log.Printf("GATEWAY-POST-TRACE: tick=%s project=%s model=%s provider=%s classification=%s mode=%s deadline=%v elapsed=%v events=%d attempts=%d session=%s idle_fired=%t",
		trace.TickID, trace.Project, trace.Model, trace.Provider,
		trace.Classification, trace.DeadlineMode, trace.Deadline, trace.Elapsed,
		trace.Events, trace.Attempts, trace.SessionID, trace.IdleFired)
	if s.db == nil {
		return
	}
	blob, err := json.Marshal(trace)
	if err != nil {
		log.Printf("WARN: marshal gateway trace for %s: %v", tickID, err)
		return
	}
	if _, err := s.db.Exec(`UPDATE ticks SET gateway_trace = ? WHERE id = ?`, string(blob), tickID); err != nil {
		log.Printf("WARN: persist gateway trace for %s: %v", tickID, err)
	}
}

// NewSpawner creates a spawner with the given concurrency limit and defaults.
func NewSpawner(db *sql.DB, maxConcurrent int, timeout ...time.Duration) *Spawner {
	mode, err := config.ParseForemanRoutingMode(os.Getenv("SCHEDULER_FOREMAN_ROUTING_MODE"))
	if err != nil {
		// Preserve the constructor API while refusing unsafe configuration before
		// any tick can be dispatched. The daemon validates at boot as well.
		panic(err)
	}
	to := 30 * time.Minute
	if len(timeout) > 0 {
		to = timeout[0]
	}
	return &Spawner{
		foremanRoutingMode:     mode,
		db:                     db,
		maxConcurrent:          maxConcurrent,
		active:                 make(map[string]*exec.Cmd),
		timeout:                to,
		gatewayResponseTimeout: gatewayResponseTimeoutFromEnv(),
		// SCHED-GAP-1681: the transient-retry count resolves the same
		// precedence chain as the deadline — env default here, daemon
		// flag/TOML override via SetGatewayTransientRetries at boot.
		gatewayTransientRetries: gatewayTransientRetriesFromEnv(),
		idleIntervention:        idleInterventionFromEnv(),
		model:                   getEnvOrDefault("SCHEDULER_FOREMAN_MODEL", "deepseek-v4-flash"),
		provider:                getEnvOrDefault("SCHEDULER_FOREMAN_PROVIDER", "deepseek-foreman"),
		fallbackModel:           getEnvOrDefault("SCHEDULER_FOREMAN_FALLBACK_MODEL", "deepseek-v4-flash"),
		fallbackProvider:        getEnvOrDefault("SCHEDULER_FOREMAN_FALLBACK_PROVIDER", "deepseek-foreman"),
		idleModel:               getEnvOrDefault("SCHEDULER_FOREMAN_IDLE_MODEL", ""),
		idleProvider:            getEnvOrDefault("SCHEDULER_FOREMAN_IDLE_PROVIDER", ""),
		// TASK-ROUTER-001: the task router is OPT-IN via env — hosts
		// without SCHEDULER_ROUTER_CMD (and every test) keep the
		// pre-router resolution exactly (fail-open default). The command
		// is a full vector so the binary + flags are overridable; the
		// project and --format json are appended at resolve time.
		router: routerFromEnv(),
		// TASK-ROUTER-002: the circuit recorder is OPT-IN via env —
		// hosts without SCHEDULER_CIRCUIT_CMD (and every test) keep the
		// pre-breaker behavior exactly (fail-open default). Same full
		// command vector contract as the router; the subcommand + pair
		// are appended at record time.
		circuit:           circuitFromEnv(),
		pendingCounter:    defaultPendingCounter,
		foremanHome:       os.ExpandEnv("$HOME/.hermes/foreman"),
		heartbeatInterval: 5 * time.Minute,
	}
}

// getEnvOrDefault returns the value of envVar if set, otherwise fallback.
func getEnvOrDefault(envVar, fallback string) string {
	if v := os.Getenv(envVar); v != "" {
		return v
	}
	return fallback
}

// DefaultGatewayResponseTimeout is the default per-turn deadline applied to a
// gateway /v1/responses POST (SCHED-GAP-117): 30 minutes. One POST is one LLM
// turn (the fleet's longest healthy turns run well under this — model thinking
// + tool loops complete in single-digit minutes; only a wedged provider or a
// dead gateway connection exceeds it), so 30m tolerates slow providers while
// catching a hang 4x faster than the 2h --tick-timeout backstop.
const DefaultGatewayResponseTimeout = 30 * time.Minute

// envGatewayResponseTimeout is the SCHEDULER_* override for the per-turn
// gateway deadline (SCHED-GAP-117).
const envGatewayResponseTimeout = "SCHEDULER_GATEWAY_RESPONSE_TIMEOUT"

// gatewayResponseTimeoutFromEnv resolves the per-turn gateway POST deadline
// from the environment (SCHED-GAP-117). Unset → the 30m default; "0s" (or
// "0") → 0, the explicit DISABLE (per-turn deadline off, pre-117 behavior);
// any other unparseable or negative value → WARN + default (a garbage value
// must never insta-fail every spawn).
func gatewayResponseTimeoutFromEnv() time.Duration {
	v := os.Getenv(envGatewayResponseTimeout)
	if v == "" {
		return DefaultGatewayResponseTimeout
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		log.Printf("WARN: %s=%q unparseable — using default %v",
			envGatewayResponseTimeout, v, DefaultGatewayResponseTimeout)
		return DefaultGatewayResponseTimeout
	}
	if d < 0 {
		log.Printf("WARN: %s=%q negative — using default %v",
			envGatewayResponseTimeout, v, DefaultGatewayResponseTimeout)
		return DefaultGatewayResponseTimeout
	}
	return d // 0 = explicitly disabled
}

// SetGatewayResponseTimeout overrides the per-turn gateway POST deadline
// (SCHED-GAP-117). 0 DISABLES the per-turn deadline (the POST then runs on
// the tick deadline alone, pre-117 behavior); only negative values are
// ignored as nonsensical. The daemon wires --gateway-response-timeout here,
// tests shrink it.
func (s *Spawner) SetGatewayResponseTimeout(d time.Duration) {
	if d < 0 {
		return
	}
	s.gatewayResponseTimeout = d
}

// GatewayResponseTimeout returns the armed per-turn gateway POST deadline
// (SCHED-GAP-117); 0 when no deadline is armed.
func (s *Spawner) GatewayResponseTimeout() time.Duration {
	return s.gatewayResponseTimeout
}

// envGatewayTransientRetries (SCHED-GAP-1681) is the env layer for the
// transient-retry count, mirroring envGatewayResponseTimeout's precedence:
// TOML [scheduler] gateway_transient_retries < this env var < the
// --gateway-transient-retries flag.
const envGatewayTransientRetries = "SCHEDULER_GATEWAY_TRANSIENT_RETRIES"

// gatewayTransientRetriesFromEnv resolves the library-level default for the
// transient-retry count: the env var when set (a negative value is rejected
// as nonsensical — the default stands), else gatewayRetryDefaultMax (3, the
// pre-1681 hardcoded value).
func gatewayTransientRetriesFromEnv() int {
	if v := os.Getenv(envGatewayTransientRetries); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			log.Printf("WARN: %s=%q unparseable — using default %d",
				envGatewayTransientRetries, v, gatewayRetryDefaultMax)
			return gatewayRetryDefaultMax
		}
		if n < 0 {
			log.Printf("WARN: %s=%q negative — using default %d",
				envGatewayTransientRetries, v, gatewayRetryDefaultMax)
			return gatewayRetryDefaultMax
		}
		return n
	}
	return gatewayRetryDefaultMax
}

// SetGatewayTransientRetries arms the bounded transient-retry count for the
// GAP-080 loop (SCHED-GAP-1681). 0 DISABLES the retry loop (one attempt per
// POST — the pre-080 behavior, byte-for-byte); only negative values are
// ignored as nonsensical. The daemon wires --gateway-transient-retries here
// (after the env + TOML layers resolved it); tests shrink it so a retry
// scenario costs real POSTs without waiting out the full default count.
func (s *Spawner) SetGatewayTransientRetries(n int) {
	if n < 0 {
		return
	}
	s.gatewayTransientRetries = n
}

// GatewayTransientRetries returns the armed transient-retry count
// (SCHED-GAP-1681); surfaced by /api/v1/status so the knob's ARMED value is
// introspectable like its GAP-117 sibling.
func (s *Spawner) GatewayTransientRetries() int {
	return s.gatewayTransientRetries
}

// routerFromEnv wires the task router from SCHEDULER_ROUTER_CMD
// (TASK-ROUTER-001). The variable is a full shell command line
// (e.g. "/home/kara/.hermes/venvs/board/bin/python3
// /home/kara/.hermes/scripts/router_spawn.py"); it is split on spaces so
// binary + flags stay overridable, and the project + --format json are
// appended at resolve time. Unset/empty = router disabled (fail-open
// default). A command that would not survive the split (e.g. an
// argument containing a space) is treated as disabled rather than
// mis-executed.
func routerFromEnv() *RouterClient {
	cmd := os.Getenv("SCHEDULER_ROUTER_CMD")
	if cmd == "" {
		return nil
	}
	parts := strings.Fields(cmd)
	if len(parts) == 0 {
		return nil
	}
	return NewRouterClient(parts, 0)
}

// noteSpawnFailure increments the project's consecutive spawn-failure counter,
// which drives the exponential selection backoff (S-GAP-001). Best-effort:
// a DB error here must never mask the real spawn error.
func (s *Spawner) noteSpawnFailure(project string) {
	if _, err := s.db.Exec(
		`UPDATE projects SET consecutive_failures = consecutive_failures + 1 WHERE name = ?`,
		project); err != nil {
		log.Printf("WARN: consecutive_failures increment for %s: %v", project, err)
	}
}

// noteSpawnFailureClassed is noteSpawnFailure with the SCHED-GAP-143 rule
// applied: a TRANSPORT-CLASS failure (the gateway refused or was unreachable
// — harnessFailure/failureReasonClass) must leave consecutive_failures
// untouched. Measured twice: on 2026-09-17 all 45 failed ticks in the day were
// 503 "Gateway is draining" refusals from two gateway restarts, and the
// counter bump is what previously let that class feed the per-project
// auto-disable breaker (SCHED-GAP-134). The tick itself is still recorded as
// failed with its transport-class marker — the drop is visible, it just never
// counts against the lane. Keep the counter honest in the other direction:
// every non-transport failure still increments (S-GAP-001 backoff).
//
// GAP-133 safety: the tasks-mode hot loop this could re-open is bounded by the
// pacing floor (tasks_pacing.go: 60s + jitter after ANY terminal tick), and a
// nil/unreachable gateway is caught earlier by evaluate()'s liveness ping,
// which pauses spawns instead of failing them per project.
func (s *Spawner) noteSpawnFailureClassed(project, errText string) {
	if class := failureReasonClass(errText); class != "" {
		log.Printf("SPAWN: %s transport-class failure (%s) — consecutive_failures left untouched", project, class)
		return
	}
	s.noteSpawnFailure(project)
}

// noteTransientGatewayDeferral records a transient gateway blip against the
// process-wide gateway-health gate (SCHED-GAP-203).
//
// WHY THE GATE, AND WHY A METHOD. The deferrals_total counter the gate owns
// (gateway_health_gate.go) is the number an operator already reads on
// /api/v1/status to answer "how much work did the gateway stop". Before this
// row, that counter only moved on the PRE-SPAWN admission path (SCHED-GAP-170)
// — deferrals_total=0 over 32h while 9 ticks failed on gateway blips, because
// a blip landing INSIDE a spawn never reached the gate. Routing the mid-spawn
// case through the gate's counter is what makes the two deferral kinds one
// number instead of two half-truths (see NoteTransientGatewayDeferral's
// contract).
//
// The gate itself is PACKAGE state (gatewayHealth) — the gateway is one
// fleet-wide dependency, so the verdict and the counters live with the load
// gate's package-level threshold rather than on a Loop/Spawner field. That is
// also why there is no Spawner field and no constructor parameter to wire: a
// per-Spawner copy would be a second source of truth for a fleet-wide number.
// This method is the single named seam spawn.go calls, mirroring
// noteSpawnFailureClassed, so the deferral bookkeeping has exactly one owner.
func (s *Spawner) noteTransientGatewayDeferral(project, reason string) {
	gatewayHealth.NoteTransientGatewayDeferral(project, reason)
}

// GatewayAvailabilityEventComponent is the events.component value of every
// gateway-availability loss event (SCHED-GAP-1654). It is a stable query
// anchor: /api/v1/gateway-errors counts exactly these rows, and an operator
// can grep the events table (or the SSE stream, CTL-002) for the same token.
const GatewayAvailabilityEventComponent = "gateway_availability"

// GatewayAvailabilityEventType is the machine marker carried in the event
// details, mirroring the gateway_health_* / board_closure convention: the
// class is queryable with json_extract(details,'$.event_type') without
// matching on message prose.
const GatewayAvailabilityEventType = "gateway_error"

// noteGatewayAvailabilityError records ONE tick lost (or deferred) to gateway
// unavailability, classified by ClassifyGatewayError (SCHED-GAP-1654).
//
// THE DEFECT THIS SERVES. During the 2026-09-27 03:00 incident
// (SCHED-GAP-1644) the gateway logged nothing for two hours and the scheduler
// could not say how many ticks had been lost to gateway unavailability as
// opposed to any other failure: every class — 503 drain, 429 rate limit, and
// a refused dial — reached the events table either as the generic
// "gateway spawn dropped" HIGH event, or, for the refused-dial blip, as a
// deferral that is not a failure at all. The three classes are different
// operational problems (restart/drain vs provider pacing vs dead listener)
// with different operator responses, so they must be countable apart.
//
// Placement contract: called ONLY from the no-exec-fallback terminal site in
// Spawn() — i.e. when the tick is genuinely not run (dropped on 503/429,
// deferred on a refused dial). A tick rescued by exec fallback, an auth
// rejection (GAP-035), a per-turn stall, and our own tick deadline each have
// their own classification and are never counted here, so the endpoint's
// numbers cannot be inflated by failures that were not gateway availability.
//
// Best-effort observability, exactly like recordGatewayDrop: an unwired
// EventLogger (tests, exec-only hosts) logs the line and emits nothing, and a
// failed event write is logged by EventLogger.Emit, never propagated — the
// spawn path's outcome must not depend on an audit write.
func (s *Spawner) noteGatewayAvailabilityError(project, tickID string, gwErr error) {
	class := ClassifyGatewayError(gwErr)
	if class == "" {
		return
	}
	at := s.clock().Now().UTC().Format(time.RFC3339)
	log.Printf("GATEWAY-UNAVAILABLE: %s tick=%s class=%s at=%s — tick not run (gateway availability): %v",
		project, tickID, class, at, gwErr)
	if s.events == nil {
		return
	}
	s.events.Emit(context.Background(), SeverityHigh, GatewayAvailabilityEventComponent,
		"gateway unavailable: "+class,
		map[string]any{
			// event_type is the machine marker; timestamp is written into the
			// payload as well as the row's created_at so a consumer that only
			// reads details (or a forwarded copy of the row) still has WHEN.
			"event_type":  GatewayAvailabilityEventType,
			"error_class": class,
			"project":     project,
			"tick_id":     tickID,
			"error":       gwErr.Error(),
			"timestamp":   at,
		})
}

// transientGatewayDeferral books a transient gateway blip as a DEFERRAL
// instead of a lane failure (SCHED-GAP-203), returning the non-completed tick
// whose Wait() yields TickDeferred.
//
// CALLED FROM exactly one place: Spawn()'s no-exec-fallback drop, when
// gatewayTransientBlip(gwErr) holds. That is the only site where a transient
// gateway error still exists as an error AND is the terminal outcome of the
// spawn — the two live shapes the row measured both ended here:
//
//	"gateway unreachable and exec fallback disabled: gateway transient error:
//	 sse stream ended without a terminal event"   (mid-run SSE drop)
//	"gateway unreachable and exec fallback disabled: gateway POST: Post
//	 \"http://127.0.0.1:8642/v1/responses\": dial tcp …: connect: connection
//	 refused"                                    (failed connect)
//
// (The refused connect is NOT wrapped in ErrGatewayTransient — it is a
// *url.Error classified transient only by IsTransientGatewayErr. A predicate on
// the sentinel alone would have "fixed" 4 of the 9 measured ticks and left 5
// failing; see gatewayTransientBlip.)
//
// WHAT THIS DELIBERATELY DOES NOT DO:
//
//   - It does not call noteSpawnFailureClassed / noteSpawnFailure: a deferral
//     must not touch consecutive_failures (a gateway blip is not a lane fault,
//     and that counter feeds the GAP-133 backoff gate).
//   - It does not call recordGatewayDrop (GAP-050): that counter's contract is
//     "consecutive DROPS of tick work", and its >=2 alert exists to catch a
//     fleet-wide sync death. A blip that is now booked as a deferral is not a
//     drop, and counting it would re-introduce the same false alarm the
//     SCHED-GAP-134/143 work removed.
//   - It does not swallow auth rejections: ErrGatewayKeyRejected is checked
//     BEFORE this path at the call site and stays terminal (GAP-035).
//
// Git work is pre-counted exactly like the SCHED-GAP-119 stall path: an SSE
// stream that died mid-run may have aborted a turn that already committed, and
// a deferred row that reported commits=0 for real commits would repeat the
// zero-accounted silent loss that row fixed.
func (s *Spawner) transientGatewayDeferral(project PackedProject, tickID string, gwErr error, reqStart time.Time,
	model, provider string, rate routerRate) *SpawnedTick {
	// DOGFOOD-038: this function OWNS the DEFERRED announcement for a
	// genuine transient gateway error (the "gateway transient blip" /
	// "gateway rate limited" wording below). Callers that announce their
	// own cause — the nil-client path's "no gateway client and exec
	// fallback disabled" line — must book through
	// bookGatewayTransportDeferral instead, so a deferred tick produces
	// exactly ONE DEFERRED line naming ITS cause, never a second,
	// misattributed "transient blip" line.
	if ClassifyGatewayError(gwErr) == GatewayErrClassRateLimited429 {
		log.Printf("DEFERRED: %s tick=%s gateway rate limited — deferring (NOT a lane failure): %v",
			project.Name, tickID, gwErr)
	} else {
		log.Printf("DEFERRED: %s tick=%s gateway transient blip — deferring (NOT a lane failure): %v",
			project.Name, tickID, gwErr)
	}
	return s.bookGatewayTransportDeferral(project, tickID, gwErr, reqStart, model, provider, rate)
}

// measureProjectWindow (SCHED-GAP-17029) is the spawn path's commit/file
// measurement for one tick window, resolved through the SAME seam every other
// settlement path uses (resolveWorkdirOrDefault → resolveMeasureWorkdir): the
// registered workdir when it IS a git checkout, else the local: checkout that
// repo_url names.
//
// Why it exists. Stand-in workdirs are deliberately NOT git roots on this
// fleet — a lane's workspace is a plain directory under ~/.hermes/stand-in/
// while its product (commits the gateway session makes and pushes) lands in
// the checkout repo_url names. Measuring project.Workdir blind returned (0,0)
// from every terminal site in this file, and a pre-counted (0,0) is exactly
// what lifecycle.Complete TRUSTS: it only falls back to
// measureTerminalWindowForTick when the outcome carries no count at all, and
// deferred rows are never re-measured. So a real commit-and-push turn booked as
// no work — the
// SCHED-GAP-17044 defect on the completed path, here on the deferral,
// tick-deadline, poll-loop, session-silence, builder-guard and stall paths.
//
// Contract:
//   - a git workdir measures exactly as countGitChanges(project.Workdir, …)
//     did before this seam existed — same call, same window;
//   - a non-git workdir whose repo_url resolves to a git checkout measures
//     THAT checkout (the lane's real product);
//   - nothing resolvable (no projects row, remote-scheme repo_url, missing or
//     non-git local: path) falls back to the registered workdir, where
//     countGitChanges keeps its documented (0,0) for a non-git dir. The count
//     stays an honest "nothing measurable here", never a fabricated commit;
//     lifecycle's -1/-1 unmeasured sentinel remains reachable exactly as
//     before.
//
// Measurement only: nothing in this helper decides dispatch, exec, or the
// outcome class — it feeds the same gwFailCommits/gwFailFiles payload the
// call sites always carried.
func (s *Spawner) measureProjectWindow(project PackedProject, start, end time.Time) (commits, files int) {
	var db *sql.DB
	if s != nil {
		db = s.db
	}
	return countGitChanges(resolveWorkdirOrDefault(db, project.Name, project.Workdir), start, end)
}

// measureProjectWindowForTick is the tick-aware spawn-path measurement: the
// session-reported repo wins (SCHED-GAP-17037), with the existing
// workdir/repo_url resolution retained as the fallback. An unresolvable repo
// is unmeasurable (-1/-1) — the same sentinel rule the other terminal sites
// carry — rather than a shell-out into a stand-in directory.
func (s *Spawner) measureProjectWindowForTick(project PackedProject, tickID string, start, end time.Time) (commits, files int) {
	var db *sql.DB
	if s != nil {
		db = s.db
	}
	res := resolveTickRepo(db, project.Name, tickID, project.Workdir)
	if !res.ok() {
		log.Printf("WARN: %s tick=%s spawn window unmeasurable — %s — stamping -1/-1 (SCHED-GAP-17037)",
			project.Name, tickID, res.Detail)
		return -1, -1
	}
	c, f, err := countGitChangesErr(res.Dir, start, end)
	if err != nil {
		log.Printf("WARN: %s tick=%s spawn window measurement failed in %s repo %s — stamping -1/-1: %v",
			project.Name, tickID, res.Source, res.Dir, err)
		return -1, -1
	}
	return c, f
}

// measureExecGitDelta (SCHED-GAP-17034 ARM1) is the exec completion path's
// git-work measurement in Wait(): it resolves the repo the tick's lane actually
// commits to through the SAME tick-aware seam the SCHED-GAP-17045 push site
// uses (resolveWorkdirForTickOrDefault → resolveTickRepo: the session-reported
// repo, then the registered workdir when it IS a git checkout, then the
// repo_url local: checkout) and measures THERE, instead of the spawn dir
// (st.cmd.Dir) blind.
//
// Why: a stand-in workdir measured blind misses the lane's product entirely.
// The fleet's stand-in lanes are deliberately non-git — their commits land in
// the checkout repo_url names — so the observer read a directory that can
// never hold them; and a scratch dir that DOES carry a git baseline but no
// in-window commits books an honest-looking (0,0) while the tick's commits
// land in the target (SpecLang-docs ticks closed dry_run commits=0 over six
// in-window target commits, 2026-11-20 evidence).
//
// Two measurement shapes, keyed on whether resolution moved the target:
//
//   - measureDir == spawnDir: the legacy full-fidelity path. The spawn-time
//     baseline (SCHED-GAP-1652: baseline and delta MUST share a repo) and
//     gitWorkDelta's ancestry + all-refs window sweep are valid there —
//     unchanged behavior, including the error (→ -1/-1 sentinel) for a
//     missing baseline.
//   - measureDir != spawnDir (a session-reported repo, or a repo_url checkout
//     the registered stand-in names): the spawn baseline belongs to another
//     repo, so the ancestry leg would compare unrelated histories. The bounded
//     tick window is swept in the resolved repo instead (countGitChangesErr —
//     the SCHED-GAP-17044 gateway-window mechanism), anchoring at gitWindowStart
//     when the baseline captured one and at st.Started otherwise.
//
// A non-nil error means the numbers must NOT be read as "the tick did
// nothing": the caller stamps the -1/-1 unmeasured sentinel (SCHED-GAP-1652),
// never a fabricated zero. windowEnd is the completion moment Wait resolved
// from its own clock (the exec path has no st.completeAt).
func (st *SpawnedTick) measureExecGitDelta(windowEnd time.Time) (commits, files int, err error) {
	spawnDir := st.cmd.Dir
	measureDir := resolveWorkdirForTickOrDefault(st.spawnerDB(), st.Project, st.TickID, spawnDir)
	if measureDir == spawnDir {
		if st.preCommits < 0 {
			return 0, 0, fmt.Errorf("no usable baseline (preCommits=%d, cmdDir=%q)", st.preCommits, spawnDir)
		}
		// SCHED-GAP-1659: pass the spawn-anchored window so the all-refs
		// sweep counts commits that landed on worker branches/worktrees
		// the checked-out HEAD cannot see.
		return gitWorkDelta(spawnDir, st.preHead, st.preCommits, st.gitWindowStart)
	}
	// Resolution overrode the spawn dir: the ancestry baseline belongs to
	// another repo, so only the bounded window is measured there.
	windowStart := st.gitWindowStart
	if windowStart.IsZero() {
		windowStart = st.Started
	}
	c, f, err := countGitChangesErr(measureDir, windowStart, windowEnd)
	if err != nil {
		return 0, 0, fmt.Errorf("window measurement failed in resolved repo %s: %w", measureDir, err)
	}
	return c, f, nil
}

// bookGatewayTransportDeferral books a SCHED-GAP-203 transport deferral
// WITHOUT a log announcement: the caller emits its own DEFERRED line naming
// the actual cause. It carries transientGatewayDeferral's full booking
// contract (pre-counted git work, noteTransientGatewayDeferral through the
// gate's deferrals_total counter, gwDeferred/gwDeferReason on the returned
// tick) and differs ONLY in that it stays silent — DOGFOOD-038: the
// nil-client deferral's log line must name the nil-client cause, not borrow
// the "transient blip" wording of a gateway the daemon never had.
func (s *Spawner) bookGatewayTransportDeferral(project PackedProject, tickID string, gwErr error, reqStart time.Time,
	model, provider string, rate routerRate) *SpawnedTick {
	commits, files := s.measureProjectWindowForTick(project, tickID, reqStart, s.clock().Now())
	reason := gwErr.Error()
	if ClassifyGatewayError(gwErr) == GatewayErrClassRateLimited429 {
		reason = "gateway_rate_limited: " + reason
	}
	s.noteTransientGatewayDeferral(project.Name, reason)
	return &SpawnedTick{
		TickID:      tickID,
		Project:     project.Name,
		SessionID:   tickID, // placeholder — a blip with no terminal event persisted no session
		Started:     reqStart,
		Deliver:     project.Deliver,
		DeliverMode: project.DeliverMode,
		spawner:     s,
		completed:   false,
		completeAt:  s.clock().Now(),
		gwDeferred:  true,
		// The gateway's own error text is carried through to ticks.error: the
		// deferral must be auditable, not silent (the row's acceptance asks
		// for "the gateway reason recorded").
		gwDeferReason: reason,
		model:         model,
		provider:      provider,
		rate:          rate,
		workdir:       project.Workdir,
		reqStart:      reqStart,
		Trigger:       "prompt",
		gwFailCounted: true,
		gwFailCommits: commits,
		gwFailFiles:   files,
	}
}

// tickDeadlineTimeout (SCHED-GAP-1684) books a tick whose OWN session deadline
// tore down the in-flight gateway POST as TickTimeout instead of a
// SCHED-GAP-203 deferral: the SSE reader reports that shape as
// ErrTickDeadlineExceeded (the stream "ended" because WE cancelled it), and
// booking it deferred charged the gateway for our wall — 30 of 41 deferred
// ticks in the 2026-09-30 sample died at exactly 120/180 min while outcome
// `timeout` was used only 9x in 7 days. The runaway foreman a 2-3h wall exists
// to catch becomes visible in the status vocabulary the ledger already has
// ("no timeout backoff" keeps governing: the cooldown chain is untouched).
//
// Mirrors transientGatewayDeferral's contract everywhere the deferral is
// load-bearing, except the terminal class:
//   - git work is pre-counted at the classification site (a turn that ran
//     for hours may have committed before the wall hit);
//   - no noteSpawnFailure / recordGatewayDrop (Wait()'s timeout branch
//     neither resets nor increments consecutive_failures — lifecycle.go);
//   - the deferral counter does NOT move (this is not a blip).
//
// gwFailErr carries "tick-timeout wall <effectiveTimeout>: <gateway error>" —
// the row's acceptance asks for the wall in the reason. lifecycle.Complete
// stamps failure_reason=gateway_transport via failureReasonClass (the
// deadline fired inside a gateway POST), and the status/outcome columns carry
// timeout/timeout through TickTimeout.Outcome().
//
// SCHED-GAP-1707: the row is PARTIAL — telemetry_partial=1 named
// tick_deadline, carrying whatever usage the turn's SSE trace observed before
// the wall (the trace's folded token probe; zero when the turn never
// streamed). Cost derives from the same observed tokens through the tick's
// own price rate, never a fabricated estimate. The wave-commits
// pre-count (gwFailCommits/gwFailFiles) keeps its SCHED-GAP-119 rule.
func (s *Spawner) tickDeadlineTimeout(project PackedProject, tickID string, gwErr error, reqStart time.Time,
	wall time.Duration, model, provider string, rate routerRate, postTrace *GatewayPOSTTrace) *SpawnedTick {
	commits, files := s.measureProjectWindowForTick(project, tickID, reqStart, s.clock().Now())
	// SCHED-GAP-16941: a 3h wall only says "the budget ran out"; it cannot say
	// WHICH phase consumed it. This booking happens inside the gateway POST, so
	// the phase is gateway_call — name it, its elapsed time, and the related
	// row (SCHED-GAP-16939) that owns gateway-call cost. Appended after the
	// existing wall text so current greps keep matching.
	reason := fmt.Sprintf("tick-timeout wall %s: %v [phase=gateway_call phase_elapsed=%s related=SCHED-GAP-16939]",
		wall, gwErr, s.clock().Now().Sub(reqStart).Round(time.Second))
	log.Printf("TIMEOUT: %s tick=%s session deadline expired during gateway POST — booking timeout (NOT a gateway blip): %v",
		project.Name, tickID, gwErr)
	// SCHED-GAP-1707 deliverable 1: capture the partial telemetry NOW, at
	// the kill site — the SSE trace's folded usage is whatever the turn
	// streamed before the deadline tore the POST down.
	tin, tout := 0, 0
	if postTrace != nil {
		tin, tout = postTrace.TokensIn, postTrace.TokensOut
	}
	partial := markPartialTelemetry(TelemetryPartialTickDeadline, tin, tout, computeCostUSD(provider, model, rate, tin, tout))
	return &SpawnedTick{
		TickID:        tickID,
		Project:       project.Name,
		SessionID:     tickID, // placeholder — no terminal event, no gateway session persisted
		Started:       reqStart,
		Deliver:       project.Deliver,
		DeliverMode:   project.DeliverMode,
		spawner:       s,
		completed:     false,
		completeAt:    s.clock().Now(),
		gwFailErr:     reason,
		gwTickTimeout: true,
		gwPartial:     partial,
		model:         model,
		provider:      provider,
		rate:          rate,
		workdir:       project.Workdir,
		reqStart:      reqStart,
		Trigger:       "prompt",
		gwFailCounted: true,
		gwFailCommits: commits,
		gwFailFiles:   files,
	}
}

// recordCircuitFailure opens (or extends) the circuit for the pair that
// just failed, via router_circuit.py record-failure (TASK-ROUTER-002). The
// breaker cooldown (5m → double per consecutive failure → 1h cap) becomes
// the cross-tick backoff: router_spawn.py excludes the pair from chain
// heads while open_until is in the future. Fire-and-forget: a missing or
// broken circuit script only logs a WARN — it must NEVER fail or stall a
// spawn. Empty pairs (custom-command spawns) are skipped.
func (s *Spawner) recordCircuitFailure(provider, model, reason string) {
	if s.circuit == nil || !s.circuit.Enabled() {
		return
	}
	if provider == "" || model == "" {
		return
	}
	s.circuit.RecordFailure(context.Background(), provider, model, reason)
}

// LadderEmptyEventType is the events.details machine marker of every
// SCHED-GAP-17091 ladder-empty diagnostic, mirroring the gateway_error /
// board_closure convention: queryable with
// json_extract(details,'$.event_type') without matching on message prose.
const LadderEmptyEventType = "ladder_empty"

// noteLadderEmptyRefusal is the SCHED-GAP-17091 diagnostic for a gateway
// response that is a ROUTING/gateway-internal outcome — a no-hops empty-ladder
// 503, a drain, an OOM-kill mass-failure — that the guarded record path
// therefore REFUSES to turn into circuit pairs. The 2026-11-30 storm opened
// 102 pairs / 139 failed ticks invisibly: the circuit state file blackened
// without any per-event signal. Both write sites (the terminal gateway-error
// path and the failed-session path) emit exactly ONE structured log line plus
// ONE HIGH event here — naming tick id, project, provider, model and the
// refusal body — and NEVER a circuit write. Best-effort observability, same
// contract as noteGatewayAvailabilityError: a nil EventLogger (tests,
// exec-only hosts) logs the line and emits nothing, and a failed event write
// is logged by EventLogger.Emit, never propagated.
func (s *Spawner) noteLadderEmptyRefusal(project, tickID, provider, model, refusalBody string) {
	log.Printf("LADDER-EMPTY: %s tick=%s provider=%q model=%q — gateway routing/gateway-internal refusal is NOT provider-health evidence; ZERO circuit pairs opened: %s",
		project, tickID, provider, model, refusalBody)
	if s.events == nil {
		return
	}
	s.events.Emit(context.Background(), SeverityHigh, "spawn",
		"ladder-empty: gateway refused the pair (routing outcome) — no circuit pair opened",
		map[string]any{
			"event_type": LadderEmptyEventType,
			"project":    project,
			"tick_id":    tickID,
			"provider":   provider,
			"model":      model,
			"reason":     refusalBody,
		})
}

// recordCircuitSuccess closes the circuit for the pair that just succeeded,
// via router_circuit.py record-success (TASK-ROUTER-002). No-op for pairs
// without recorded failures. Fire-and-forget, same fail-open contract as
// recordCircuitFailure. Empty pairs (custom-command spawns) are skipped.
func (s *Spawner) recordCircuitSuccess(provider, model string) {
	if s.circuit == nil || !s.circuit.Enabled() {
		return
	}
	if provider == "" || model == "" {
		return
	}
	s.circuit.RecordSuccess(context.Background(), provider, model)
}

// gatewayKeyRejected is the terminal classification path for GAP-035: a
// gateway 401/403 on either the pre-dispatch probe or SendResponse. It
// (1) logs a distinct GATEWAY KEY REJECTED line, (2) bumps the selection
// backoff so the broken project is not re-picked into a retry flood, and
// (3) emits an immediate HIGH event so a key regression is visible in the
// events table/dashboard instead of vanishing into thousands of generic
// failed ticks. The returned error wraps ErrGatewayKeyRejected so callers
// can classify it with errors.Is.
func (s *Spawner) gatewayKeyRejected(project, tickID string, err error) error {
	log.Printf("GATEWAY KEY REJECTED: %s tick=%s error=%v — failing fast, no dispatch, no exec fallback", project, tickID, err)
	s.noteSpawnFailure(project)
	if s.events != nil {
		s.events.Emit(context.Background(), SeverityHigh, "spawn", "gateway key rejected", map[string]any{
			"project": project,
			"tick_id": tickID,
			"error":   err.Error(),
		})
	}
	return fmt.Errorf("gateway key rejected for %s: %w", project, err)
}

// recordGatewayDrop records a gateway-caused tick drop (GAP-050): emits the
// per-drop HIGH spawn event — component 'spawn', details carrying project,
// tick_id and the gateway error text — and advances the per-project
// consecutive-drop counter, alerting at exactly 2 consecutive drops. A
// dropped tick yields EXACTLY one HIGH spawn event with its project+tick_id
// (the alert deliberately carries no tick_id so the per-drop count stays 1).
// Auth rejections NEVER reach this path — they stay terminal on GAP-035's
// gatewayKeyRejected and do not increment the counter.
func (s *Spawner) recordGatewayDrop(project, tickID string, dropErr error) {
	if s.events != nil {
		s.events.Emit(context.Background(), SeverityHigh, "spawn", "gateway spawn dropped", map[string]any{
			"project": project,
			"tick_id": tickID,
			"error":   dropErr.Error(),
		})
	}
	s.bumpConsecutiveDrops(project, dropErr)
}

// bumpConsecutiveDrops advances the per-project consecutive gateway-drop
// counter and fires the >=2-consecutive-drop alert on the transition to
// exactly 2 (GAP-050). The alert is a distinct HIGH spawn event naming the
// project and the drop count; it never re-fires per tick beyond the
// threshold until a successful spawn resets the counter. The per-drop HIGH
// event is the CALLER's job — paths that already emit their own drop event
// (the GAP-048 nil-gateway path) call this directly so a dropped tick still
// yields exactly one HIGH spawn event carrying its project + tick_id.
func (s *Spawner) bumpConsecutiveDrops(project string, dropErr error) {
	s.mu.Lock()
	if s.consecutiveGatewayDrops == nil {
		s.consecutiveGatewayDrops = make(map[string]int)
	}
	s.consecutiveGatewayDrops[project]++
	count := s.consecutiveGatewayDrops[project]
	s.mu.Unlock()
	if s.events != nil && count == 2 {
		s.events.Emit(context.Background(), SeverityHigh, "spawn",
			fmt.Sprintf("gateway consecutive spawn drops: %s dropped %d ticks in a row", project, count),
			map[string]any{
				"project": project,
				"count":   count,
				"error":   dropErr.Error(),
			})
	}
}

// resetGatewayDrops clears the per-project consecutive gateway-drop counter
// after a successful spawn (GAP-050). No-op for projects without a counter.
func (s *Spawner) resetGatewayDrops(project string) {
	s.mu.Lock()
	delete(s.consecutiveGatewayDrops, project)
	s.mu.Unlock()
}

// SetForemanHome overrides the default HERMES_HOME for foreman sessions.
func (s *Spawner) SetForemanHome(path string) {
	s.foremanHome = path
}

// RunningSet returns the set of project names that currently have a spawned
// process (in-memory). This is more accurate than the DB query because spawns
// haven't been committed to the DB yet when the packer queries.
func (s *Spawner) RunningSet() map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	set := make(map[string]bool, len(s.active))
	for tickID := range s.active {
		// Extract project name from tick ID: "project-YYYY-MM-DD-HH-MM-SS"
		idx := strings.LastIndex(tickID, "-202")
		if idx > 0 {
			set[tickID[:idx]] = true
		}
	}
	return set
}

// SetGatewayClient configures the HTTP API client. If set, Spawn() prefers
// HTTP over process spawning. Pass nil to disable and fall back to exec.Command.
func (s *Spawner) SetGatewayClient(client *GatewayClient) {
	s.gateway = client
	// SCHED-GAP-1712: capture the daemon's own endpoint as the GLOBAL tier of
	// the resolution. A nil client clears both (exec-fallback shape).
	if client == nil {
		s.gatewayURL, s.gatewayKey = "", ""
		return
	}
	s.gatewayURL, s.gatewayKey = client.baseURL, client.apiKey
}

// RegisterTickSessionContext arms the SCHED-GAP-1674 cancel registry for one
// running gateway tick: the session context whose cancellation aborts the
// in-flight /v1/responses POST (the same handle the session deadline and the
// per-turn deadline cancel through). Called from Spawn() right after the
// session ctx is created; the entry is removed by UnregisterTickSessionContext
// on every return path, so the map only ever holds LIVE sessions.
func (s *Spawner) RegisterTickSessionContext(tickID string, cancel context.CancelFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tickSessionCancels == nil {
		s.tickSessionCancels = make(map[string]context.CancelFunc)
	}
	s.tickSessionCancels[tickID] = cancel
}

// UnregisterTickSessionContext drops the registry entry for a finished tick.
// No-op when the tick never registered (exec spawns, already-aborted ticks).
func (s *Spawner) UnregisterTickSessionContext(tickID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tickSessionCancels, tickID)
}

// CancelTickSession cancels the session context of a RUNNING gateway tick
// (SCHED-GAP-1674). This is the abort mechanism the builder no-artifact
// guard uses — the same cancellation the session deadline fires, so the
// in-flight POST aborts and the spawn path's existing completion handling
// (the gwFailErr branch keyed on the guard outcome) closes the row. Returns
// false when the tick has no live registered session (exec tick, already
// finished, or not spawned by this process) — the caller records that in the
// guard event rather than treating it as an error.
func (s *Spawner) CancelTickSession(tickID string) bool {
	// Mark the tick guard-aborted BEFORE cancelling, so the spawn path
	// classifies the resulting POST error as the guard's abort (never a
	// transport drop, never an exec fallback) the moment it observes it.
	// Marker + lookup + unregister happen under one lock hold; the cancel
	// itself fires after the lock is released (the spawn goroutine does not
	// take s.mu on its abort path, but a cancel must never run under the
	// spawner's lock — it synchronously unwinds the session).
	s.mu.Lock()
	cancel, ok := s.tickSessionCancels[tickID]
	if ok {
		delete(s.tickSessionCancels, tickID)
		if s.guardAbortedTicks == nil {
			s.guardAbortedTicks = make(map[string]bool)
		}
		s.guardAbortedTicks[tickID] = true
	}
	s.mu.Unlock()
	if !ok {
		return false
	}
	cancel()
	return true
}

// guardAborted reports (and clears) whether the builder no-artifact guard
// cancelled this tick's session. The spawn path consumes the flag exactly
// once — the first observation of the aborted POST — so the marker cannot
// leak into a later retry of the same tick id.
func (s *Spawner) guardAborted(tickID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.guardAbortedTicks[tickID]
	delete(s.guardAbortedTicks, tickID)
	return v
}

// SetNoExecFallback disables the exec.Command fallback when gateway spawns fail.
func (s *Spawner) SetNoExecFallback(v bool) {
	s.noExecFallback = v
}

// SetTickPushDisabled (SCHED-GAP-1594) turns the per-tick git push at tick
// exit (tick_push.go) on or off. Default is off — disabled=false keeps the
// SCHED-GAP-1694 push-at-exit behavior byte-identical. When disabled=true a
// completed tick only updates the web dashboard (tick rows, /api/v1/status,
// /health), no `git push` runs, and the fleet-strand-push cron is the only
// remaining pusher. Reads happen on the Wait() completion path without a
// lock; the daemon sets this once at boot before any tick can complete.
func (s *Spawner) SetTickPushDisabled(v bool) {
	s.tickPushDisabled = v
}

// TickPushDisabled reports whether the per-tick git push is disabled
// (SCHED-GAP-1594). Consumed by the API status block and the dashboard's
// live/pushed indicator.
func (s *Spawner) TickPushDisabled() bool {
	return s.tickPushDisabled
}

// SetEventLogger wires an optional EventLogger for HIGH events on terminal
// gateway-key rejections (GAP-035). Nil (the default) disables emission.
func (s *Spawner) SetEventLogger(el *EventLogger) {
	s.events = el
}

// SetPendingCounter overrides the pending-task counter used for idle-tick
// routing (SCHED-GAP-065). Pass nil to force the work chain for every spawn.
func (s *Spawner) SetPendingCounter(c *PendingTaskCounter) {
	s.pendingCounter = c
}

// SetRouterClient installs the task router (TASK-ROUTER-001). Pass nil to
// disable — spawns then resolve exactly as before the router (fail-open).
// Tests inject fake router scripts here; the daemon wires the real router
// from SCHEDULER_ROUTER_CMD in NewSpawner.
func (s *Spawner) SetRouterClient(rc *RouterClient) {
	s.router = rc
}

// SetCircuitClient installs the circuit-breaker recorder (TASK-ROUTER-002).
// Pass nil to disable — spawns then behave exactly as before the breaker
// (fail-open; the circuit script is a side effect, never a gate). Tests
// inject fake circuit scripts here; the daemon wires the real script from
// SCHEDULER_CIRCUIT_CMD in NewSpawner.
func (s *Spawner) SetCircuitClient(cc *CircuitClient) {
	s.circuit = cc
}

// gatewayKeyProbeTimeout bounds the pre-dispatch per-project key validation
// (GAP-035). The probe is a cheap GET /health — it must never add meaningful
// latency to a spawn, and a slow probe must not stall the tick.
const gatewayKeyProbeTimeout = 5 * time.Second

// SCHED-GAP-080: bounded transient-gateway retry. gatewayRetryDefaultMax
// attempts is the number of retries AFTER the initial attempt (so a
// persistently-failing gateway sees 1 + N = 4 POSTs at the default). The
// SCHED-GAP-1681 knob (--gateway-transient-retries /
// scheduler.gateway_transient_retries / SCHEDULER_GATEWAY_TRANSIENT_RETRIES)
// replaces the hardcoded value: 0 disables the retry loop entirely
// (single-attempt behavior, pre-080), negative values are ignored as
// nonsensical. gatewayRetryBackoff
// returns the exponential backoff for retry attempt k: 500ms → 1s → 2s → 4s
// cap (≈3.5s worst-case added latency, far below the tick timeout). The tick
// context is the outer bound: a ctx cancel anywhere in the loop aborts
// immediately, so a persistently-5xx gateway still fails the tick instead of
// hanging it (SCHED-GAP-080 acceptance: bounded attempts, ctx-bounded).
const gatewayRetryDefaultMax = 3

// gatewayRetryBackoff returns the backoff duration for the given retry
// attempt (1-based), capped at 4s. When the failed attempt carried a
// server-side pacing hint (SCHED-GAP-136: the gateway's drain 503 sends
// "Retry-After: 1"), that hint acts as a FLOOR — we never sleep LESS than
// the server asked, and exponential growth continues from there.
func gatewayRetryBackoff(attempt int) time.Duration {
	d := 500 * time.Millisecond << (attempt - 1)
	if d > 4*time.Second {
		return 4 * time.Second
	}
	return d
}

// gatewayRetrySleep is the wall-clock wait before retry attempt `attempt`
// after `err`: max(exponential backoff, server Retry-After hint).
// ctx-bounded by the caller's select.
func gatewayRetrySleep(err error, attempt int) time.Duration {
	d := gatewayRetryBackoff(attempt)
	var gse *GatewayStatusError
	if errors.As(err, &gse) && gse.RetryAfter > d {
		return gse.RetryAfter
	}
	return d
}

// GatewayAvailable returns true if the gateway client is configured and reachable.
func (s *Spawner) GatewayAvailable() bool {
	if s.gateway == nil {
		return false
	}
	return s.gateway.Ping(context.Background()) == nil
}

// SpawnMethodCounts returns HTTP and exec spawn counts since last restart.
func (s *Spawner) SpawnMethodCounts() (httpCount, execCount int64) {
	return atomic.LoadInt64(&s.spawnCountHTTP), atomic.LoadInt64(&s.spawnCountExec)
}

// GatewayErrorCount returns the number of transient gateway spawn failures
// since last restart (SCHED-GAP-080). Auth rejections are never counted.
func (s *Spawner) GatewayErrorCount() int64 {
	return atomic.LoadInt64(&s.spawnGatewayErrors)
}

// ActiveCount returns the number of currently running spawns.
func (s *Spawner) ActiveCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.active)
}

// startHeartbeat launches a goroutine that refreshes the tick row's
// heartbeat_at every heartbeatInterval until the returned channel is closed.
// S-GAP-003: heartbeat_at is the liveness signal for pid=0 (gateway) ticks —
// both zombie reapers treat a heartbeat older than gatewayZombieMaxAge as an
// orphaned tick. The goroutine never outlives its request/process: callers
// close the stop channel as soon as the spawn returns. A DB error is logged
// and the goroutine keeps beating (a transient error must not kill liveness).
func (s *Spawner) startHeartbeat(tickID string) chan<- struct{} {
	stop := make(chan struct{})
	go func() {
		ticker := s.clock().NewTicker(s.heartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
			}
			// A stop that raced with this tick wins — never write after the
			// spawn returned. At most one in-flight write can land after
			// close, and the next loop iteration exits immediately.
			select {
			case <-stop:
				return
			default:
			}
			if _, err := s.db.Exec(`UPDATE ticks SET heartbeat_at = ? WHERE id = ?`,
				s.clock().Now().Format(time.RFC3339), tickID); err != nil {
				log.Printf("WARN: heartbeat refresh for tick %s: %v", tickID, err)
			}
		}
	}()
	return stop
}

// WorkerDefaults returns a prompt suffix with the project's preferred worker
// model and provider. Empty string when neither is configured. Includes
// fallback instructions so the foreman can switch models freely.
func WorkerDefaults(project PackedProject) string {
	if project.WorkerModel == "" && project.WorkerProvider == "" {
		return ""
	}
	m := project.WorkerModel
	p := project.WorkerProvider
	if m == "" {
		m = "(no default)"
	}
	if p == "" {
		p = "(no default)"
	}
	return fmt.Sprintf(
		"Worker model/provider (AUTHORITATIVE, do not change): use model %s with provider %s. "+
			"The board's model column is an advisory routing suggestion only; the configured worker_model here takes precedence and MUST be used for every worker you dispatch. "+
			"Only switch models if this one errors with an actual unavailable/rate-limited failure — do not second-guess based on the board's recommendation. ",
		m, p,
	)
}

// builtinForemanPrompt is the fallback foreman instruction body used when a
// project's namespace has no default_prompt configured. It is the historical
// hardcoded scheduler prompt with the dynamic bits (workdir, worker
// model/provider) removed — those are always appended by buildForemanPrompt.
// Bane 2026-08-27: the prompt is now DATA — namespaces carry a
// default_prompt in fleet.toml ([[namespaces]]), and projects can append
// their own prompt or replace the default entirely (prompt_mode="replace").
const builtinForemanPrompt = "" +
	"Load skills coding-hermes-map and coding-hermes-foreman at start. " +
	"Use the map to pull additional skills LAZILY as each phase needs them " +
	"(board read, worker dispatch, gitreins, debugging, etc.) — never preload the whole toolbox. " +
	"UNATTENDED EXECUTION (SCHED-GAP-226): This tick runs on an unattended surface (api_server/cron). " +
	"Load skill `unattended-session-execution` BEFORE any terminal work — it documents which command forms " +
	"(execute_code, python3 -c, heredocs, bash -lic) are approval-gated and will hang waiting for a user " +
	"who does not exist. Use write_file + bash /tmp/<script>.sh (background+pty) instead. " +
	"Read your own board with `python3 scripts/board_read.py --next 10`. The board lives in git: origin/main is canonical, the working copy is a cache that workers and sibling loops are allowed to dirty. A board behind origin/main means DO NOT TRUST THE LOCAL COPY — it never means DO NOT READ IT. board_read.py never refuses, falls back to the worktree only when no remote exists, and prints the source; name that source in your report. Then execute ONE foreman tick per the foreman skill. " +
	"SPECIFICATION LINK: this project's design authority is its handbook — read docs/handbook/OUTLINE.md (or docs/handbook/README.md when the outline is absent) before selecting a row. " +
	"UNBLOCK BEFORE YOU BLOCK: a dirty checkout is not automatically a block. Run `python3 scripts/ownership.py status` first. " +
	"held-by-live-worker means something is working: report STOOD DOWN with the owner pid and do NOT write a blocked receipt. " +
	"residue means nothing owns it: dispose it (publish anything whose sha256 exists nowhere else, delete only byte-identical duplicates, gitignore the producer's output) and then take your row. " +
	"unowned-changes means attribute it to a live session, then commit or revert. " +
	"Write a blocked receipt only when ownership is genuinely ambiguous AND the action is owner-only AND you can name the single command that would unblock it. See prompts/unblock.md. " +
	"A row that changes behaviour must name the chapter it changes (III.<module>.<submodule>, or a flow id F1-F16). " +
	"Where the chapter does not exist yet, writing it is part of the row, not a follow-up. " +
	"If the handbook and the code disagree, the code is right and the disagreement is a finding to file; never adopt the document over the code. " +
	"OFF-BY-ONE (pre-solve lab, localhost:8766): BEFORE debugging any error or designing a fix from scratch, discover a pre-verified answer via `curl -s -X POST http://localhost:8766/api/v1/problems/discover -H 'Content-Type: application/json' -d '{\"problem_class\":\"<class>\"}'` or grep the flat corpus data/answers/ (per the off-by-one skill). If you had to debug something non-trivial, submit it (`cadence: post-debug`) so future ticks hit a cached answer. " +
	"IMPORTANT — worker dispatch: You are the FOREMAN. You pick ONE board task, then dispatch a WORKER to implement it. " +
	"Do NOT implement complex tasks yourself. To dispatch a worker, run a BACKGROUND process via your terminal tool: " +
	"`hermes chat -q \"<task brief from the board, plus files-to-modify and acceptance criteria>\" -m <worker_model> --provider <worker_provider> -s coding-hermes-worker --ignore-rules -Q` " +
	"(terminal background=true). The worker shares this same workdir, so it edits files and commits directly. " +
	"Then poll the background process until it exits, verify build/lint/test and the commit landed, update the board, and report. " +
	"MANDATORY PUSH AFTER EVERY COMMIT — do not skip: after ANY commit (worker or yours), run `git push origin <branch>` (or `git push`) and verify `git fetch origin && git rev-list --count origin/<branch>..HEAD` is 0. A tick that ends with unpushed commits is NOT complete. Never rely on the worker having pushed — verify the remote HEAD yourself. On non-fast-forward push, `git pull --rebase`, re-run the gate, push. " +
	"Only implement trivial one-file changes yourself; anything multi-file or architectural goes to a worker. " +
	"MANDATORY GitReins lifecycle — do not skip: (1) BEFORE any implementation, run `~/.local/bin/gitreins task create <TASK-ID> \"<title>\" \"<criterion>\"` then `~/.local/bin/gitreins task start <TASK-ID>` for the board task you picked. " +
	"(2) AFTER the worker commits the work (verify the commit exists in git log), ALWAYS run `~/.local/bin/gitreins task complete <TASK-ID>` — this fires the Tier 2 LLM judge and writes verdict.json. " +
	"NEVER end a tick without running `~/.local/bin/gitreins task complete` for the picked task — even if the tick is near its timeout, complete the gitreins task FIRST, then update the board. " +
	"(3) Then delete the gitreins task with `~/.local/bin/gitreins task delete <TASK-ID>` to keep tasks.yaml clean (optional — the fleet default keeps completed tasks for audit). " +
	"If the worker committed but you missed the gitreins lifecycle, run `~/.local/bin/gitreins task complete` on the committed work before finishing. " +
	"MANDATORY CI-health check — do not skip: run `gh run list --repo <org>/<repo> --limit 3 --json status,conclusion,displayTitle,headBranch,createdAt` (derive org/repo from `git remote -v` — the on-disk folder name may not match the GitHub org). If ANY recent run shows conclusion=failure that YOU did not just create, file a board task for the broken CI (e.g. INT-CI-<n> '<what failed>') before ending the tick, so it does not rot. Report CI health (green or the failure you flagged) in your output. " +
	"Format your final output as clean, well-structured markdown with tables and sections. " +
	"Report result."

// buildForemanPrompt assembles the tick prompt for a project (Bane 2026-08-27).
//
// Prompt resolution order:
//  1. base = namespace default_prompt (fleet.toml [[namespaces]].default_prompt);
//     empty namespace default falls back to the built-in prompt.
//  2. project prompt (fleet.toml [[projects]].prompt):
//     - prompt_mode="replace" → the project prompt REPLACES the base entirely
//     - prompt_mode="append" (default) → the project prompt is APPENDED to the base
//
// The scheduler always injects the dynamic environment footer (tick id,
// workdir, worker model/provider) so no config prompt can lose them.
func buildForemanPrompt(project PackedProject, tickID string) string {
	base := project.NamespacePrompt
	if base == "" {
		base = builtinForemanPrompt
	}
	if project.Prompt != "" {
		if project.PromptMode == "replace" {
			base = project.Prompt
		} else {
			base = base + "\n\n" + project.Prompt
		}
	}
	return "[Scheduler tick: " + tickID + "] " + base +
		"\nWorkdir: " + project.Workdir + "." +
		"\nWorker model/provider: " + WorkerDefaults(project) + "." +
		syncScopeBudgetClause(project)
}

// syncScopeBudgetClause (SCHED-GAP-1651) appends the scope/read-budget block
// to duckbrain-sync lanes — the mechanical fact-writers whose per-tick input
// (1.2–8.3M tokens) came mostly from out-of-scope context reads. The
// namespace prompt stays the authoritative procedure; this adds the boundary.
// Idempotent: when the namespace prompt already carries the block (the live
// fleet config has it baked into duckbrain-sync's default_prompt), the
// append is skipped — no duplicate block on the wire. Non-sync lanes return
// "" and their prompts are byte-identical to pre-1651.
func syncScopeBudgetClause(project PackedProject) string {
	if !strings.HasSuffix(project.Name, "-sync") {
		return ""
	}
	if strings.Contains(project.NamespacePrompt, "SCOPE AND READ BUDGET (SCHED-GAP-1651)") {
		return ""
	}
	return "\n\n" + SyncScopeBudgetPrompt
}

// SyncScopeBudgetPrompt (SCHED-GAP-1651) is the scope/read-budget block the
// spawn path appends to every duckbrain-sync tick prompt, after the
// namespace's default_prompt. The canonical sync procedure leaves scope
// open ("do not sweep unless the data skill requires it") and the lanes
// still read 1.2–8.3M input tokens per tick — mostly context reads outside
// the target namespace. This block makes the boundary mechanical:
//
//   - SCOPE — one namespace, named by the lane; no cross-namespace reads;
//   - the read budget — every large read is bounded and justified, not
//     exploratory; skills and reference docs load per procedure, never wholesale;
//   - the failure shape — a token-splat tick is a bad tick even when the
//     keys verify.
//
// Appended (not replacing) so the namespace prompt stays the authoritative
// procedure (fleet-lane-config-writes doctrine). Exported so the config
// layer and tests can assert the canonical text.
const SyncScopeBudgetPrompt = "SCOPE AND READ BUDGET (SCHED-GAP-1651): This tick syncs ONE namespace — " +
	"the one your project prompt names. Read only the namespace specified: do not sweep other " +
	"namespaces, do not load cross-references or related namespaces, and do not explore sibling " +
	"projects' repos. TOKEN/READ BUDGET: keep total context reads inside the target namespace — " +
	"cap any single source read (git log, board file, session scan, JSONL table) at roughly " +
	"2000 lines / one command's worth of output, prefer targeted flags over full dumps, and " +
	"stop reading once the Intended Facts table is populated (max 50 entries). Load skills " +
	"lazily per procedure; never cat a whole skill or data file. Do not sweep ChromaDB, " +
	"Obsidian, GitHub, or any other namespace unless the data skill explicitly requires it. " +
	"A tick that writes N verified keys and stays inside this budget is a success; a tick " +
	"that splurges millions of tokens on out-of-scope reads is a failure even if its keys verify."

// chainEntry is one step of the model/provider fallback chain (SCHED-GAP-064).
// An entry is PRESENT when at least one of model/provider is non-empty; a
// present entry contributes its non-empty fields, and any field still empty
// falls through to the next present entry. Model and provider therefore
// resolve INDEPENDENTLY through the chain.
type chainEntry struct {
	model    string
	provider string
}

// present reports whether the entry contributes anything to the chain.
func (e chainEntry) present() bool {
	return e.model != "" || e.provider != ""
}

// resolveChain returns the effective model/provider by walking the given
// chain left-to-right: the first present entry seeds the result, and every
// subsequent present entry back-fills whichever field is still empty. The
// final result is the first non-empty value per field, in chain order.
func resolveChain(entries []chainEntry) (model, provider string) {
	for _, e := range entries {
		if !e.present() {
			continue
		}
		if model == "" {
			model = e.model
		}
		if provider == "" {
			provider = e.provider
		}
	}
	return model, provider
}

// resolveModelProvider resolves the spawn model/provider through the full
// fallback chain for a packed project:
//
//  1. project primary   (project.Model / project.Provider)
//  2. project fallback  (project.FallbackModel / project.FallbackProvider)
//  3. global primary    (spawner defaults: s.model / s.provider — env
//     SCHEDULER_FOREMAN_MODEL / SCHEDULER_FOREMAN_PROVIDER)
//  4. global fallback   (spawner env SCHEDULER_FOREMAN_FALLBACK_MODEL /
//     SCHEDULER_FOREMAN_FALLBACK_PROVIDER)
//
// Steps 3-4 are SKIPPED entirely when the project sets NoGlobalFallback —
// the chain then ends after the project fallback tier, and fields that are
// still empty resolve to empty (the gateway/exec receives an empty
// model/provider rather than a global default). A project with empty project
// tiers and no flag keeps today's behavior: it resolves to the spawner's
// global defaults (step 3), with the env fallback (step 4) only reachable
// when the global primary itself is empty.
func (s *Spawner) resolveModelProvider(project PackedProject) (model, provider string) {
	return resolveChain(s.spawnChain(project))
}

// nextChainResolution returns the model/provider for the chain step AFTER the
// first present entry (the entry that seeded the primary resolution) — the
// values a gateway 401/403 retry should use. ok is false when no further
// present entry exists (chain exhausted → no retry) or when the remainder
// resolves to all-empty (nothing to retry with).
func nextChainResolution(chain []chainEntry) (model, provider string, ok bool) {
	for i, e := range chain {
		if e.present() {
			m, p := resolveChain(chain[i+1:])
			return m, p, m != "" || p != ""
		}
	}
	return "", "", false
}

// spawnChain builds the project's fallback chain. SCHED-GAP-075: when
// project.ModelChain is set (non-empty JSON array), it becomes the
// project-tier entries. Otherwise falls back to the SCHED-GAP-064
// model/provider + fallback_model/fallback_provider pattern.
//
// Chain order: project chain entries → namespace chain (Bane 2026-08-27,
// [[namespaces]].model_chain — the workspace tier, sits between project and
// router so mergedChain keeps it ahead of the router entries) → global tiers
// (unless NoGlobalFallback).
func (s *Spawner) spawnChain(project PackedProject) []chainEntry {
	var chain []chainEntry
	if project.ModelChain != "" {
		chain = parseModelChain(project.ModelChain)
	} else {
		chain = []chainEntry{
			{model: project.Model, provider: project.Provider},
			{model: project.FallbackModel, provider: project.FallbackProvider},
		}
	}
	// Namespace tier: parsed from the namespace model_chain JSON array.
	// Empty/parse-failure contributes nothing (chain falls through).
	if project.NamespaceChain != "" {
		chain = append(chain, parseModelChain(project.NamespaceChain)...)
	}
	// Global tiers appended unless no_global_fallback is set.
	if !project.NoGlobalFallback {
		chain = append(chain,
			chainEntry{model: s.model, provider: s.provider},
			chainEntry{model: s.fallbackModel, provider: s.fallbackProvider},
		)
	}
	return chain
}

// parseModelChain parses a JSON array of "model@provider" strings into
// chainEntry slices. Each "model@provider" entry is split on "@" — entries
// without "@" use the whole string as model with empty provider.
// Invalid JSON or empty input yields nil (caller falls back to legacy chain).
func parseModelChain(raw string) []chainEntry {
	var parts []string
	if err := json.Unmarshal([]byte(raw), &parts); err != nil || len(parts) == 0 {
		return nil
	}
	entries := make([]chainEntry, 0, len(parts))
	for _, p := range parts {
		m, prov, _ := strings.Cut(p, "@")
		entries = append(entries, chainEntry{model: m, provider: prov})
	}
	return entries
}

// tickIsIdle reports whether this spawn is an IDLE tick: the project's board
// has zero pending tasks (SCHED-GAP-065). A nil counter (tests, tooling)
// biases to work — the conservative default that never cheap-routes real
// work. CountPending returns 0 for a missing board, so a project with no
// board file at all is idle too.
func (s *Spawner) tickIsIdle(project PackedProject) bool {
	if s.pendingCounter == nil {
		return false
	}
	return s.pendingCounter.CountPending(project.Workdir) == 0
}

// spawnChainForKind builds the chain for the tick kind (SCHED-GAP-065). For
// idle ticks the idle tiers are PREPENDED to the regular chain:
//
//  1. project idle   (project.IdleModel / project.IdleProvider)
//  2. global idle    (spawner env SCHEDULER_FOREMAN_IDLE_MODEL / _PROVIDER)
//     3+. the regular chain (project primary → project fallback → global
//     primary → global fallback, honoring NoGlobalFallback)
//
// The global idle tier is a spawner-level (env) lane, so it is gated by
// NoGlobalFallback exactly like the global primary/fallback tiers. Empty
// idle fields are not present() and fall through naturally, so a project
// with no idle config resolves EXACTLY as a work tick — no behavior
// regression for fleets without idle lanes. The gateway 401/403 retry walks
// this same chain so a rejected idle tick never retries onto the work lane
// out of order.
func (s *Spawner) spawnChainForKind(project PackedProject, idle bool) []chainEntry {
	regular := s.spawnChain(project)
	if !idle {
		return regular
	}
	idleTiers := []chainEntry{{model: project.IdleModel, provider: project.IdleProvider}}
	if !project.NoGlobalFallback {
		idleTiers = append(idleTiers, chainEntry{model: s.idleModel, provider: s.idleProvider})
	}
	return append(idleTiers, regular...)
}

// mergedChain inserts the router chain entries between the project entries
// and the global tiers of the base chain. The base chain is split at the
// boundary: entries before the first global tier are "project" entries;
// everything from the first global tier onward is "global" entries. The
// router chain is spliced in between. For chains built via model_chain
// (SCHED-GAP-075) the global tiers are at the end (gated by
// NoGlobalFallback); for legacy chains they're the last 2 entries.
func (s *Spawner) mergedChain(project PackedProject, base []chainEntry, routerChain []chainEntry) []chainEntry {
	// Split base into project-portion and global-portion.
	// The global portion starts at the first entry that matches a global tier.
	globalStart := len(base)
	globalTier0 := chainEntry{model: s.model, provider: s.provider}
	for i, e := range base {
		if e == globalTier0 {
			globalStart = i
			break
		}
	}
	projectPart := base[:globalStart]
	globalPart := base[globalStart:]
	// Build merged: project + router + global
	merged := make([]chainEntry, 0, len(projectPart)+len(routerChain)+len(globalPart))
	merged = append(merged, projectPart...)
	merged = append(merged, routerChain...)
	merged = append(merged, globalPart...)
	return merged
}

// pinEntry returns the lane's hard-coded model/provider pair, or the zero
// chainEntry when the lane has no pin (or only half of one).
//
// Bane 2026-11-03: this pair is the operator's explicit choice and doubles as
// the fallback chain for a router that cannot serve. A half-configured pin is
// not a pin — validateFixedForemanRoute rejects it on the fixed path, and here
// it must not become a hop with an empty provider.
func pinEntry(project PackedProject) chainEntry {
	m := strings.TrimSpace(project.Model)
	p := strings.TrimSpace(project.Provider)
	if m == "" || p == "" {
		return chainEntry{}
	}
	return chainEntry{model: m, provider: p}
}

// mergePinAhead returns base with pinned moved to the FRONT, removing any
// later duplicate so the retry walk never POSTs the same pair twice
// (SCHED-GAP-16939: one attempt per hop per tick).
func mergePinAhead(base []chainEntry, pinned chainEntry) []chainEntry {
	out := make([]chainEntry, 0, len(base)+1)
	out = append(out, pinned)
	for _, e := range base {
		if e == pinned {
			continue
		}
		out = append(out, e)
	}
	return out
}

// canSpawn checks concurrency limits.
func (s *Spawner) canSpawn() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.active) < s.maxConcurrent
}

// Spawn launches a foreman for the given project and tick ID.
// Returns an error only if the process fails to start.
// The spawned process is tracked internally and reaped by the lifecycle tracker.
func (s *Spawner) Spawn(project PackedProject, tickID string) (*SpawnedTick, error) {
	// SCHED-GAP-17038: a tick whose gateway session already DELIVERED output
	// (streamed real SSE events) on an exhausted transient-retry sequence is
	// recorded in s.delivered. A spawn attempt for that tick id would re-run
	// work the session already produced, so it is refused outright — before
	// any admission side effect (no slot, no cooldown, no failure counter).
	// The refusal error names the delivered state so the caller's booking is
	// auditable. Never-delivered ticks (the GAP-080 contract) arm nothing and
	// are unaffected.
	if rec, wasDelivered := s.delivered.get(tickID); wasDelivered {
		log.Printf("%s: refusing respawn of %s tick=%s — the gateway session already streamed %d event(s) before its retries exhausted (SCHED-GAP-17038)",
			GatewayDeliveredSentinel, project.Name, tickID, rec.Events)
		return nil, fmt.Errorf("respawn refused: tick %s already delivered gateway output (%d event(s) streamed before its retries exhausted) (SCHED-GAP-17038)", tickID, rec.Events)
	}
	fixedForeman := project.Command == "" && s.fixedForeman(project)
	if fixedForeman {
		if err := validateFixedForemanRoute(project); err != nil {
			return nil, err
		}
	}
	if !s.canSpawn() {
		return nil, fmt.Errorf("max concurrency %d reached", s.maxConcurrent)
	}

	// Declare the lane's memory identity before either spawn branch starts.
	// The independent bound keeps this best-effort side effect from inheriting
	// a long tick deadline; failure leaves the session untagged, never blocked.
	memoryFabricBound := WriteLaneBinding(context.Background(), project.Name, tickID)

	// SCHED-GAP-111 (S12 §4.3): resolve the effective tick deadline ONCE for
	// this spawn — the single resolution site. The gateway session ctx, the
	// exec stdout-scanner ctx, and the exec kill timer below all consume this
	// value because they bound the SAME foreman session. Unnamespaced /
	// waves-off projects resolve to s.timeout unchanged (byte-identical
	// serial behavior, spec §15); wave-enabled namespaces may override via
	// SCHEDULER_WAVE_TICK_TIMEOUT or namespaces.wave_tick_timeout.
	effectiveTimeout := s.effectiveTickTimeout(project)

	var cmd *exec.Cmd

	// model/provider are the resolved (provider, model) pair for this
	// spawn. Custom-command spawns never resolve a pair — they stay
	// empty and the circuit recorder skips them (TASK-ROUTER-002).
	var model, provider string

	// SCHED-GAP-078: routerRes holds the spawn-time router result so the
	// cost of the pair that ACTUALLY runs (head, retry hop, or foreman
	// fallback) can be looked up without a second invocation. rate is the
	// router's PUBLIC price for the current (provider, model); unknown
	// pairs (router down / pair not priced) fall back to the static maps.
	var routerRes RouterResult
	rate := routerRate{}

	if project.Command != "" {
		// Custom command.
		if strings.Contains(project.Command, "bash -c") {
			// Shell one-liner — pass the script string directly to bash -c.
			script := strings.TrimPrefix(project.Command, "bash -c ")
			script = strings.TrimSpace(script)
			// Strip surrounding quotes if present.
			script = strings.Trim(script, "'\"")
			cmd = project.withLoadPriority(exec.Command("bash", "-c", script))
		} else {
			parts := splitCommand(project.Command)
			cmd = project.withLoadPriority(exec.Command(parts[0], parts[1:]...))
		}
		cmd.Dir = project.Workdir
		// DAGGER-FOREMAN (2026-08-27): custom-command spawns need the same
		// tick identity the Hermes branch gets — the dagger driver derives
		// its board-event tick id from CODING_HERMES_TICK so ledger rows and
		// board events share one id.
		cmd.Env = append(os.Environ(),
			"CODING_HERMES_TICK="+tickID,
			"CODING_HERMES_SOURCE=scheduler",
			"CODING_HERMES_PROJECT="+project.Name,
		)
		if memoryFabricBound {
			cmd.Env = append(cmd.Env, "MEMORY_FABRIC_TAGS="+MemoryFabricTags(project.Name))
		}
	} else {
		// SCHED-GAP-064: resolve the spawn model/provider through the
		// fallback CHAIN: project primary → project fallback → global
		// primary (spawner env defaults) → global fallback (env). Model
		// and provider resolve INDEPENDENTLY: an entry counts when at
		// least one of the two is non-empty, and each field falls
		// through to the next entry's non-empty value. The gateway and
		// exec branches below consume the SAME resolved values, so the
		// f3919a7 provider fix (foreman key, not the MAIN key) keeps
		// working through every chain step.
		//
		// SCHED-GAP-065: pick the chain KIND first from the board's
		// pending-task count — zero pending = idle tick, resolved via
		// the idle chain (project idle tier + global idle lane prepended
		// to the regular chain). The gateway 401/403 retry below walks
		// THIS chain, so a rejected idle tick retries within the idle
		// chain instead of jumping straight to the work lane.
		idle := false
		var chain []chainEntry
		routePolicy := "router"
		if fixedForeman {
			routePolicy = "fixed"
			chain = []chainEntry{{model: project.Model, provider: project.Provider}}
			model, provider = project.Model, project.Provider
		} else {
			idle = s.tickIsIdle(project)
			chain = s.spawnChainForKind(project, idle)
			model, provider = resolveChain(chain)
			// TASK-ROUTER-001 + SCHED-GAP-075: single router resolve call.
			// The router returns both the head (preferred model/provider) and
			// the full chain (ordered eligible hops). The head overrides the
			// resolved model/provider. The chain is merged INTO the spawn chain
			// between project entries and global tiers, so 401/403 retry walks
			// through all hops including router entries.
			// Fail-open: any router unavailability keeps the chain-resolved values.
			// SCHED-GAP-078: the resolved result is kept in scope so the price of
			// the pair that ACTUALLY runs (head, retry hop, or foreman fallback)
			// feeds the tick's cost — provider-aware, public-price-first.
			if res, ok := s.resolveRouterFull(project); ok {
				routerRes = res
				// Bane 2026-11-03: in router mode the lane's own hard-coded
				// model/provider is the FALLBACK for a router that cannot
				// serve — not something the router may overwrite.
				//
				// The pin is a FLOOR, never a ceiling: when the router opens
				// a head the router still wins (that is what router mode
				// means), but when the router returns an EMPTY ladder —
				// measured 2026-11-03: 462 ticks, chain_length 0, 0 hops
				// attempted — the spawn must run the model the operator
				// hard-coded instead of falling through to the global tail
				// (or, as measured, to nothing at all). The pin is never
				// DISCARDED either: it stays in the chain ahead of the
				// router hops, so a 401/403 retry can still reach it.
				//
				// When the router DOES open a head, that head wins — the
				// pin only prepends when the router offered nothing, so
				// router mode keeps its meaning for every lane it can serve.
				headOK := false
				if m, p, okHead := res.OpenHead(); okHead {
					headOK = true
					model, provider = m, p
					log.Printf("ROUTER: %s profile=%s gate=%s head=%s/%s", project.Name, res.Profile, res.Gate, p, m)
				}
				if routerChain := res.OpenChain(); len(routerChain) > 0 {
					chain = s.mergedChain(project, chain, routerChain)
					model, provider = resolveChain(chain)
					// Re-apply router head after merge
					if m, p, okHead := res.OpenHead(); okHead {
						model, provider = m, p
					}
				}
				if !headOK {
					if pinned := pinEntry(project); pinned != (chainEntry{}) {
						chain = mergePinAhead(chain, pinned)
						model, provider = pinned.model, pinned.provider
						log.Printf("ROUTER-PIN: %s router opened no head — lane pin %s/%s is the fallback the router could not serve", project.Name, pinned.provider, pinned.model)
					}
				}
				// SCHED-GAP-1651: the primary dispatch pair carries the router's
				// PUBLIC price — not only the 401/403 retry hops. Without this
				// wiring a router-priced FREE head (e.g. qwen3.7-plus:free@xkiro-2,
				// usd_1m=0) left rate unknown, computeCostUSD fell through to the
				// static maps, the model id was unknown there, and every such tick
				// was billed at the unknown-model fallback ($2/M in, $8/M out):
				// measured 2026-10-10, 348 duckbrain-sync ticks in 7 days carried
				// $828.77 of phantom cost for a $0 lane. A known-but-$0 rate is
				// load-bearing — computeCostUSD never falls through for a known
				// lane — and pairs the router never priced still fall back to the
				// static maps exactly as before.
				if rr, ok := routerRes.HopRate(provider, model); ok {
					rate = rr
				}
			}
		}
		// Bane 2026-11-03: the ROUTE line must name the policy that actually
		// took effect, not the literal branch default. A lane pinned through
		// projects.routing_mode never enters the fixedForeman branch (that
		// branch exists only for foreman-class lanes under the daemon-wide
		// env switch), so reporting routePolicy verbatim would say "router"
		// about a spawn the router was never consulted for — the exact
		// confusion this column was added to end.
		effectivePolicy := routePolicy
		if routePolicy != "fixed" && s.routingMode(project) == "fixed" {
			effectivePolicy = "fixed"
		}
		log.Printf("SPAWN ROUTE: %s tick=%s policy=%s lane_class=%q", project.Name, tickID, effectivePolicy, project.LaneClass)
		chainKind := "work"
		if idle {
			chainKind = "idle"
		}
		log.Printf("SPAWN: %s tick=%s chain=%s model=%q provider=%q", project.Name, tickID, chainKind, model, provider)

		prompt := s.buildSpawnPrompt(project, tickID)

		// GAP-048: when the gateway was unreachable at startup and
		// noExecFallback is set, the spawner has no HTTP client (gateway is
		// nil) and must NOT silently degrade to exec.Command. Without this
		// guard the nil-gateway path falls straight through to the exec spawn
		// block below, bypassing the noExecFallback check that only lives
		// inside the gateway-fail branch — the daemon exec-spawns forever
		// even though the flag says to stay idle. The background reconnector
		// will SetGatewayClient when the gateway recovers, re-engaging HTTP.
		if s.gateway == nil && s.noExecFallback {
			// SCHED-GAP-1664: a nil gateway client with exec fallback
			// disabled is a TRANSPORT DEFERRAL, not a lane failure. This is
			// the residual nil-client race SCHED-GAP-170's pre-pick health
			// gate cannot cover (the client can go nil between the gate and
			// the pick, e.g. during the gateway restart cluster measured
			// 2026-09-28: 209 such ticks in one hour, every one booked as a
			// LANE failure — consecutive_failures bump, GAP-133 backoff-gate
			// credit, recordGatewayDrop alert noise, a cooldown burn per
			// lane — while the scheduler itself was up and the fleet was
			// healthy). The tick must wait for the background reconnector
			// instead of charging the lane for the gateway's death, so it
			// reuses the SCHED-GAP-203 machinery:
			//   - NO noteSpawnFailure* (consecutive_failures untouched);
			//   - NO bumpConsecutiveDrops / recordGatewayDrop (a deferral is
			//     not a drop — see transientGatewayDeferral's contract);
			//   - a single HIGH event keeps the outage auditable, with
			//     details saying DEFERRED, not dropped;
			//   - the returned SpawnedTick carries gwDeferred/gwDeferReason,
			//     so Wait() yields TickDeferred and slot_pool's existing
			//     lifecycle.Complete path persists status=deferred /
			//     outcome=deferred with the real reason text.
			// The exec-fallback-enabled path below is untouched, and the
			// ErrGatewayKeyRejected terminal path never sees a nil client.
			//
			// DOGFOOD-038: the DEFERRED line above is this deferral's ONLY
			// announcement. The booking goes through
			// bookGatewayTransportDeferral (not transientGatewayDeferral) so
			// the tick does not ALSO log the "gateway transient blip" wording
			// — a boot with no gateway key configured would otherwise emit two
			// DEFERRED lines per deferred tick, one of them blaming a
			// transient blip on a gateway the daemon never had a client for.
			dropErr := fmt.Errorf("no gateway client and exec fallback disabled for %s", project.Name)
			// SCHED-GAP-17097: one fleet-level line per window naming the
			// endpoint/key source that never resolved. Additive only — the
			// outcome, the per-tick DEFERRED line and the HIGH event below
			// are unchanged.
			s.gwMissingWarn.note(s.clock().Now(), s.gatewayURL, s.gatewayKey, project.Name, log.Printf)
			log.Printf("DEFERRED: %s tick=%s no gateway client and exec fallback disabled — deferring (NOT a lane failure)", project.Name, tickID)
			if s.events != nil {
				s.events.Emit(context.Background(), SeverityHigh, "spawn",
					"gateway unavailable and exec fallback disabled — tick deferred", map[string]any{
						"project":          project.Name,
						"tick_id":          tickID,
						"gateway":          "nil",
						"no_exec_fallback": true,
						"deferred":         true,
						"error":            dropErr.Error(),
					})
			}
			return s.bookGatewayTransportDeferral(project, tickID, dropErr, s.clock().Now(), model, provider, routerRate{}), nil
		}

		// Try HTTP gateway spawn first (zero process overhead).
		if s.gateway != nil {
			reqStart := s.clock().Now() // SCHED-GAP-029: capture before SendResponse for git window

			// SCHED-GAP-111 (S12 §4.3): the foreman session deadline.
			// Previously this ctx always wrapped s.timeout; for a
			// wave-enabled namespace it now wraps the resolved
			// effectiveTickTimeout (env > namespace > --tick-timeout).
			ctx, cancel := context.WithTimeout(context.Background(), effectiveTimeout)

			// SCHED-GAP-1712: resolve THIS tick's gateway endpoint at
			// dispatch time — lane (projects.gateway_url) > namespace
			// (namespaces.gateway_url) > global ([gateway].url) — and
			// stamp the RESOLVED fact on the tick row before the first
			// POST, so a dispatch can be audited after the fact. With no
			// per-lane/per-namespace endpoint configured the resolution
			// yields the daemon client and the global key: the
			// pre-1712 behavior, byte for byte.
			endpoint := s.resolveTickEndpoint(ctx, project.Name, project.GatewayKey)
			gwClient := s.endpointClient(endpoint.URL)
			s.recordTickEndpoint(ctx, tickID, endpoint)
			log.Printf("GATEWAY ENDPOINT: %s tick=%s url=%s url_source=%s key_source=%s",
				project.Name, tickID, endpoint.URL, endpoint.URLSource, endpoint.KeySource)

			// SCHED-GAP-1674: arm the guard's cancel registry for this tick
			// and drop the entry on every return path (the same scope the
			// session ctx itself lives in). The builder no-artifact guard
			// cancels the session through Spawner.CancelTickSession; an
			// entry that outlived its tick would let a stale cancel fire.
			s.RegisterTickSessionContext(tickID, cancel)
			defer s.UnregisterTickSessionContext(tickID)

			// SCHED-GAP-117: the per-turn deadline. turnCtx is a CHILD of
			// the session ctx and bounds ONLY the gateway /v1/responses
			// POST (+ its bounded GAP-080 retry loop), NOT the exec kill
			// timer or the stdout scanner — those keep the full
			// effectiveTimeout. Effective POST deadline:
			// min(gatewayResponseTimeout, effectiveTimeout), so a short
			// --tick-timeout can never be extended by this knob and a
			// turned-off knob (0) leaves the pre-117 behavior byte-for-byte.
			// Live evidence: a hung POST burned the WHOLE 7200s slot
			// (completed_at = spawned_at + exactly 7200s) with zero tool
			// calls ever running. The trip below fails the tick as a
			// STALLED failure long before the 2h backstop.
			//
			// SCHED-GAP-119: when the knob is ACTIVE (0 < knob < tick
			// deadline) the POST is instead supervised ACTIVITY-AWARE:
			// SendResponseStream sends stream:true and applies an IDLE
			// deadline that resets on every real SSE event, so a turn that
			// is demonstrably active never trips it. First live day of the
			// pure wall clock (16c166d): 15 "stalled: no progress" failures
			// across 13 projects in 5h — including a hermes-dagger tick
			// whose window contains real work (fix e87d709 at 16:38, board
			// close c27d5c3 at 16:49, git-verified) yet was recorded as a
			// zero-accounted failure. turnCtx below therefore bounds only
			// the LEGACY non-streaming POST (knob off, or collapsed onto
			// the tick deadline) — byte-for-byte the pre-119 behavior.
			// SCHED-GAP-1755: the per-turn deadline is now PER-NAMESPACE.
			// The namespace's turn_deadline column ('0s' = exempt, a
			// positive duration = override, ''/missing = inherit the global
			// knob) resolves ONCE here, at the same site the supervision
			// decision is made; an exempt namespace leaves superviseTurn
			// FALSE and the POST runs under the plain tick deadline
			// (pre-117 behavior, byte-for-byte). The legacy expression
			// below is the ok=false arm unchanged.
			nsTurnDeadline, nsTurnOK := turnDeadlineOf(ctx, s.db, project.Name)
			effectiveTurnDeadline := s.gatewayResponseTimeout
			if nsTurnOK {
				effectiveTurnDeadline = nsTurnDeadline
			}
			superviseTurn := effectiveTurnDeadline > 0 && effectiveTurnDeadline < effectiveTimeout
			turnCtx, turnCancel := context.WithCancel(ctx)
			defer turnCancel()

			// stalledTurn classifies a per-turn-deadline trip. Evaluated via
			// the capture defer INSIDE the POST closure below (which runs
			// before the closure's deferred cancel(), LIFO) — after the
			// closure returns, the session ctx is canceled and the
			// distinction between "turn deadline tripped" and "tick
			// deadline tripped" is unrecoverable.
			// SCHED-GAP-119: on the supervised (activity-aware) path the
			// trip surfaces as *TurnDeadlineError from the POST itself; the
			// turnCtx form below remains the LEGACY path's classifier.
			var turnStalled bool
			var postTrace *GatewayPOSTTrace
			// SCHED-GAP-16939: the per-tick attempts[] record. Declared next to
			// postTrace so every return path can persist it together with the
			// trace; written only through the send seam below.
			hopLog := &tickHopLog{}

			// SCHED-GAP-1681: the merged trace's Attempts count (every POST
			// this tick made — primary, GAP-080 retries, chain hops), read
			// at each SpawnedTick construction site. postTrace is nil until
			// the first POST merges a trace, so 0 = no POST (the honest
			// default for the nil-gateway site below).
			traceAttempts := func() int {
				if postTrace != nil {
					return postTrace.Attempts
				}
				return 0
			}

			// GAP-035: validate a per-project gateway key BEFORE dispatch.
			// The 2026-08-04 outage had the fleet send revoked fk-* keys
			// blindly — every spawn burned a full gateway cycle, failed, and
			// retried next eval: 8208+ silent failures. A cheap authenticated
			// probe turns that into a fail-fast terminal error with a HIGH
			// event. Non-auth probe errors (network blip, slow gateway) are
			// non-terminal: dispatch proceeds and the SendResponse 401
			// classification backstops.
			// SCHED-GAP-1712: probe the LANE/NAMESPACE tier credential
			// (never the global shared key — that one is validated at boot
			// by the daemon Ping, and probing it per tick would add a
			// /health round-trip to every lane in the fleet). An empty key
			// or a key that resolved from the global tier keeps the legacy
			// no-probe behavior.
			if endpoint.Key != "" && endpoint.KeySource != gatewaySourceGlobal {
				vctx, vcancel := context.WithTimeout(ctx, gatewayKeyProbeTimeout)
				verr := gwClient.ValidateKey(vctx, endpoint.Key)
				vcancel()
				if errors.Is(verr, ErrGatewayKeyRejected) {
					cancel()
					return nil, s.gatewayKeyRejected(project.Name, tickID, verr)
				}
				if verr != nil {
					log.Printf("GATEWAY KEY PROBE: %s tick=%s error=%v — proceeding to dispatch", project.Name, tickID, verr)
				}
			}

			// SCHED-GAP-17126 (pairs MFH-013 in get-h3/memory-fabric): gateway
			// spawns deliver no per-child environment, so MEMORY_FABRIC_TAGS
			// (the custom-command emit below) never reaches these sessions and
			// they grade unscoped (owner-directed live proof 2026-12-07). The
			// lane's born tag rides the plugin's sanctioned no-env transport:
			// a layer-C declaration file at the lane workdir — the runner cwd
			// the plugin's nearest-up walk starts from — written BEFORE the
			// POST below so the first initialize consumes it (single use,
			// 300s TTL, nonce=<tick id>; a refreshed write is idempotent per
			// tick and never leaves a stale file in place). Best-effort: a
			// refused or failed write leaves the session untagged and never
			// blocks the tick; the custom-command branch keeps its
			// MEMORY_FABRIC_TAGS emit byte for byte.
			WriteLaneDeclarationFile(project.Workdir, project.Name, tickID)

			// SCHED-GAP-1682: the commit trigger's BEFORE capture — the
			// (HEAD sha, branch) pair plus the board fingerprint of the
			// lane's workdir, stamped on the tick row before the foreman
			// runs, so the tick-close verdict (unchanged pair + unchanged
			// board = no-op) is auditable from the row. Best-effort: a
			// failed capture reads UNMEASURED and can never produce a
			// no-op verdict (the safe failure direction).
			noopPreCommit, noopPreBranch, noopPreBoard := s.recordNoopPreCapture(tickID, project.Workdir)

			// S-GAP-003: the gateway call below is synchronous and blocks for
			// the whole tick (up to --tick-timeout). Persist a placeholder
			// session id + first heartbeat BEFORE it starts, so the tick row
			// never sits 'running' with session_id NULL (the zombie
			// signature). The placeholder is the tick's own id — unique and
			// self-describing; the real gateway session id replaces it on
			// success below.
			if _, err := s.db.Exec(`UPDATE ticks SET session_id = ?, heartbeat_at = ? WHERE id = ?`,
				tickID, s.clock().Now().Format(time.RFC3339), tickID); err != nil {
				log.Printf("WARN: placeholder session_id/heartbeat for %s: %v", tickID, err)
			}
			// SCHED-GAP-060: stamp last_tick_started AT SPAWN so a running
			// tick already reports its own spawn time (mirrors the exec
			// branch below). The post-completion UPDATE used to write the
			// COMPLETION time here. reqStart is captured before
			// SendResponse (SCHED-GAP-029) — do NOT use time.Now().
			_, _ = s.db.Exec(`UPDATE projects SET last_tick_started = ? WHERE name = ?`,
				reqStart.Format(time.RFC3339), project.Name)
			stopHeartbeat := s.startHeartbeat(tickID)

			// Per-foreman gateway key: project.GatewayKey when set, else the
			// daemon's shared --gateway-key (Bane 2026-07-31).
			// SCHED-GAP-064: when the gateway rejects the PRIMARY chain
			// combination with an auth-class error (HTTP 401/403 — the
			// provider/model combination is rejected, NOT the pre-validated
			// gateway key), retry ONCE with the NEXT entry in the fallback
			// chain. Other errors (network, 5xx, timeout) keep the
			// single-attempt behavior, and a chain with no next entry (the
			// common single-tier project) keeps the legacy GAP-035
			// fail-fast: one dispatch, terminal ErrGatewayKeyRejected, no
			// retry flood. On a successful retry the tick's model/provider
			// (cost lookup) reflect the entry that actually ran.
			// SCHED-GAP-065: `chain` is the kind-appropriate chain computed
			// at resolution above — idle chain for idle ticks, regular
			// chain otherwise — so the retry advances within the SAME chain
			// the tick was spawned with.
			retryModel, retryProvider, hasRetry := nextChainResolution(chain)
			// TASK-ROUTER-002: circuitFailureRecorded tracks whether the
			// closure below already recorded the primary pair (the 401/403
			// path records BEFORE the retry hop). The GATEWAY FAIL block
			// must not record the same pair twice — a double
			// record-failure would double the breaker cooldown.
			circuitFailureRecorded := false
			// isKeyRejection distinguishes the two 401/403 meanings the
			// gateway can surface (2026-08-31, Bane router audit): a
			// rejection whose envelope MESSAGE is "Invalid gateway API
			// key" means the API KEY itself is rejected — TERMINAL
			// (GAP-035), retrying a different model/provider pair is
			// pointless and re-opens the 2026-08-04 bad-key retry flood
			// (that outage produced exactly this message). Any OTHER
			// rejection message ("provider rejected", pass-through
			// upstream errors) means the key is valid but the PAIR was
			// refused — the only case TASK-ROUTER-002 advances the chain
			// (one hop). The message is the discriminator, not the
			// envelope type: both meanings travel as type "auth_error".
			isKeyRejection := func(err error) bool {
				return err != nil && strings.Contains(err.Error(), "Invalid gateway API key")
			}
			resp, gwErr := func() (*Response, error) {
				// The heartbeat goroutine must never outlive the request —
				// stop it on every return path (success AND failure).
				defer close(stopHeartbeat)
				defer cancel()
				// SCHED-GAP-117: capture the stall classification BEFORE the
				// deferred cancel() fires (LIFO: this defer runs first).
				// turnStalled is true only when the TURN deadline tripped
				// while the session ctx was still alive.
				defer func() {
					if superviseTurn {
						// Supervised path: folded at send time (sendTurn), while
						// the session ctx was still alive. turnCtx here is a plain
						// WithCancel and never DeadlineExceeded, so the legacy
						// expression below would CLOBBER the fold.
						return
					}
					turnStalled = turnCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil
				}()
				// sendTurn (SCHED-GAP-119) picks the supervised activity-aware
				// POST when the knob is armed, else the legacy non-streaming
				// POST under turnCtx — one seam for every attempt below.
				// SCHED-GAP-16939: `hops` is this tick's ordered, de-duplicated
				// hop list, resolved from the merged chain with the pair that
				// is ACTUALLY dispatched forced to position 0 (the router head
				// can sit outside the chain). Indexes in attempts[] refer to
				// this list.
				hops := hopList(chain, chainEntry{model: model, provider: provider})
				send := func(m, p string) (*Response, error) {
					// SCHED-GAP-16939: the stall flag is per ATTEMPT —
					// sendTurn sets it only when ITS POST was aborted by the
					// per-turn watch. A stale true from the previous hop
					// would fail a tick that already succeeded on the next.
					turnStalled = false
					startedAt := s.clock().Now()
					r, err := s.sendTurn(gwClient, ctx, turnCtx, superviseTurn, effectiveTurnDeadline, effectiveTimeout, prompt, m, p, endpoint.Key, tickID, project.Name, &postTrace, &turnStalled)
					// AC 3: one attempts[] row per POST, whatever the outcome.
					// The merged trace only knows the LAST pair; this is the
					// only place the hop history survives a later success.
					hopLog.add(hopAttempt{
						Hop:        hopIndexOf(hops, m, p),
						Model:      m,
						Provider:   p,
						DurationMS: s.clock().Now().Sub(startedAt).Milliseconds(),
						Reason:     classifyHopErr(err, turnStalled),
					})
					return r, err
				}
				r, err := send(model, provider)
				// SCHED-GAP-080: transient-only bounded retry on the SAME
				// model/provider pair. A gateway HTTP 5xx, network/timeout or
				// read/unmarshal failure is a transport blip — retry it with
				// exponential backoff BEFORE the SKIP decision so a blip that
				// recovers completes the tick instead of silently dropping it
				// (the 2026-08-28 05:01-05:03 + 07:56 corruption burst dropped 7
				// ticks with zero retries). 401/403 (ErrGatewayKeyRejected) never
				// enter this path — auth stays terminal (GAP-035) and the
				// chain-hop logic below is untouched. The tick context bounds the
				// loop, so a persistently-5xx gateway still fails the tick.
				//
				// SCHED-GAP-1681: the retry count is the configurable
				// --gateway-transient-retries knob (0 = single attempt, loop
				// skipped), and every attempt — including this first one and
				// every retry — carries the SAME session key (sendTurn passes
				// tickID as X-Hermes-Session-Key on every path), so the gateway
				// re-attaches the session instead of minting a new one: the
				// agent resumes where the stream died rather than restarting.
				// postTrace.Attempts counts every POST (mergePostTrace folds
				// attempt traces; the legacy path now records failed attempts
				// too, so the count is honest on every outcome).
				if err != nil && IsTransientGatewayErr(err) && s.gatewayTransientRetries > 0 {
					atomic.AddInt64(&s.spawnGatewayErrors, 1)
					for attempt := 1; attempt <= s.gatewayTransientRetries; attempt++ {
						log.Printf("GATEWAY RETRY: %s tick=%s attempt=%d/%d model=%q provider=%q session_key=%s error=%v",
							project.Name, tickID, attempt, s.gatewayTransientRetries, model, provider, tickID, err)
						select {
						case <-turnCtx.Done():
							return r, err
						case <-s.clock().After(gatewayRetrySleep(err, attempt)):
						}
						r, err = send(model, provider)
						if err == nil {
							break
						}
						if IsTransientGatewayErr(err) {
							atomic.AddInt64(&s.spawnGatewayErrors, 1)
							if turnCtx.Err() != nil {
								break
							}
							continue
						}
						break
					}
				}
				// SCHED-GAP-16939: IDLE-STALL → NEXT-HOP ADVANCE.
				// The per-turn watchdog aborts one POST whose hop made zero
				// progress; before this loop that abort killed the whole tick
				// even though the merged chain held other hops. The advance is
				// bounded three ways and adds no budget: (1) one attempt per
				// hop — `attempted` is the per-tick exclusion set, not durable
				// state, so the lane stays eligible for other projects; (2)
				// at most len(hops) advances; (3) the tick wall (ctx) still
				// bounds the whole thing, and the per-turn deadline is
				// unchanged — a diff that raises either is rejected by AC 5.
				// Re-dispatch reuses the SAME session key (tickID), so the
				// gateway re-attaches the tick's session exactly as the
				// GAP-080 retry does rather than minting a new one.
				for turnStalled && err != nil && ctx.Err() == nil && len(hops) > 1 {
					next, hop, ok := nextHopAfter(hops, hopLog.attemptedPairs())
					if !ok {
						break // chain exhausted: fail with the honest residual
					}
					from := chainEntry{model: model, provider: provider}
					log.Printf("%s", describeHopAdvance(project.Name, tickID, from, next,
						hopIndexOf(hops, from.model, from.provider), hop, effectiveTurnDeadline.Milliseconds()))
					// AC 2: the attempt is classified (idle-stall, recorded by
					// the send seam) and the excluded pair is dropped from
					// THIS tick's set before the re-dispatch.
					r, err = send(next.model, next.provider)
					model, provider = next.model, next.provider
					if err == nil {
						// SCHED-GAP-078: the tick's cost follows the pair that
						// actually ran — the hop, not the stalled head.
						if rr, ok := routerRes.HopRate(provider, model); ok {
							rate = rr
						}
						break
					}
				}
				// SCHED-GAP-243 (Bane 2026-11-03): a router REFUSAL is not an outage.
				//
				// When the gateway answers 503 with failure_reason "unservable-rating"
				// the routing layer classified this pair as unable to serve the tick —
				// the same "this pair cannot serve this request" meaning as a 401/403
				// pair rejection, and the opposite of a transport/timeout failure. It
				// used to fall into the "Other errors (network, 5xx, timeout) keep the
				// single-attempt behavior" bucket, so the tick died with
				// chain_length=0 even though the lane's fallback could serve it.
				//
				// Scope of the widening: ONLY 503 + unservable-rating advances the
				// chain. Other 5xx stay single-attempt — an outage is not a routing
				// verdict, and walking the chain through an outage multiplies load on
				// a gateway that is already sick.
				refusal := isRouterRefusal(err)
				// A refusal with no next chain entry still deserves the foreman
				// fallback, so make it the single retry hop rather than skipping the
				// advance entirely (single-tier lanes are the common case).
				if refusal && !hasRetry {
					ffM, ffP := s.resolveModelProvider(project)
					if ffM != "" && ffP != "" && !hopLog.pairAttempted(ffP, ffM) {
						retryModel, retryProvider, hasRetry = ffM, ffP, true
					}
				}
				if err == nil || (!errors.Is(err, ErrGatewayKeyRejected) && !refusal) || !hasRetry || isKeyRejection(err) || hopLog.pairAttempted(retryProvider, retryModel) {
					// GAP-035 terminal on key rejection (auth_error): the
					// key itself is refused — no pair can fix it, no chain
					// advance, no retry flood (2026-08-04 outage).
					// SCHED-GAP-16939: a pair this tick already POSTed is not
					// retried either — one attempt per hop per tick.
					return r, err
				}
				// TASK-ROUTER-002: the gateway rejected the pair — record
				// the failure in the circuit state BEFORE advancing. The
				// breaker cooldown (open_until, 5m → double per
				// consecutive failure → 1h cap, managed by
				// router_circuit.py) becomes the backoff: the pair is
				// excluded from future router heads until it cools, and
				// this tick never re-sends it (max 1 attempt per hop).
				if !refusal {
					// A router refusal is the RATING layer declining this class of
					// tick, not the pair failing — tripping the breaker here would
					// exclude a pair that may serve other ticks fine. The terminal
					// failure path below still records the primary pair once if the
					// whole advance (hop + foreman fallback) comes up empty.
					s.recordCircuitFailure(provider, model, "gateway 401/403 rejected pair")
					circuitFailureRecorded = true
					log.Printf("GATEWAY FALLBACK: %s tick=%s primary model=%q provider=%q rejected (HTTP 401/403) — retrying once with model=%q provider=%q",
						project.Name, tickID, model, provider, retryModel, retryProvider)
				} else {
					log.Printf("GATEWAY ROUTER REFUSAL: %s tick=%s model=%q provider=%q unservable-rating (HTTP 503) — advancing to model=%q provider=%q (no breaker trip: the rating was unservable, not the pair dead)",
						project.Name, tickID, model, provider, retryModel, retryProvider)
				}
				r2, err2 := send(retryModel, retryProvider)
				if err2 == nil {
					model, provider = retryModel, retryProvider
					// SCHED-GAP-078: the tick's cost follows the pair that
					// actually ran — look up its router price in the
					// SPAWN-TIME result (no re-invocation; the chain is
					// static for this tick). Pairs the router never priced
					// leave rate unknown → static map fallback.
					if rr, ok := routerRes.HopRate(provider, model); ok {
						rate = rr
					}
				} else if errors.Is(err2, ErrGatewayKeyRejected) || isRouterRefusal(err2) {
					// The retry hop failed too — record it as well, unless the
					// failure was another routing refusal (same reasoning as the
					// primary: a rating verdict is not a dead pair).
					// No further hops: max 1 attempt per hop per tick,
					// and the breaker cooldown IS the cross-tick backoff.
					if errors.Is(err2, ErrGatewayKeyRejected) {
						s.recordCircuitFailure(retryProvider, retryModel, "gateway 401/403 retry hop rejected")
					}
					// Bane 2026-08-27 (final-fallback rule): when the whole
					// chain is exhausted (or empty), make ONE final attempt
					// with the FOREMAN FALLBACK — the config-set ultimate
					// (resolveModelProvider: project primary → project
					// fallback → global env tiers; e.g.
					// deepseek-v4-flash/deepseek-foreman = DeepSeek V4
					// PAYG). Only when that ALSO rejects does the tick fail
					// with the terminal GAP-035 classification. The fallback
					// is skipped when it duplicates a pair already attempted
					// (single-tier projects keep the legacy fail-fast).
					ffModel, ffProvider := s.resolveModelProvider(project)
					// SCHED-GAP-16939: the foreman fallback is the LAST
					// attempt of the tick, so it must also skip a pair this
					// tick already POSTed (a stalled hop 0 can be that pair
					// after the advance loop ran).
					if ffModel != "" && ffProvider != "" &&
						(ffModel != model || ffProvider != provider) &&
						(ffModel != retryModel || ffProvider != retryProvider) &&
						!hopLog.pairAttempted(ffProvider, ffModel) {
						log.Printf("GATEWAY FOREMAN FALLBACK: %s tick=%s chain exhausted (primary=%q/%q retry=%q/%q) — final attempt model=%q provider=%q",
							project.Name, tickID, model, provider, retryModel, retryProvider, ffModel, ffProvider)
						r3, err3 := send(ffModel, ffProvider)
						if err3 == nil {
							model, provider = ffModel, ffProvider
							// SCHED-GAP-078: cost follows the pair that ran.
							if rr, ok := routerRes.HopRate(provider, model); ok {
								rate = rr
							}
							return r3, nil
						}
						if errors.Is(err3, ErrGatewayKeyRejected) {
							s.recordCircuitFailure(ffProvider, ffModel, "gateway 401/403 foreman fallback rejected")
						}
						return r3, err3
					}
				}
				return r2, err2
			}()
			// SCHED-GAP-119 AC 1: log + persist the per-POST trace on EVERY
			// outcome (completed, aborted-by-turn-deadline, transport-error).
			s.logPOSTTrace(tickID, postTrace)
			// SCHED-GAP-16939 AC 3: persist the per-hop attempts[] on the same
			// every-outcome path, so a tick that stalled on hop 1 and
			// succeeded on hop 2 is distinguishable from a first-try success
			// (the merged trace only carries the LAST pair).
			s.persistHopAttempts(tickID, hopLog)
			// SCHED-GAP-1698: the poll-loop idle guard cancelled this
			// session (confirmed sleep-poll cycling). Checked BEFORE the
			// silence block below — the guard's verdict is the more
			// specific statement about the row — with the identical
			// consume-once / did-not-complete contract: act only when the
			// POST did not complete (a cancel that races a finished turn
			// leaves the tick its own honest outcome), consume the
			// guardAborted marker too, and yield the TickTimeout carrying
			// the sleep_poll partial tuple through Wait() → lifecycle.
			// Complete (failure_reason=sleep_poll via failureReasonClass).
			if stPoll, ok := s.sessionPollLoopFor(tickID); ok && (gwErr != nil || resp == nil) {
				log.Printf("POLL-LOOP: %s tick=%s guard cancel recorded — confirmed span %ds (reason %s)",
					project.Name, tickID, stPoll.silenceS, stPoll.reason)
				// Consume the guard marker: CancelTickSession stamped
				// guardAbortedTicks on the way to the cancel, and this
				// return path skips the guard's own consume site — an
				// unconsumed entry would leak the map and could mislabel a
				// later retry of the same tick id.
				s.guardAborted(tickID)
				commits, files := s.measureProjectWindowForTick(project, tickID, reqStart, s.clock().Now())
				return &SpawnedTick{
					TickID:        tickID,
					Project:       project.Name,
					SessionID:     tickID,
					Started:       reqStart,
					Deliver:       project.Deliver,
					DeliverMode:   project.DeliverMode,
					spawner:       s,
					completed:     false,
					completeAt:    s.clock().Now(),
					gwFailErr:     sessionPollLoopError(fmt.Sprintf("%ds", stPoll.silenceS)),
					gwTickTimeout: true,
					gwPartial:     stPoll,
					gwAttempts:    traceAttempts(),
					model:         model,
					provider:      provider,
					rate:          rate,
					workdir:       project.Workdir,
					reqStart:      reqStart,
					Trigger:       "prompt",
					gwFailCounted: true,
					gwFailCommits: commits,
					gwFailFiles:   files,
				}, nil
			}
			// SCHED-GAP-1707: the session-silence watchdog cancelled this
			// session. Consume the verdict exactly once (the guard's
			// consume-once contract) and record the kill BEFORE the tick
			// deadline classification below can read it as tick_deadline —
			// the watchdog is the terminal statement about this row. Act
			// only when the POST did not complete (a cancel that races a
			// finished turn leaves the tick its own honest outcome). The
			// verdict rides SpawnedTick.silenceKill into Wait(), which
			// yields TickTimeout carrying the session_silent partial tuple
			// through lifecycle.Complete.
			if stSilence, ok := s.sessionSilenceFor(tickID); ok && (gwErr != nil || resp == nil) {
				log.Printf("SESSION-SILENCE: %s tick=%s watchdog cancel recorded — quiet %ds (reason %s)",
					project.Name, tickID, stSilence.silenceS, stSilence.reason)
				// Consume the guard marker too: CancelTickSession stamped
				// guardAbortedTicks on the way to the cancel, and this
				// return path skips the guard's own consume site — an
				// unconsumed entry would leak the map and could mislabel a
				// later retry of the same tick id.
				s.guardAborted(tickID)
				commits, files := s.measureProjectWindowForTick(project, tickID, reqStart, s.clock().Now())
				return &SpawnedTick{
					TickID:        tickID,
					Project:       project.Name,
					SessionID:     tickID,
					Started:       reqStart,
					Deliver:       project.Deliver,
					DeliverMode:   project.DeliverMode,
					spawner:       s,
					completed:     false,
					completeAt:    s.clock().Now(),
					gwFailErr:     sessionSilentError(fmt.Sprintf("%ds", stSilence.silenceS)),
					gwTickTimeout: true,
					gwPartial:     stSilence,
					gwAttempts:    traceAttempts(),
					model:         model,
					provider:      provider,
					rate:          rate,
					workdir:       project.Workdir,
					reqStart:      reqStart,
					Trigger:       "prompt",
					gwFailCounted: true,
					gwFailCommits: commits,
					gwFailFiles:   files,
				}, nil
			}
			// SCHED-GAP-1674: the builder no-artifact guard cancelled this
			// session. Consume the marker exactly once; act on it only when
			// the POST did not complete (a cancel that races a finished turn
			// leaves the tick its own honest outcome). The guard's terminal
			// verdict rides SpawnedTick.guardAbort into Wait() — never the
			// exec fallback (the session is dead by our own decision), never
			// a transport-class failure (the harness aborted it, not the
			// gateway), and the row closes outcome='aborted:no_artifact'
			// through lifecycle.Complete.
			guardFired := s.guardAborted(tickID)
			if guardFired && (gwErr != nil || resp == nil) {
				log.Printf("BUILDER-GUARD: %s tick=%s session cancelled — recording outcome %s",
					project.Name, tickID, AbortOutcomeValue)
				// Pre-count git work in the tick window (SCHED-GAP-119
				// rule): a cancelled turn may have committed mid-window,
				// and the guard-aborted row must keep those commits instead
				// of zero-accounting them.
				gCommits, gFiles := s.measureProjectWindowForTick(project, tickID, reqStart, s.clock().Now())
				return &SpawnedTick{
					TickID:        tickID,
					Project:       project.Name,
					SessionID:     tickID,
					Started:       reqStart,
					Deliver:       project.Deliver,
					DeliverMode:   project.DeliverMode,
					spawner:       s,
					completed:     false,
					completeAt:    s.clock().Now(),
					guardAbort:    true,
					workdir:       project.Workdir,
					reqStart:      reqStart,
					Trigger:       "prompt",
					gwFailCommits: gCommits,
					gwFailFiles:   gFiles,
				}, nil
			}
			if guardFired {
				log.Printf("BUILDER-GUARD: %s tick=%s cancel raced a completed turn — tick keeps its own outcome", project.Name, tickID)
			}
			if gwErr == nil && resp != nil {
				atomic.AddInt64(&s.spawnCountHTTP, 1)
				text := resp.ExtractText()
				now := s.clock().Now()

				// SCHED-GAP-079: a gateway 2xx is NOT automatically a
				// completed tick. The gateway accepted the request, but a
				// response whose status is an explicit failure, or that
				// carries neither output text nor a persisted session id
				// (zero-output-with-no-session), is a FAILED tick — recording
				// it completed/committed would be a false success (heading-sync
				// field test 10:06Z 2026-08-28). Gate rule:
				//   (a) explicit failure statuses always fail;
				//   (b) empty output AND empty session id fails (a tool-only
				//       tick has a real resp.ID and stays completed — NEVER
				//       gate on output length alone);
				//   (c) everything else stays completed.
				failureStatuses := map[string]bool{
					"failed":                     true,
					"session_persistence_failed": true,
					"error":                      true,
					"cancelled":                  true,
					"timeout":                    true,
				}
				// SCHED-GAP-102: a gateway 2xx response with zero tokens AND
				// empty output text is a provider-instant-death (auth
				// rejection, "No usable credentials", etc.) — the LLM was
				// never invoked. Even though resp.ID may be non-empty
				// (placeholder), no work was done. Classify as failed to
				// prevent phantom greens from masking outages.
				zeroTokens := resp.Usage.InputTokens == 0 && resp.Usage.OutputTokens == 0
				// SCHED-GAP-205: a completed response that carries NO
				// assistant output item while billing non-zero output
				// tokens is a provider that charged for work and never
				// produced a real assistant message. The OutputTokens>0
				// guard keeps this arm a strict superset of 102: 0/0
				// stays 102's instant-death domain, 205 catches the
				// billed-but-empty shape.
				zeroAssistant := resp.Status == "completed" &&
					!resp.HasAssistantMessage() &&
					resp.Usage.OutputTokens > 0
				failed := failureStatuses[resp.Status] ||
					(strings.TrimSpace(text) == "" && resp.ID == "") ||
					(zeroTokens && strings.TrimSpace(text) == "") ||
					zeroAssistant
				if failed {
					var errText string
					switch {
					case resp.Error != nil && resp.Error.Message != "":
						errText = fmt.Sprintf("gateway response %s (len=%d): %s", resp.Status, len(text), resp.Error.Message)
					case failureStatuses[resp.Status]:
						errText = fmt.Sprintf("gateway response %s (len=%d): no error detail", resp.Status, len(text))
					case zeroTokens && strings.TrimSpace(text) == "" && resp.ID != "":
						// SCHED-GAP-102: non-failure status, non-empty
						// (placeholder) session id, but the LLM was never
						// invoked — the auth-death shape.
						errText = "provider instant-death (0 tokens, empty output) — likely auth rejection"
					case zeroAssistant:
						// SCHED-GAP-205: non-zero token usage but no
						// assistant message in the output — billed work
						// with no real response.
						errText = "zero assistant output with non-zero token usage (provider produced no real response)"
					default:
						// Empty-output-AND-empty-session rule: name the
						// missing session so the row is diagnosable.
						errText = fmt.Sprintf("gateway response %s (len=%d): no session persisted and no output text", resp.Status, len(text))
					}
					log.Printf("GATEWAY FAIL: %s tick=%s status=%s — recorded failed: %s", project.Name, tickID, resp.Status, errText)
					// TASK-ROUTER-002: the pair produced a failed session —
					// cool it so the breaker stops routing it to heads.
					// SCHED-GAP-17091: this envelope carries only the error
					// TEXT (no *GatewayStatusError), and the pre-fix reason
					// "gateway response <status>" was body-blind — a no-hops
					// session failure charged the pair for the gateway's own
					// routing verdict. Route the detail through the same
					// predicate as the terminal site: a routing/gateway-
					// internal outcome opens ZERO pairs and gets the
					// ladder-empty diagnostic instead; anything else charges
					// exactly as before.
					respErrDetail := ""
					if resp.Error != nil {
						respErrDetail = resp.Error.Message
					}
					if gatewayTextIsRoutingOutcome(respErrDetail) {
						s.noteLadderEmptyRefusal(project.Name, tickID, provider, model, respErrDetail)
					} else {
						s.recordCircuitFailure(provider, model, "gateway response "+resp.Status)
					}
					s.noteSpawnFailure(project.Name)
					// Corruption / session-persistence failures are fleet-wide
					// signals (gateway state.db broken, sessions not landing):
					// surface a HIGH event with tick id + project immediately.
					if s.events != nil && (strings.Contains(errText, "session_persistence_failed") || strings.Contains(errText, "database disk image is malformed")) {
						s.events.Emit(context.Background(), SeverityHigh, "spawn",
							"gateway tick recorded failed: "+resp.Status, map[string]any{
								"project": project.Name,
								"tick_id": tickID,
								"error":   errText,
							})
					}
					// Return a NON-completed tick: Wait() yields TickFailed and
					// slot_pool's existing lifecycle.Complete path persists
					// status=failed / outcome=failed / error=<gateway text>.
					// Do NOT increment spawnCountHTTP beyond the one above and
					// do NOT reset consecutive_failures — this is a failure.
					return &SpawnedTick{
						TickID:      tickID,
						Project:     project.Name,
						SessionID:   tickID, // placeholder — no real session persisted
						Started:     reqStart,
						Deliver:     project.Deliver,
						DeliverMode: project.DeliverMode,
						spawner:     s,
						completed:   false,
						completeAt:  now,
						gwFailErr:   errText,
						gwAttempts:  traceAttempts(),
						usage:       resp.Usage,
						model:       model,
						provider:    provider,
						rate:        rate,
						workdir:     project.Workdir,
						reqStart:    reqStart,
						Trigger:     "prompt",
					}, nil
				}

				// SCHED-GAP-1641: a COMPLETED response whose trace carries the
				// one-shot instant-turn fingerprint (few events, tiny output,
				// present usage) is NOT a healthy tick. Route it through the
				// existing 079 failed-tick machinery: the error column carries
				// the GatewayInstantTurnSentinel marker, failure_reason stamps
				// instant_turn, and the WARN below is the operator signal —
				// the 2026-09-25 burst served 241 such ticks in one hour while
				// every healthy surface stayed green. The raw trace row is
				// untouched (logPOSTTrace already persisted it above).
				//
				// Ordered AFTER the fail arms so real failures keep their own
				// classes, and BEFORE consecutive_failures reset — an instant
				// turn is not a demonstrated good tick.
				if resp != nil && isInstantOneShotTurn(postTrace) {
					errText := fmt.Sprintf("%s (events=%d, tokens_out=%d, tokens_in=%d): failed after %d event(s) — accounted non-healthy (SCHED-GAP-1641; burst evidence 2026-09-25)",
						GatewayInstantTurnSentinel, postTrace.Events, postTrace.TokensOut, postTrace.TokensIn, postTrace.Events)
					log.Printf("WARN: GATEWAY INSTANT TURN: %s tick=%s events=%d tokens_out=%d tokens_in=%d — recorded failed, not committed: %s",
						project.Name, tickID, postTrace.Events, postTrace.TokensOut, postTrace.TokensIn, errText)
					return &SpawnedTick{
						TickID:      tickID,
						Project:     project.Name,
						SessionID:   tickID, // placeholder — the real session id stays on the intact trace row
						Started:     reqStart,
						Deliver:     project.Deliver,
						DeliverMode: project.DeliverMode,
						spawner:     s,
						completed:   false,
						completeAt:  now,
						gwFailErr:   errText,
						gwAttempts:  traceAttempts(),
						usage:       resp.Usage,
						model:       model,
						provider:    provider,
						rate:        rate,
						workdir:     project.Workdir,
						reqStart:    reqStart,
						Trigger:     "prompt",
					}, nil
				}

				// SCHED-GAP-1688: end-of-tick hook. A completed turn that
				// landed ZERO artifacts (no commits, no changed files in the
				// tick window) gets ONE bounded follow-up turn fired into
				// THIS SAME live session (ctx is still alive): do the work
				// now, or leave a written, stored reason. Off by default. The
				// extra turn is never counted as work — the tick's outcome is
				// still decided by the artifacts re-measured after it in
				// Wait(), so an explained idle tick stays an idle tick.
				if s.resolveIdleIntervention(project) && s.gateway != nil {
					if c0, f0 := s.measureProjectWindowForTick(project, tickID, reqStart, s.clock().Now()); c0 == 0 && f0 == 0 {
						log.Printf("IDLE-INTERVENTION: %s tick=%s zero artifacts — firing ONE bounded in-session turn", project.Name, tickID)
						ivCtx, ivCancel := context.WithTimeout(ctx, idleInterventionTimeout)
						_, _, ierr := gwClient.SendResponseStream(ivCtx,
							idleInterventionPrompt(project.Name, tickID, project.Workdir),
							model, provider, endpoint.Key, tickID, idleInterventionTimeout)
						ivCancel()
						if ierr != nil {
							log.Printf("IDLE-INTERVENTION: %s tick=%s follow-up turn error (ignored; tick outcome unchanged): %v",
								project.Name, tickID, ierr)
						}
					}
				}
				// SCHED-GAP-1682: the commit trigger's AFTER capture and the
				// lane-class verdict. Runs while the session ctx is alive so
				// the enforcement branch can re-enter the SAME session; a
				// satellite's (or override-permitted) no-op closes clean with
				// the noop_allowed event, a foreman's gets noop_flag=1 plus
				// the do-it-or-explain re-entry. Best-effort: the verdict
				// never changes the tick's outcome.
				s.closeNoopVerdict(gwClient, ctx, project, tickID,
					noopPreCommit, noopPreBranch, noopPreBoard, model, provider, endpoint.Key)
				// NOTE: tick completion is handled by slot_pool → lifecycle.Complete
				// (correct columns + outcome CHECK). The legacy direct UPDATE here was
				// removed in GAP-002 — it referenced non-existent columns
				// (finished_at, output) and outcome='ok' violated the ticks CHECK, so
				// it silently no-oped on every run.
				// S-GAP-001: a successful spawn also resets the consecutive-failure
				// backoff counter. SCHED-GAP-060: last_tick_started is NO longer
				// written here — it was stamped at spawn time above (writing the
				// completion moment here corrupted the API field).
				// SCHED-GAP-1641: an instant one-shot turn is not a demonstrated
				// good tick — leave the backoff counter alone (same posture as
				// failed/deferred ticks; the next REAL completion clears it).
				if !isInstantOneShotTurn(postTrace) {
					_, _ = s.db.Exec(`UPDATE projects SET consecutive_failures = 0 WHERE name = ?`,
						project.Name)
				}
				// GAP-050: a successful gateway spawn resets the per-project
				// consecutive-drop counter (the next drop restarts at 1).
				s.resetGatewayDrops(project.Name)

				// TASK-ROUTER-002: the pair that ACTUALLY ran succeeded —
				// close its circuit (record-success is a no-op for pairs
				// with no recorded failures; fire-and-forget).
				s.recordCircuitSuccess(provider, model)

				// S-GAP-003: persist the REAL gateway session id (resp.ID);
				// fall back to the placeholder tick id when the gateway
				// returns none, so the row never goes back to NULL.
				sessionID := resp.ID
				if sessionID == "" {
					sessionID = tickID
				}
				// SCHED-GAP-079: a completed tick with empty text but a REAL
				// persisted session (tool-only tick — DuckBrain writes etc.)
				// is legitimately completed; surface it as INFO so it is
				// distinguishable from the zero-output-no-session failures.
				if strings.TrimSpace(text) == "" && s.events != nil {
					s.events.Emit(context.Background(), SeverityInfo, "spawn",
						"gateway tick completed with no text output (tool-only)", map[string]any{
							"project":    project.Name,
							"tick_id":    tickID,
							"session_id": sessionID,
						})
				}
				log.Printf("GATEWAY: %s tick=%s tokens=%d/%d attempts=%d",
					project.Name, tickID, resp.Usage.InputTokens, resp.Usage.OutputTokens, traceAttempts())
				return &SpawnedTick{
					TickID:      tickID,
					Project:     project.Name,
					SessionID:   sessionID,
					Started:     reqStart, // SCHED-GAP-029: use request start, not completion
					Deliver:     project.Deliver,
					DeliverMode: project.DeliverMode,
					Output:      *bytes.NewBufferString(text),
					spawner:     s,
					completed:   true,
					completeAt:  now,
					gwAttempts:  traceAttempts(),
					// SCHED-GAP-029: carry real usage + context for outcome metrics.
					usage:    resp.Usage,
					model:    model,
					provider: provider,
					rate:     rate, // SCHED-GAP-078: router PUBLIC price for the pair that ran
					workdir:  project.Workdir,
					reqStart: reqStart,
					// Gateway spawns are always prompt-based (Bane 2026-08-27).
					Trigger: "prompt",
					// SCHED-GAP-1655: zero-tool-call detection at the ONE
					// site where the terminal envelope and the merged SSE
					// trace are both in scope. A completed session with no
					// tool-call item and no observed tool event is the
					// "lane had nothing to do" signature; Wait()'s
					// completed branch turns this into outcome='no_work'.
					zeroTools: zeroToolSession(resp, postTrace),
					// SCHED-GAP-16947: the effective session wall, so Wait's
					// completed outcome carries TickOutcome.Deadline and
					// lifecycle.Complete's liveness rule can catch a verdict
					// that arrived past the wall (a gateway response is NOT
					// bounded by the exec path's kill timer — the measured
					// 96/473 overruns landed exactly here).
					tickTimeout: effectiveTimeout,
					// SCHED-GAP-16947: no `usage` object in the terminal
					// envelope means the token figures are ABSENT, not zero —
					// carry the explicit-unavailable mark instead of letting
					// 0/0 read as a measured silent session.
					usageUnavailable: usageUnavailableMark(resp),
				}, nil
			}
			// SCHED-GAP-1687: the pre-classification "GATEWAY FAIL … falling
			// back to exec.Command" line that used to sit here is GONE — it
			// fired on EVERY gateway failure before the branches below chose
			// the real outcome, naming an exec fallback this deployment never
			// takes (--no-exec-fallback DEFAULT true) and one the SCHED-GAP-117
			// early return below never reaches even with the flag off (15 live
			// occurrences on 2026-09-30, every one followed by FAIL, 9 by
			// DEFERRED, not one exec). Each branch now logs its own truth:
			// GATEWAY STALLED / GATEWAY KEY REJECTED / TIMEOUT / DEFERRED /
			// the SKIPPED drop; the "falling back to exec" wording lives ONLY
			// at the exec.Command call site below, where it is true.
			// sgap1687_gatewayfail_wording_test.go pins all four arms.
			// SCHED-GAP-117: the per-turn deadline tripped while the tick
			// deadline is still alive — the gateway POST made zero progress
			// for gatewayResponseTimeout (the measured hang: a wedged
			// /v1/responses consuming the whole 7200s slot with zero tool
			// calls ever running). Classify as a STALLED failure, not a
			// tick-timeout: the row lands status=failed with a
			// "stalled: no progress" error through the existing
			// lifecycle.Complete path, and the slot frees ~90 minutes early
			// at the default pair (30m per-turn vs 2h tick). Exec fallback is
			// deliberately SKIPPED: the gateway session may still be alive
			// server-side (its /v1/responses handler has no abort contract),
			// so an exec re-spawn would double-run the foreman on one repo.
			// The next eval's normal cooldown re-arms the project — same
			// recovery contract as TickTimeout ("no timeout backoff"), and
			// the pair's circuit breaker gets its cooldown from
			// recordCircuitFailure below.
			if turnStalled {
				// SCHED-GAP-1687: this line is the branch's OWN announcement —
				// the pre-classification "falling back to exec" line is gone,
				// and this early return never execs (see the SKIPPED-block
				// comment below for the double-run rationale), so the wording
				// names the real outcome (stalled failure) and carries the
				// gateway error text the old FAIL line used to relay.
				log.Printf("GATEWAY STALLED: %s tick=%s turn deadline %v exceeded (tick deadline %v still alive) — recording stalled failure: %v",
					project.Name, tickID, effectiveTurnDeadline, effectiveTimeout, gwErr)
				// SCHED-GAP-1755: the contract text now carries the EFFECTIVE
				// per-turn deadline — the namespace override when one is armed,
				// the global knob otherwise — so the census's class text and the
				// row's own telemetry agree on the value that fired.
				stallErr := fmt.Sprintf("stalled: no progress for %v (gateway /v1/responses per-turn deadline; tick timeout %v)",
					effectiveTurnDeadline, effectiveTimeout)
				// SCHED-GAP-119: preserve the REAL gateway session id on the
				// stalled row (the SSE X-Hermes-Session-Id header, else the
				// tick-id placeholder) and count the work the turn actually
				// landed — the 2026-09-15 16:26 hermes-dagger tick committed
				// e87d709+c27d5c3 mid-window yet was recorded with
				// commits=0/tokens=0 (zero-accounted silent loss). The session
				// link lets GAP-079 reconciliation re-attach usage later.
				stallSessionID := tickID
				if postTrace != nil && postTrace.SessionID != "" {
					stallSessionID = postTrace.SessionID
				}
				stallCommits, stallFiles := s.measureProjectWindowForTick(project, tickID, reqStart, s.clock().Now())
				if s.events != nil {
					s.events.Emit(context.Background(), SeverityHigh, "spawn",
						"gateway turn stalled — tick failed before tick-timeout", map[string]any{
							"project":         project.Name,
							"tick_id":         tickID,
							"turn_deadline_s": int(effectiveTurnDeadline.Seconds()),
							"tick_timeout_s":  int(effectiveTimeout.Seconds()),
							"error":           stallErr,
						})
				}
				// TASK-ROUTER-002: cool the pair that hung (unless the 401/403
				// path already recorded it — a hang is never a 401/403, so
				// circuitFailureRecorded is false here, but the guard keeps the
				// invariant explicit).
				if !circuitFailureRecorded {
					s.recordCircuitFailure(provider, model, "gateway turn stalled")
				}
				s.noteSpawnFailure(project.Name)
				// Return a NON-completed tick: Wait() yields TickFailed and
				// slot_pool's existing lifecycle.Complete path persists
				// status=failed / outcome=failed / error=stallErr.
				return &SpawnedTick{
					TickID:      tickID,
					Project:     project.Name,
					SessionID:   stallSessionID, // SCHED-GAP-119: real session id when observed
					Started:     reqStart,
					Deliver:     project.Deliver,
					DeliverMode: project.DeliverMode,
					spawner:     s,
					completed:   false,
					completeAt:  s.clock().Now(),
					gwFailErr:   stallErr,
					gwAttempts:  traceAttempts(),
					model:       model,
					provider:    provider,
					rate:        rate,
					workdir:     project.Workdir,
					reqStart:    reqStart,
					Trigger:     "prompt",
					// SCHED-GAP-119: pre-counted work so the failed row keeps
					// its commits/files even though no gateway usage arrived.
					gwFailCounted: true,
					gwFailCommits: stallCommits,
					gwFailFiles:   stallFiles,
				}, nil
			}
			// TASK-ROUTER-002: the attempted pair failed (timeout, HTTP
			// error, gateway failure) — record it so the breaker cools it
			// across ticks. The 401/403 path already recorded the primary
			// pair before its retry hop, so skip it here (a double
			// record-failure would double the cooldown).
			// SCHED-GAP-17091: the charge decision goes through the classifier
			// — a router_refusal (the 503 no-hops empty-ladder verdict the
			// chain walk itself produced) and a gateway_internal shape (drain,
			// OOM-kill) are GATEWAY state, never provider-health evidence: the
			// 2026-11-30 storm opened 102 pairs / 139 failed ticks because
			// everything-but-429 was charged body-blind. Those classes open
			// ZERO pairs and emit one ladder-empty diagnostic instead.
			class := ClassifyGatewayError(gwErr)
			if !circuitFailureRecorded && gatewayErrorClassChargesPair(class) {
				s.recordCircuitFailure(provider, model, "gateway failure: "+gwErr.Error())
			} else if !circuitFailureRecorded && class != GatewayErrClassRateLimited429 {
				// 429 keeps its silent skip (pacing has its own event at the
				// drop site); a refusal / gateway-internal verdict gets the
				// ladder-empty diagnostic so a fresh empty-ladder condition is
				// visible without grepping the shared circuit state file.
				s.noteLadderEmptyRefusal(project.Name, tickID, provider, model, gwErr.Error())
			}
			// SCHED-GAP-079: when the gateway wraps a session failure in the
			// response error envelope, gateway_client.go (read-only) classifies
			// it as a transport error BEFORE the completion gate — the text
			// still lands in the tick error (slot_pool persists Spawn's error),
			// and the HIGH event below keeps the fleet-wide signal (gateway
			// state.db corruption, sessions not persisting) visible with tick
			// id + project on this path too. It only fires when exec fallback
			// continues the tick — a DROPPED tick gets its single per-drop
			// event from recordGatewayDrop instead (GAP-050), whose details
			// carry the same corruption text.
			// GAP-035: an AUTH rejection is terminal. Falling back to exec
			// would silently mask a key regression and keep flooding the
			// fleet with disguised failures — fail fast with a classified
			// error + HIGH event instead, regardless of the no-exec-fallback
			// flag (which only governs transient gateway errors).
			if errors.Is(gwErr, ErrGatewayKeyRejected) {
				return nil, s.gatewayKeyRejected(project.Name, tickID, gwErr)
			}
			if s.noExecFallback {
				// SCHED-GAP-203: a TRANSIENT gateway blip is a DEFERRAL, not a
				// lane failure. Everything classified ErrGatewayTransient —
				// including the two shapes measured on the live daemon
				// (a refused dial, and an SSE stream that ended without a
				// terminal event) — used to fall through to the drop below:
				// the tick was booked status=failed with the wrapper text
				// "gateway unreachable and exec fallback disabled: …", which
				// burns a pick, a slot and a cooldown, pollutes the project's
				// failure rate (--auto-disable-failure-rate), and moved
				// deferrals_total not at all while the gate reported itself
				// armed and healthy. The blip is now counted where the gate
				// counts deferrals and the tick lands TickDeferred.
				//
				// Placement is load-bearing, in this order:
				//   1. the ErrGatewayKeyRejected check ABOVE — an auth
				//      rejection is terminal (GAP-035) and must keep failing;
				//   2. this branch INSIDE the noExecFallback block — with exec
				//      fallback ENABLED a blip is still rescued by a local
				//      process (pre-203 behaviour, byte-identical), because
				//      deferring there would silently drop a tick the box
				//      could have run;
				//   3. before noteSpawnFailureClassed/recordGatewayDrop below,
				//      which must not see a deferral at all.
				//
				// The predicate is gatewayTransientBlip, NOT
				// errors.Is(gwErr, ErrGatewayTransient): the dial-refused
				// shape (5 of the row's 9 measured ticks) is a *url.Error and
				// is NOT wrapped in ErrGatewayTransient, while our own
				// deadline expiries and HTTP 5xx refusals ARE in the retryable
				// set but are not blips. See its doc for the full split.
				// SCHED-GAP-1684: a self-timeout must not read as a gateway
				// blip. When OUR OWN deadline tore the POST down, the SSE
				// reader reports that shape as ErrTickDeadlineExceeded, and
				// the tick must land TickTimeout with the wall named in the
				// reason; everything else keeps the SCHED-GAP-203 deferral
				// byte-for-byte.
				// SCHED-GAP-1693: the error class alone is authoritative —
				// do NOT gate it on ctx.Err()==DeadlineExceeded. The ctx
				// flag at this site is an ORDERING ACCIDENT: the POST
				// closure's deferred cancel() has already run by now, so
				// ctx reads context.Canceled whenever the session wall is
				// still alive, and the deadline that minted the sentinel
				// can be any teardown INSIDE the call (e.g. the gateway
				// client's own http.Client timeout — the read ends
				// DeadlineExceeded-Is while the session ctx is untouched).
				// Requiring the flag re-booked 34 of 50 wall kills on
				// 2026-09-30/10-01 as failed/gateway_transport through the
				// drop wrapper below while session readbacks showed active
				// work. What makes the class alone safe lives at the
				// SOURCE: the sentinel is minted only by our own deadline
				// teardown (gateway_stream.go — the SSE read ended
				// DeadlineExceeded-Is) and never wraps a genuine transport
				// failure, so a DeadlineExceeded that raced a real drop
				// still defers — this branch reclassifies OUR wall, not
				// every error that happens to share a deadline with a drop.
				if errors.Is(gwErr, ErrTickDeadlineExceeded) {
					td := s.tickDeadlineTimeout(project, tickID, gwErr, reqStart, effectiveTimeout, model, provider, rate, postTrace)
					// SCHED-GAP-1681: carry the POST count onto the timeout
					// row so ticks.attempts records what the wall consumed.
					td.gwAttempts = traceAttempts()
					return td, nil
				}
				// SCHED-GAP-1654: classify the refusal that is about to cost
				// this tick its run — 503 (drain/unavailable), 429 (rate
				// limited) and a refused dial all land here, and until this
				// row the events table could not tell them apart (or, for the
				// refused-dial deferral below, could not see the loss at all
				// in the availability vocabulary). Placement is load-bearing:
				// AFTER the key-rejected / stall / deadline branches (those
				// are different classes) and BEFORE the drop/deferral
				// branches, so ONE event covers both outcomes of a genuine
				// availability refusal and a rescued tick is never counted.
				// ClassifyGatewayError returns "" for anything outside the
				// three classes, so this is a no-op for every other failure.
				s.noteGatewayAvailabilityError(project.Name, tickID, gwErr)
				// SCHED-GAP-17038: DELIVERY OBSERVATION at the retry-exhaustion
				// outcome. The merged per-tick trace accumulated every attempt's
				// SSE event count (mergePostTrace), so postTrace.Events > 0 means
				// the tick's gateway session DELIVERED — it streamed real output
				// (a delta, a tool item, any non-keepalive event) before the
				// transient failure exhausted its bounded retries. Record the
				// fact on the tick row (the marker rides the error text both
				// outcomes persist) and arm the same-tick-id respawn guard.
				// Scope is deliberate: only THESE exhaustion outcomes mark — a
				// delivered tick that RECOVERED inside the retry loop completes
				// normally (GAP-080 unchanged, no mark), and a never-delivered
				// exhaustion arms nothing. On the per-turn-deadline-disabled
				// path (GAP-117 knob off / namespace-exempt) no watch counts
				// events, delivery is unobservable there, and GAP-080 behavior
				// is byte-identical (never-delivered semantics).
				deliveredEvents := 0
				if postTrace != nil {
					deliveredEvents = postTrace.Events
				}
				if deliveredEvents > 0 {
					s.delivered.mark(tickID, deliveredEvents, s.clock().Now())
					log.Printf("%s: %s tick=%s gateway session streamed %d event(s) before the transient failure exhausted its retries — recording delivered-once and refusing any same-tick-id respawn (SCHED-GAP-17038)",
						GatewayDeliveredSentinel, project.Name, tickID, deliveredEvents)
				}
				if gatewayTransientBlip(gwErr) {
					td := s.transientGatewayDeferral(project, tickID, gwErr, reqStart, model, provider, rate)
					// SCHED-GAP-1681: a deferral that exhausted its retries
					// records every attempt (ticks.attempts) — the honest
					// "we tried N+1 times" evidence for the next wake.
					td.gwAttempts = traceAttempts()
					// SCHED-GAP-17038: the deferral reason is the row's error
					// text (Wait() → TickDeferred → lifecycle.Complete), so the
					// delivered-once fact lands on ticks.error itself.
					if deliveredEvents > 0 {
						td.gwDeferReason += " " + deliveredOnceMark(deliveredEvents)
					}
					return td, nil
				}
				// SCHED-GAP-1687: this SKIPPED line is the drop's OWN
				// announcement now — the pre-classification "GATEWAY FAIL …
				// falling back to exec" line above this block is gone, so the
				// drop wording carries the gateway error text it used to relay.
				log.Printf("SKIPPED: %s tick=%s exec fallback disabled, dropping tick: %v", project.Name, tickID, gwErr)
				// SCHED-GAP-143: classify against the GATEWAY error itself,
				// never the wrapper text below — the wrapper ("gateway
				// unreachable and exec fallback disabled: ...") would make
				// EVERY failure here look transport-class, including a
				// project-side one whose detail happens to ride a 5xx body.
				s.noteSpawnFailureClassed(project.Name, gwErr.Error())
				// GAP-050: every gateway-failed spawn drop emits exactly ONE
				// HIGH spawn event (component 'spawn', details carrying
				// project, tick_id and the gateway error text) and advances
				// the per-project consecutive-drop counter, alerting at >=2
				// consecutive drops. Previously this path dropped ticks
				// SILENTLY (log line + consecutive_failures bump only), so
				// fleet-wide sync death from a corrupt gateway state.db went
				// unnoticed. Auth rejections never reach this block — they
				// stay terminal on GAP-035 above and never touch the counter.
				s.recordGatewayDrop(project.Name, tickID, gwErr)
				dropErr := fmt.Errorf("%s and exec fallback disabled: %w (no local harness spawn was attempted; this drop is classified harness-side and excluded from the lane's failure rate. Operator: check the configured gateway and schedulerd logs for the gateway POST error, then retry after it recovers)", gatewayDropLabel(gwErr), gwErr)
				// SCHED-GAP-17038: the drop error is the text slot_pool books
				// into ticks.error (completeTick → outcome.Error), so a
				// delivered session's drop carries the delivered-once marker
				// on the row itself.
				if deliveredEvents > 0 {
					dropErr = fmt.Errorf("%w %s", dropErr, deliveredOnceMark(deliveredEvents))
				}
				return nil, dropErr
			}
			if s.events != nil && (strings.Contains(gwErr.Error(), "database disk image is malformed") || strings.Contains(gwErr.Error(), "session_persistence_failed")) {
				s.events.Emit(context.Background(), SeverityHigh, "spawn",
					"gateway tick recorded failed: session error", map[string]any{
						"project": project.Name,
						"tick_id": tickID,
						"error":   gwErr.Error(),
					})
			}
			// SCHED-GAP-1687: the REAL exec fallback. This is the only path
			// that runs exec.Command, so this is the only place the "falling
			// back to exec.Command" wording may appear — the old
			// pre-classification line above the branchy outcomes fired it on
			// every gateway failure. Reached only when fallback is enabled
			// and no classified branch (stalled / key-rejected / deadline /
			// transient blip / drop) already returned.
			log.Printf("GATEWAY FAIL: %s tick=%s error=%v — falling back to exec.Command", project.Name, tickID, gwErr)
		}

		// SCHED-GAP-074: the exec fallback cannot carry the tick id as a
		// session key — the CLI derives its own session identity. The
		// prompt's "[Scheduler tick: <id>]" prefix remains the linkage
		// marker for exec-spawned sessions (same as historical gateway
		// ticks), which is acceptable: exec fallback is disabled by default
		// (--no-exec-fallback) and only ever fires when the gateway is
		// unreachable, i.e. no /v1/responses row exists to lose.
		args := []string{
			"chat", "-q", prompt,
			"-m", model,
			"--provider", provider,
			"-s", "coding-hermes-foreman",
			"-s", "coding-hermes-board",
			"-s", "coding-hermes-model-router",
			"-s", "coding-hermes-never-done",
			"-s", "coding-hermes-specs",
			"-s", "coding-hermes-testing",
			"-s", "coding-hermes-middle-out",
			"-s", "systematic-debugging",
			"-s", "trust-but-verify",
			"-s", "reality-validation",
			"-s", "github-pr-workflow",
			"-s", "github-repo-management",
			"-s", "claude-design",
			"-s", "popular-web-designs",
			"-s", "hilo-usage",
			"-s", "gitreins",
			"-s", "off-by-one",
			"--ignore-rules", "-Q",
		}

		cmd = project.withLoadPriority(exec.Command("hermes", args...))
		cmd.Dir = project.Workdir
		cmd.Env = append(os.Environ(),
			"HERMES_HOME="+s.foremanHome,
			"CODING_HERMES_TICK="+tickID,
			"CODING_HERMES_SOURCE=scheduler",
			"CODING_HERMES_PROJECT="+project.Name,
		)
	}

	// Count the spawn method for /api/v1/health (spawns_exec). Custom-command
	// spawns (tests/probes) are exec spawns too — the HTTP path returned
	// above, so reaching here always means an exec spawn (GAP-049).
	atomic.AddInt64(&s.spawnCountExec, 1)

	// INT-CI-005: create the stdout pipe MANUALLY instead of cmd.StdoutPipe().
	// StdoutPipe registers its read end in os/exec's parentIOPipes, and
	// cmd.Wait() closes every parentIOPipes entry the moment the process is
	// reaped (os/exec exec.go: closeDescriptors(c.parentIOPipes)) — racing
	// the stdout scanner goroutine below. For a child that writes one short
	// line and exits (echo), Wait can reap + close before the scanner's
	// first Read lands: the scanner then wakes on os.ErrClosed with ZERO
	// bytes delivered (a pipe close does not flush buffered data to the
	// reader), st.Output stays empty, and the SCHED-GAP-081 drain window in
	// Wait() never sees the data because scanDone closed instantly. This is
	// the ~6/20 CI flake in TestSpawn_MemLimitUnderLimitSpawnRunsUnchanged
	// and the real mechanism behind SCHED-GAP-081's daily "file already
	// closed" WARNs + truncated captures. os/exec's own contract says it is
	// incorrect to call Wait before all reads from the pipe have completed,
	// but Wait is also our process-exit signal — so the read end must simply
	// not belong to Wait. With cmd.Stdout set to an *os.File, exec passes
	// the write end straight through to the child (no copy goroutine,
	// nothing added to parentIOPipes); the parent closes its write-end copy
	// right after Start so EOF semantics are unchanged.
	stdoutRead, stdoutWrite, err := os.Pipe()
	if err != nil {
		s.noteSpawnFailure(project.Name)
		s.recordCircuitFailure(provider, model, "exec stdout pipe error")
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	cmd.Stdout = stdoutWrite
	stderr, err := cmd.StderrPipe()
	if err != nil {
		s.noteSpawnFailure(project.Name)
		_ = stdoutRead.Close()
		_ = stdoutWrite.Close()
		s.recordCircuitFailure(provider, model, "exec stderr pipe error")
		return nil, fmt.Errorf("stderr pipe: %w", err)
	}
	// SCHED-GAP-201: Setpgid (own process group per scheduler-owned worker)
	// is a Linux-only SysProcAttr field — the platform split lives in
	// spawn_helpers.go (linux) / spawn_helpers_other.go (!linux), which
	// returns nil on non-Linux (child stays in the daemon's group).
	cmd.SysProcAttr = processGroupAttr()

	if err := cmd.Start(); err != nil {
		s.noteSpawnFailure(project.Name)
		_ = stdoutRead.Close()
		_ = stdoutWrite.Close()
		s.recordCircuitFailure(provider, model, "exec start error: "+err.Error())
		return nil, fmt.Errorf("start process: %w", err)
	}
	// INT-CI-005: the child holds the write end now; drop the parent's copy
	// so stdout hits EOF when the child (and any forked descendants holding
	// the descriptor) exit — byte-identical to the StdoutPipe() lifecycle.
	_ = stdoutWrite.Close()

	// ADV-R11 (GAP-048 cure): cap the spawned process's address space
	// (RLIMIT_AS) when a limit is armed (--spawn-mem-limit-mb; 0 = off,
	// the default — no prlimit call at all, byte-identical spawn path).
	// NOT an admission gate (G7): every selected project still spawns;
	// this only constrains the child's resources at spawn time. Applied
	// immediately after Start so the cap covers the process's whole life;
	// inherited by every worker/git/shell the foreman forks. Best-effort
	// by contract: a failed cap WARNs and the spawn continues unlimited
	// (pre-ADV-R11 behavior) — capping must never become a spawn failure.
	applySpawnMemLimitIfArmed(int64(cmd.Process.Pid), project.Name, tickID)

	// TASK-ROUTER-002: the exec spawn started with the resolved pair —
	// close its circuit (no-op for pairs without recorded failures).
	s.recordCircuitSuccess(provider, model)
	// GAP-050: a successful exec spawn (exec fallback or custom command)
	// resets the per-project consecutive-drop counter too — the tick ran.
	s.resetGatewayDrops(project.Name)

	s.mu.Lock()
	s.active[tickID] = cmd
	s.mu.Unlock()

	st := &SpawnedTick{
		TickID:  tickID,
		Project: project.Name,
		PID:     cmd.Process.Pid,
		Started: s.clock().Now(),
		Deliver: project.Deliver,
		cmd:     cmd,
		stdout:  stdoutRead,
		stderr:  stderr,
		spawner: s,
		// SCHED-GAP-029: carry workdir for potential future metric enrichment.
		workdir: project.Workdir,
		// TASK-ROUTER-002: carry the resolved provider alongside model so
		// the completion path can record (provider, model) failures.
		model:    model,
		provider: provider,
		rate:     rate, // SCHED-GAP-078: router PUBLIC price for the pair that ran
		// SCHED-GAP-111: the effective session deadline (wave override or
		// base --tick-timeout) so Wait()'s kill timer agrees with the
		// session/scanner ctx set above.
		tickTimeout: effectiveTimeout,
		// Bane 2026-08-27: report the trigger kind in delivered reports.
		Trigger: map[bool]string{true: "command", false: "prompt"}[project.Command != ""],
	}
	// S-GAP-003: keep the tick row's heartbeat fresh for the life of the
	// process; Wait() stops the goroutine. The gateway branch above runs
	// the same heartbeat around its blocking request.
	st.stopHeartbeat = s.startHeartbeat(tickID)

	// Snapshot the repo at spawn so the completion path can count commits and
	// files the foreman added during this tick. SCHED-GAP-1652: the baseline MUST
	// be taken in the SAME directory the delta is measured in below — the old code
	// baselined project.Workdir while measuring st.cmd.Dir, so any divergence
	// (worktree, symlinked workdir, nested repo) compared two different checkouts
	// and recorded the difference as a fact about the tick's work.
	if st.cmd != nil && st.cmd.Dir != "" {
		st.preHead, st.preCommits = gitBaseline(st.cmd.Dir)
		// SCHED-GAP-1659: window anchor for the all-refs commit sweep —
		// captured ONLY when the ancestry baseline is usable, so the two
		// metrics stay comparable. One clock read through the seam.
		if st.preCommits >= 0 {
			st.gitWindowStart = s.clock().Now()
		}
	} else {
		st.preHead, st.preCommits = gitBaseline(project.Workdir)
	}

	// Tee stdout: scanner reads session_id from one side, buffer captures full output.
	teeReader := io.TeeReader(stdoutRead, &st.Output)

	// Parse session ID from stdout and persist it. The scanner goroutine must
	// exit when the process exits or times out so it cannot leak. scanDone is
	// closed when the scanner exits (drain finished) — the completion path
	// waits on it (bounded) before closing the pipes (SCHED-GAP-081).
	// SCHED-GAP-111: the scanner ctx bounds the SAME foreman session as the
	// gateway ctx above (and the kill timer below) — it must expire on the
	// effective (possibly wave-extended) deadline, not the base one, or a
	// wave tick's stdout backstop would close the pipe at base timeout while
	// the session itself runs on.
	scanCtx, scanCancel := context.WithTimeout(context.Background(), effectiveTimeout)
	st.scanCancel = scanCancel
	st.scanDone = make(chan struct{})

	// Close stdout when the scan context expires — backstop that unblocks a
	// scanner wedged on a pipe whose write end never closed (orphaned
	// grandchild holding it). The context only expires on the real tick
	// timeout or after the scanner itself exits; the completion path no
	// longer cancels it early (SCHED-GAP-081: an early close truncated
	// captured output and surfaced "file already closed" on normal ticks).
	go func() {
		<-scanCtx.Done()
		_ = stdoutRead.Close()
	}()

	go func() {
		defer close(st.scanDone)
		defer scanCancel()
		defer func() {
			if r := recover(); r != nil {
				log.Printf("ERROR: stdout scanner panic for tick %s: %v", tickID, r)
			}
		}()
		scanner := bufio.NewScanner(teeReader)
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "session_id:") {
				id := strings.TrimSpace(strings.TrimPrefix(line, "session_id:"))
				st.mu.Lock()
				st.SessionID = id
				st.mu.Unlock()
				// Persist session_id to the database.
				if _, err := s.db.Exec(`UPDATE ticks SET session_id = ? WHERE id = ?`, id, tickID); err != nil {
					log.Printf("ERROR persisting session_id for %s: %v", tickID, err)
				}
				continue
			}
		}
		if err := scanner.Err(); err != nil && !scannerErrIsBenign(err) {
			log.Printf("WARN: stdout scanner error for tick %s: %v", tickID, err)
		}
	}()
	// Update tick to running with PID for zombie detection.
	// S-GAP-003: also stamp session_id (placeholder = tick id — the stdout
	// scanner above overwrites it with the real parsed session id when a
	// "session_id:" line appears) and the first heartbeat, so no running row
	// ever has NULL session_id and the reapers always have a liveness signal.
	_, err = s.db.Exec(`
		UPDATE ticks SET status = 'running', spawned_at = ?, pid = ?, session_id = ?, heartbeat_at = ?
		WHERE id = ?
	`, st.Started.Format(time.RFC3339), st.PID, tickID, st.Started.Format(time.RFC3339), tickID)
	if err != nil {
		log.Printf("ERROR updating tick %s to running: %v", tickID, err)
	}
	// Also set last_tick_started on the project so cooldown tracking works.
	// S-GAP-001: a successful spawn resets the consecutive-failure backoff
	// counter (atomically with the last_tick_started write).
	_, _ = s.db.Exec(`UPDATE projects SET last_tick_started = ?, consecutive_failures = 0 WHERE name = ?`,
		st.Started.Format(time.RFC3339), project.Name)

	log.Printf("SPAWN: %s tick=%s pid=%d workdir=%s", project.Name, tickID, st.PID, project.Workdir)
	return st, nil
}

// scannerErrIsBenign reports whether a stdout scanner error is expected
// end-of-output rather than a real read failure (SCHED-GAP-081): io.EOF
// (process exited, pipe drained) or os.ErrClosed (the pipe's read end was
// closed by the timeout backstop or the completion-path pipe close while the
// scanner was still blocked on it — the tail of the pipe buffer is simply
// not delivered, which is inherent to closing a pipe and not a leak).
func scannerErrIsBenign(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, os.ErrClosed)
}

// SpawnedTick represents a running foreman process.
type SpawnedTick struct {
	TickID    string
	Project   string
	PID       int
	Started   time.Time
	SessionID string
	Output    bytes.Buffer // full stdout for delivery after completion
	Deliver   string       // delivery target (telegram:chat_id:thread_id)
	// DeliverMode (SCHED-GAP-1607): the project's deliver_mode at spawn
	// time, consumed by slot_pool's completion hook (deliverOutputWithMode).
	DeliverMode string
	cmd         *exec.Cmd
	stdout      interface{ Close() error }
	stderr      interface{ Close() error }
	spawner     *Spawner
	scanCancel  context.CancelFunc
	scanDone    chan struct{} // closed when the stdout scanner exits (drain finished)
	mu          sync.Mutex

	// stopHeartbeat is closed by Wait() to stop the tick-row heartbeat
	// goroutine started in Spawn() (S-GAP-003). Nil for gateway spawns —
	// their heartbeat is stopped inside Spawn() when the request returns.
	stopHeartbeat chan<- struct{}

	// Git baseline captured at spawn (exec path only) so Wait() can measure
	// the commits/files the foreman produced during this tick. preCommits < 0
	// means the workdir was not a usable git repo at spawn.
	preHead    string
	preCommits int

	// gitWindowStart (SCHED-GAP-1659) anchors the all-refs commit-window
	// sweep in gitWorkDelta at the spawn moment: a commit committer-dated at
	// or after spawn on ANY ref counts, even when the lane's checked-out HEAD
	// never moves. Zero (gateway path, or spawn-time baseline failed) keeps
	// the ancestry-only behavior.
	gitWindowStart time.Time

	// completed is true for gateway-spawned ticks that finished in Spawn().
	completed  bool
	completeAt time.Time

	// tickTimeout (SCHED-GAP-111): the EFFECTIVE session deadline resolved
	// by effectiveTickTimeout at spawn time (wave namespace override or base
	// --tick-timeout). Wait()'s kill timer consumes it so the exec kill and
	// the session ctx always agree — even for gateway-fail exec fallbacks.
	tickTimeout time.Duration

	// gwFailErr is set (gateway path only) when the response failed the
	// SCHED-GAP-079 completion gate: an explicit failure status
	// (failed / session_persistence_failed / error / cancelled / timeout)
	// or empty-output-AND-empty-session. Wait() yields TickFailed with
	// this text so slot_pool's lifecycle.Complete records status=failed,
	// outcome=failed and the gateway's error text in the error column —
	// never completed/committed. SCHED-GAP-1684 also stores a tick-timeout
	// reason here (session deadline tore down the POST); Wait() branches on
	// gwTickTimeout BEFORE this gate and yields TickTimeout.
	gwFailErr string
	// gwFailCounted/gwFailCommits/gwFailFiles (SCHED-GAP-119): git work
	// pre-counted at the failure site for ticks that failed AFTER doing
	// real work (e.g. a turn-deadline abort mid-commit). Wait()'s
	// gwFailErr branch persists them instead of zeros. SCHED-GAP-203
	// reuses the same two counters for a DEFERRED tick (a mid-stream SSE
	// drop can abort a turn that already committed) — the field names are
	// historical; the payload is "work measured without gateway usage".
	gwFailCounted bool
	gwFailCommits int
	gwFailFiles   int

	// gwDeferred/gwDeferReason (SCHED-GAP-203) mark a tick the spawn path
	// DEFERRED instead of failing: the gateway call failed with a transient
	// transport BLIP (gatewayTransientBlip: a refused connect, a body
	// read/unmarshal failure, or an SSE stream that ended without a terminal
	// event mid-run) and exec fallback is disabled, so there is nothing to run
	// and nothing to charge the lane for. Wait() yields TickDeferred carrying
	// gwDeferReason, so slot_pool's existing lifecycle.Complete path persists
	// status=deferred / outcome=deferred with the real gateway text in
	// ticks.error — never status=failed.
	//
	// Set by Spawner.transientGatewayDeferral ONLY. Never set together with
	// gwFailErr (that path is the project-/harness-failure classification),
	// and never set for ErrGatewayKeyRejected: an auth rejection is terminal
	// (GAP-035) and keeps failing loudly.
	gwDeferred    bool
	gwDeferReason string

	// gwTickTimeout (SCHED-GAP-1684) marks a tick whose OWN session deadline
	// tore down the in-flight gateway POST (ErrTickDeadlineExceeded at the
	// deferral site). Wait() yields TickTimeout carrying gwFailErr so
	// lifecycle.Complete persists status=timeout / outcome=timeout with the
	// "tick-timeout wall …" text in ticks.error — never status=deferred,
	// which booked our wall as a gateway blip (30 of 41 deferred ticks in the
	// 2026-09-30 sample died at exactly 120/180 min). Set by
	// Spawner.tickDeadlineTimeout ONLY.
	gwTickTimeout bool

	// gwPartial (SCHED-GAP-1707): the partial-telemetry tuple captured at
	// the kill site — measured-or-probed tokens/cost plus the partial mark
	// and its closed-vocabulary reason. Wait() spreads it onto the
	// TickOutcome so lifecycle.Complete writes the v64 columns in the same
	// single finalization UPDATE. Today's producers: tickDeadlineTimeout
	// (tick_deadline) and the silence watchdog (session_silence.go,
	// session_silent).
	gwPartial partialTelemetry

	// guardAbort (SCHED-GAP-1674) marks a tick whose gateway session the
	// builder no-artifact guard cancelled: the tick ran past two full
	// no-write windows with zero write-class artifacts and an interaction
	// count above the floor. Wait() yields a TickOutcome carrying
	// GuardAbort so lifecycle.Complete persists status=failed with
	// outcome='aborted:no_artifact' — the guard's own verdict, never
	// dry_run and never committed. Set by the spawn path's guard
	// classification branch ONLY (Spawner.guardAborted consumed it there).
	guardAbort bool

	// zeroTools (SCHED-GAP-1655) marks a COMPLETED gateway tick whose
	// session ran ZERO tool calls — the response envelope carried no
	// tool-call output item and the SSE trace never saw a tool event.
	// Wait()'s completed branch carries it into TickOutcome.NoTools so
	// terminalOutcome records outcome='no_work' (migration v55's verdict)
	// instead of 'dry_run': the fleet's measured dominant waste class
	// (261 zero-tool sessions/week) is only measurable when it has its
	// own verdict. Set at the gateway success-return site ONLY, where
	// both the envelope and the merged trace are in scope; exec ticks
	// and every non-completed path leave it false (no signal, no claim).
	zeroTools bool

	// usageUnavailable (SCHED-GAP-16947) is the raw reason this tick's token
	// figures are NOT a measurement ("" = they are). Set at the gateway
	// success-return site when the terminal envelope carried no `usage` object
	// at all (Response.UsagePresent false — the 22.5% shape measured 2026-10-29
	// where a silent session's absent tokens_out was booked as a measured 0);
	// Wait() carries it onto TickOutcome.TokensOutUnavailable so
	// lifecycle.Complete stamps ticks.tokens_out_unavailable in the same
	// finalization UPDATE.
	usageUnavailable string

	// Trigger records how this tick was launched: "command" for custom
	// command/script spawns (project.Command), "prompt" for LLM prompt
	// spawns (gateway or hermes-chat exec fallback). Carried into the
	// delivered report's top/bottom lines so the thread shows whether
	// the run was command- or prompt-based (Bane 2026-08-27).
	Trigger string

	// SCHED-GAP-029: real usage + context for outcome metrics.
	usage Usage  // gateway response token usage (gateway path only)
	model string // model used for this tick (for cost lookup)
	// TASK-ROUTER-002: provider used for this tick — the completion path
	// records (provider, model) failures into the circuit state on
	// timeout/failed outcomes.
	provider string // provider used for this tick (for circuit recording)
	// SCHED-GAP-078: the task router's PUBLIC price for the (provider,
	// model) pair that actually ran. known=false (no router / pair not
	// priced) falls back to the static maps in computeCostUSD.
	rate     routerRate
	workdir  string    // project workdir for git commit/file counting
	reqStart time.Time // request start time (before SendResponse) for git window

	// remoteOutcome (SCHED-GAP-1710) is set for a tick whose work was HANDED
	// TO A NAMED AGENT over the bus (internal/scheduler/dispatch_leg.go).
	// Such a tick has no process, no pipes and no gateway session — the leg
	// waits for the agent's correlated answer itself and hands Wait() the
	// verdict it built, so the whole completion/delivery/accounting tail in
	// slot_pool reuses the ordinary path. Nil for every local spawn.
	remoteOutcome *TickOutcome

	// gwAttempts (SCHED-GAP-1681) is the gateway POST count folded from the
	// merged GatewayPOSTTrace (trace.Attempts) — primary + GAP-080 retries +
	// chain hops — stamped onto TickOutcome.Attempts by Wait() so
	// lifecycle.Complete persists it on the v67 ticks.attempts column. 0 on
	// every non-gateway path (exec spawns, spawn-site refusals, remote
	// dispatch): the column's honest default.
	gwAttempts int
}

// spawnerDB returns the Spawner's *sql.DB for the completed path's
// measurement resolution (SCHED-GAP-17044). Nil-safe for the tests and
// tooling that build a SpawnedTick without a spawner; a nil result makes
// measureGatewayWindow fall back to the registered-workdir shape.
func (st *SpawnedTick) spawnerDB() *sql.DB {
	if st == nil || st.spawner == nil {
		return nil
	}
	return st.spawner.db
}

// Wait blocks until the process exits and returns the outcome.
// For gateway-completed ticks (HTTP spawn), returns immediately.
func (st *SpawnedTick) Wait() TickOutcome {
	defer func() {
		// S-GAP-003: stop the tick-row heartbeat goroutine started in Spawn()
		// — it must never outlive the process. Nil for gateway spawns (their
		// heartbeat was stopped inside Spawn() when the request returned).
		if st.stopHeartbeat != nil {
			close(st.stopHeartbeat)
			st.stopHeartbeat = nil
		}
		st.spawner.mu.Lock()
		delete(st.spawner.active, st.TickID)
		st.spawner.mu.Unlock()
	}()

	// SCHED-GAP-1710: a REMOTE-DISPATCHED tick already has its verdict — the
	// dispatch leg waited for the agent's correlated answer (or its absence)
	// and built the outcome. There is no process to reap and no gateway
	// session to gate: return the leg's verdict verbatim.
	if st.remoteOutcome != nil {
		out := *st.remoteOutcome
		log.Printf("TICK: %s %s → %s (%v): remote dispatch to %s", st.Project, st.TickID, out.Status,
			out.Duration.Round(time.Second), out.SessionID)
		return out
	}

	// SCHED-GAP-1674: a GUARD-ABORTED tick (the builder no-artifact guard
	// cancelled the session after two full no-write windows) yields a
	// TickOutcome with GuardAbort set, so slot_pool's lifecycle.Complete
	// persists status=failed / outcome='aborted:no_artifact' — the guard's
	// own verdict, never dry_run (this tick did not FINISH empty; the
	// harness stopped it) and never committed (the 2026-09-28/29
	// measurement found 383 zero-commit ticks recorded committed). Checked
	// FIRST: the guard abort is the terminal statement about this tick, and
	// neither the deferral branch nor the gateway-fail branch below may
	// reclassify it. A cancelled POST's error text
	// ("gateway POST: … context canceled") is harness-caused by definition,
	// so it is deliberately NOT classified through gatewayTransientBlip and
	// never reaches the deferral path; the explicit branch here runs before
	// any of that machinery anyway.
	if st.guardAbort {
		dur := st.completeAt.Sub(st.Started)
		log.Printf("TICK: %s %s → %s (%v): builder no-artifact guard abort (outcome %s)",
			st.Project, st.TickID, TickFailed, dur.Round(time.Second), AbortOutcomeValue)
		return TickOutcome{
			TickID:    st.TickID,
			Project:   st.Project,
			SessionID: st.SessionID,
			Started:   st.Started,
			Finished:  st.completeAt,
			Status:    TickFailed,
			// -1 → exit_code NULL: no process exit status exists (the
			// session was cancelled, not a process that exited).
			ExitCode: -1,
			// The error names the mechanism, not the raw ctx-cancel text —
			// the operator reading ticks.error wants the guard, not wire
			// noise. failure_reason stays "" (Complete's transport-class
			// stamp is for gateway-side failures; this is a scheduler-side
			// verdict and the outcome column already names it).
			Error:      "builder no-artifact guard: read-only session aborted after two guard windows (outcome " + AbortOutcomeValue + ")",
			Duration:   dur,
			CostSource: CostSourceGateway,
			// The guard verdict rides the outcome into terminalOutcome —
			// the persistence layer maps it to outcome='aborted:no_artifact'
			// (legal only on this failed status).
			GuardAbort: true,
			// SCHED-GAP-1681: POSTs the guard's cancel raced — carried
			// onto the row like every other gateway outcome.
			Attempts: st.gwAttempts,
			// Git artifacts are pre-counted at the abort site when present,
			// mirroring the SCHED-GAP-119 rule: a cancelled turn may have
			// committed mid-window, and zero-accounting real work is the
			// exact silent loss the row exists to prevent.
			Commits:      st.gwFailCommits,
			FilesChanged: st.gwFailFiles,
		}
	}

	// SCHED-GAP-203: a DEFERRED tick (spawn path hit ErrGatewayTransient with
	// exec fallback disabled) yields TickDeferred so slot_pool's EXISTING
	// lifecycle.Complete path persists status=deferred / outcome=deferred with
	// the gateway's own error text in ticks.error. Checked FIRST: a deferral is
	// the terminal statement about this tick, and the failure branches below
	// must never re-classify it as a lane fault. Deferred rows deliberately
	// leave consecutive_failures alone (Complete's reset fires on TickCompleted
	// only) and are NOT considered by the orphan-resume scan, which selects
	// status IN ('failed','timeout') rows — a blip the harness absorbed is not
	// a lost session to continue.
	//
	// SCHED-GAP-1684: a tick whose OWN session deadline tore down the gateway
	// POST is a TIMEOUT, not a deferral — the deferral charged the gateway
	// for our wall (see tickDeadlineTimeout). Checked before the deferral:
	// the timeout is the terminal statement about the tick, and the deferred
	// branch below must never reclassify it. Complete persists
	// status=timeout / outcome=timeout (TickTimeout.Outcome()) with
	// failure_reason=gateway_transport — the existing classifier path for
	// TickTimeout rows — and leaves consecutive_failures alone, like every
	// other gateway-wall timeout.
	if st.gwTickTimeout {
		dur := st.completeAt.Sub(st.Started)
		log.Printf("TICK: %s %s → %s (%v): %s",
			st.Project, st.TickID, TickTimeout, dur.Round(time.Second), st.gwFailErr)
		out := TickOutcome{
			TickID:    st.TickID,
			Project:   st.Project,
			SessionID: st.SessionID,
			Started:   st.Started,
			Finished:  st.completeAt,
			Status:    TickTimeout,
			ExitCode:  -1,
			Error:     st.gwFailErr,
			Duration:  dur,
			// SCHED-GAP-16947: the wall this timeout IS — the liveness
			// predicate reads it even if the partial-telemetry mark below
			// never landed, so the row can only ever derive
			// deadline_exceeded, never an unknown timeout.
			Deadline: st.tickTimeout,
			// No gateway usage exists (no terminal event arrived); the
			// source is still stamped gateway-sourced, matching the deferral.
			CostSource: CostSourceGateway,
			// Pre-counted at the classification site: a turn that ran into
			// the wall may have committed mid-window.
			Commits:      st.gwFailCommits,
			FilesChanged: st.gwFailFiles,
			// SCHED-GAP-1681: the POSTs the wall consumed (retries
			// included) land on ticks.attempts with the timeout verdict.
			Attempts: st.gwAttempts,
		}
		// SCHED-GAP-1707 deliverable 1: the row is PARTIAL. Spread the
		// kill-site capture (the SSE trace's token probe + its derived cost)
		// over the zero defaults, so a productive-but-too-big wave never
		// reads 0/0/0 unmarked.
		if st.gwPartial.partial {
			out.TokensIn = st.gwPartial.tokensIn
			out.TokensOut = st.gwPartial.tokensOut
			out.CostUSD = st.gwPartial.costUSD
			out.TelemetryPartial = true
			out.TelemetryPartialReason = st.gwPartial.reason
			out.TelemetrySilenceS = st.gwPartial.silenceS
		}
		return out
	}
	if st.gwDeferred {
		dur := st.completeAt.Sub(st.Started)
		log.Printf("TICK: %s %s → %s (%v): %s",
			st.Project, st.TickID, TickDeferred, dur.Round(time.Second), st.gwDeferReason)
		return TickOutcome{
			TickID:    st.TickID,
			Project:   st.Project,
			SessionID: st.SessionID,
			Started:   st.Started,
			Finished:  st.completeAt,
			Status:    TickDeferred,
			// -1 → Complete writes exit_code NULL: no process ever ran, so
			// there is no exit status to report (same convention as the other
			// non-completed outcomes, which set -1 at their failure sites).
			ExitCode: -1,
			// The gateway's error text IS recorded (the row's acceptance asks
			// for the reason to be auditable) — but failure_reason stays ""
			// because the class is already named by the status itself.
			Error:    st.gwDeferReason,
			Duration: dur,
			// A deferred tick's usage is empty by construction (no terminal
			// event arrived), so its cost is ~0 rather than a fabricated
			// estimate — but the source is still stamped gateway-sourced.
			CostSource: CostSourceGateway,
			// SCHED-GAP-16947: the tick never opened a session, so its 0/0
			// token legs are EXPLICITLY unavailable (a deferral measured
			// nothing) — never a fabricated zero.
			TokensOutUnavailable: database.TokensOutUnavailableNoSession,
			// SCHED-GAP-119 payload, pre-counted at the deferral site: an SSE
			// drop can abort a turn that already committed.
			Commits:      st.gwFailCommits,
			FilesChanged: st.gwFailFiles,
			// SCHED-GAP-1681: every POST the retry loop burned before the
			// blip exhausted the knob lands on ticks.attempts — the
			// deferral is auditable as "attempted N+1 times".
			Attempts: st.gwAttempts,
		}
	}

	// SCHED-GAP-079: gateway ticks whose response failed the completion
	// gate (explicit failure status, or empty-output-AND-empty-session)
	// carry gwFailErr. Yield TickFailed so the EXISTING lifecycle.Complete
	// path in slot_pool persists status=failed / outcome=failed /
	// error=<gateway text> — never completed/committed. The deferred
	// cleanup (heartbeat stop, active-map delete) still runs via defer.
	//
	// SCHED-GAP-203: this branch is deliberately NOT a deferral path. Its
	// error text comes from the gateway's RESPONSE gate (explicit failure
	// status, empty output AND empty session, a stalled turn) — never from a
	// transport classification, which cannot reach here because a non-nil
	// gwErr skips the response handling above entirely. Deferring on this text
	// would mean text-matching "gateway …" and would swallow real failures
	// (the row's own warning: do not turn the gate into a blanket retry that
	// hides repeated genuine spawn failures).
	if st.gwFailErr != "" {
		tokensIn := st.usage.InputTokens
		tokensOut := st.usage.OutputTokens
		// SCHED-GAP-1651-R3: cost and its price-list vintage come back together
		// from the call — no shared completion-path global (the old one was
		// written by every concurrent SlotPool completion goroutine: data race,
		// CI run 38080365263).
		cost, priceAsOf := computeCostUSDWithAsOf(st.provider, st.model, st.rate, tokensIn, tokensOut)
		log.Printf("TICK: %s %s → %s (%v): %s",
			st.Project, st.TickID, TickFailed,
			st.completeAt.Sub(st.Started).Round(time.Second), st.gwFailErr)
		return TickOutcome{
			TickID:    st.TickID,
			Project:   st.Project,
			SessionID: st.SessionID,
			Started:   st.Started,
			Finished:  st.completeAt,
			Status:    TickFailed,
			ExitCode:  -1,
			Error:     st.gwFailErr,
			Duration:  st.completeAt.Sub(st.Started),
			TokensIn:  tokensIn,
			TokensOut: tokensOut,
			CostUSD:   cost,
			PriceAsOf: priceAsOf,
			// ADV-R09/G8: gateway response usage = gateway-sourced figures.
			CostSource: CostSourceGateway,
			// SCHED-GAP-16947: an envelope with no `usage` object is an
			// explicit unavailable, never a measured 0.
			TokensOutUnavailable: st.usageUnavailable,
			// SCHED-GAP-119: keep real work on failed rows (stalled ticks
			// that landed commits mid-window — see 2026-09-15 evidence).
			Commits:      st.gwFailCommits,
			FilesChanged: st.gwFailFiles,
			// SCHED-GAP-1681: the POST count rides the failed row too
			// (079-gate failures and stalled turns included).
			Attempts: st.gwAttempts,
		}
	}

	// Gateway-spawned ticks are already complete — return immediately.
	// SCHED-GAP-029: populate real tokens/cost/commits/files from gateway
	// usage + git. Previously every gateway tick returned zero metrics.
	// SCHED-GAP-078: cost uses the router's PUBLIC price for the
	// (provider, model) pair that actually ran.
	if st.completed {
		tokensIn := st.usage.InputTokens
		tokensOut := st.usage.OutputTokens
		// SCHED-GAP-1651-R3: cost and its price-list vintage come back together
		// from the call — no shared completion-path global (see
		// computeCostUSDWithAsOf).
		cost, priceAsOf := computeCostUSDWithAsOf(st.provider, st.model, st.rate, tokensIn, tokensOut)
		// SCHED-GAP-17044: resolve the measurement workdir like
		// resolveMeasureWorkdir — workdir-if-git else repo_url's local:
		// checkout — never st.workdir blind. A stand-in workdir (a plain
		// non-git dir; the lane's commits land in the repo_url checkout the
		// gateway session pushed to) measured (0,0) here, and lifecycle
		// stamped a real commit-and-push tick dry_run/no_changes.
		commits, files := measureGatewayWindowForTick(st.spawnerDB(), st.workdir, st.Project, st.TickID, st.reqStart, st.completeAt)
		// SCHED-GAP-085: closure-evidence gate. A row closed within this
		// tick's window with NO reasoning/commit_hash/worker_summary rejects
		// the tick (lifecycle.Complete records status=failed/outcome=failed).
		// Pre-existing violations are flagged (WARN + HIGH board_closure
		// event) and do NOT fail the tick. Runs AFTER countGitChanges so the
		// git metrics are still recorded on rejection; the gwFailErr early
		// return above keeps SCHED-GAP-079 semantics unchanged.
		//
		// SCHED-GAP-203: the err here is a BOARD-CLOSURE verdict (a row closed
		// without evidence) — never a gateway transport error — so this stays
		// TickFailed. Branching it on ErrGatewayTransient would be dead code
		// that reads as if the closure gate could be deferred; the gwDeferred
		// branch at the top of Wait() is the deferral path, and it returns
		// before this gate can run.
		if err := st.boardClosureGate(st.reqStart, st.completeAt); err != nil {
			log.Printf("TICK: %s %s → %s (%v): %s",
				st.Project, st.TickID, TickFailed,
				st.completeAt.Sub(st.Started).Round(time.Second), err)
			return TickOutcome{
				TickID:    st.TickID,
				Project:   st.Project,
				SessionID: st.SessionID,
				Started:   st.Started,
				Finished:  st.completeAt,
				Status:    TickFailed,
				ExitCode:  -1,
				Error:     err.Error(),
				Duration:  st.completeAt.Sub(st.Started),
				TokensIn:  tokensIn,
				TokensOut: tokensOut,
				CostUSD:   cost,
				// SCHED-GAP-1651-R3: the vintage of the price list that
				// produced this call's own cost figure, returned alongside it.
				PriceAsOf:    priceAsOf,
				CostSource:   CostSourceGateway,
				Commits:      commits,
				FilesChanged: files,
				// SCHED-GAP-1681: the closure-rejected row keeps its POST
				// count like every other gateway outcome.
				Attempts: st.gwAttempts,
			}
		}
		log.Printf("TICK: %s %s → %s (%v) %s",
			st.Project, st.TickID, TickCompleted,
			st.completeAt.Sub(st.Started).Round(time.Second),
			formatCostSummary(st.provider, st.model, tokensIn, tokensOut, cost, commits, files))
		// SCHED-GAP-1694: push at tick exit. The prompt asks the lane to push
		// after every commit, but a lane that commits and forgets strands the
		// work locally — the 30-min fleet-strand-push cron is only a backstop.
		// The spawner pushes here the moment a tick lands commits, so no lane
		// depends on the model remembering. Best-effort: a push failure never
		// fails the tick (the cron re-covers it), but it IS logged at the tick
		// line so a strand is visible now, not 30 minutes later.
		// SCHED-GAP-1594: behind the --disable-tick-push flag. When set, no
		// per-tick push runs — the web dashboard is the primary update
		// surface and the strand-push cron is the only remaining pusher.
		// Default false: pre-flag behavior unchanged.
		if commits > 0 {
			if st.spawner != nil && st.spawner.tickPushDisabled {
				log.Printf("TICK: %s %s → push skipped (tick-push disabled, web-primary; SCHED-GAP-1594)", st.Project, st.TickID)
				// SCHED-GAP-17045: push the RESOLVED repo workdir, not the
				// registered stand-in dir blind — a stand-in workdir is deliberately
				// non-git, so a lane that committed but did not push itself logged
				// STRANDED even though its commits exist in the repo_url checkout.
				// Unresolvable projects keep the legacy registered-dir behavior;
				// best-effort either way — a push failure never fails the tick.
			} else if ok, detail := pushTickWork(resolveWorkdirForTickOrDefault(st.spawnerDB(), st.Project, st.TickID, st.workdir)); ok {
				log.Printf("TICK: %s %s → push %s", st.Project, st.TickID, detail)
			} else {
				log.Printf("TICK: %s %s → push STRANDED (%s)", st.Project, st.TickID, detail)
			}
		}
		// SCHED-GAP-1655: the no-work verdict is recorded (not just
		// derived) — the operator watching the TICK lines sees the
		// zero-tool verdict at the tick's completion, the same way the
		// guard-abort line names its verdict.
		if st.zeroTools {
			log.Printf("%s", noWorkTickLine(st.Project, st.TickID))
		}
		return TickOutcome{
			TickID:    st.TickID,
			Project:   st.Project,
			SessionID: st.SessionID,
			Started:   st.Started,
			Finished:  st.completeAt,
			Status:    TickCompleted,
			// SCHED-GAP-16947: the effective session wall. lifecycle.Complete's
			// liveness rule reads it: a completed verdict at-or-past the wall is
			// forced to timeout/deadline_exceeded — a gateway response is NOT
			// bounded by the exec path's kill timer, so the completed branch is
			// exactly where an overrun verdict can arrive (the 2026-10-29 block
			// measured 96/473 instrumented dry ticks past their own deadline).
			Deadline: st.tickTimeout,
			// SCHED-GAP-16947: an envelope with no `usage` object carries the
			// explicit-unavailable mark, so the row's 0/0 can never be read as
			// a measured silent session (and the reason-code derivation sees
			// mechanism (c) instead of a fabricated "spent output").
			TokensOutUnavailable: st.usageUnavailable,
			// SCHED-GAP-1681: the committed row carries its POST count —
			// attempts=2 on the tick this row's acceptance names (one
			// dropped stream + one completed retry).
			Attempts: st.gwAttempts,
			// SCHED-GAP-1597: 0 is the gateway-completed CONVENTION (the
			// gateway session never exposes a process exit status), stated
			// here explicitly — a zero left by struct-default omission and
			// a zero stated as the convention are indistinguishable in the
			// column, and only the second is honest.
			ExitCode:     0,
			Duration:     st.completeAt.Sub(st.Started),
			TokensIn:     tokensIn,
			TokensOut:    tokensOut,
			CostUSD:      cost,
			CostSource:   CostSourceGateway,
			Commits:      commits,
			FilesChanged: files,
			// SCHED-GAP-1655: carried into terminalOutcome — a zero-tool
			// completed tick records outcome='no_work', never dry_run.
			// Artifacts still outrank it (terminalOutcome checks
			// commits/files first): a tick that landed work the transcript
			// misses keeps 'committed'.
			NoTools: st.zeroTools,
			// SCHED-GAP-1680: the non-commit artifact leg. A lane whose
			// product is DuckBrain memory keys (the whole -sync family)
			// records them here so commits=0 is not read as a no-op.
			// Measured from the tick's own gateway session transcript; 0
			// when the transcript is unavailable (which can only fall back
			// to the git artifacts, never fabricate a no-op).
			// SCHED-GAP-17121: countTickMemoryKeys adds the sync-family
			// legs behind an explicit `-sync` lane gate — the tick-id
			// session_key assumption broke for api_server spawns (tick id
			// moved to the session title) and the family's writes go
			// through helper scripts the legacy rules cannot see. Foreman
			// lanes still read exactly the legacy count.
			MemoryKeys: countTickMemoryKeys(st.TickID, st.Project, st.Started, st.completeAt),
			// SCHED-GAP-1651 (vintage), SCHED-GAP-1651-R3 (transport): the
			// price-list as-of returned alongside this call's own cost figure —
			// no shared completion-path global. Rendered by the sync cost
			// footer's "prices as of".
			PriceAsOf: priceAsOf,
		}
	}

	// SCHED-GAP-081: give the stdout scanner a bounded window to drain the
	// pipe tail before the read ends are closed. Previously this path
	// canceled the scan context, which fired the close-stdout goroutine while
	// the scanner was still mid-drain — surfacing "file already closed" WARNs
	// on ~14 normal ticks/day and truncating captured output (delivery and
	// slowdown analysis read st.Output). The scanner exits by itself on EOF
	// (process exit closes the write end); the close here is only a backstop
	// for a wedged pipe, and a scanner interrupted by it is now benign.
	defer func() {
		if st.scanDone != nil {
			select {
			case <-st.scanDone:
			case <-st.clock().After(5 * time.Second):
			}
		}
		st.closePipes()
	}()

	// SCHED-GAP-111: the exec kill timer must fire on the SAME effective
	// session deadline as the scanner ctx set in Spawn(). Using
	// st.spawner.timeout here would SIGKILL a wave tick at the base
	// --tick-timeout even though its session ctx was extended — the tick
	// would die mid-merge with no terminal state.
	timer := st.clock().AfterFunc(st.tickTimeout, func() {
		if st.cmd.Process != nil {
			// Each scheduler-owned worker has its own process group. Killing the
			// group prevents shells, Hermes workers, and test runners from
			// surviving after the tick is marked timed out. SCHED-GAP-201: the
			// negative-pid kill(2) is Linux-only — spawn_helpers.go /
			// spawn_helpers_other.go split it (non-Linux: best-effort single
			// Process.Kill, descendants out of scope).
			killProcessGroup(st.cmd.Process.Pid)
		}
	})
	defer timer.Stop()

	err := st.cmd.Wait()
	finished := st.clock().Now()

	outcome := TickOutcome{
		TickID:    st.TickID,
		Project:   st.Project,
		SessionID: st.SessionID,
		Started:   st.Started,
		Finished:  finished,
		// SCHED-GAP-16947: the exec kill timer fires on this same wall, so a
		// completed exec verdict is normally inside it — the liveness rule
		// stays inert. It is still carried: the timer and the wall are
		// resolved from the same effectiveTickTimeout, and if a verdict ever
		// slips past the kill, Complete must see the wall to catch it.
		Deadline: st.tickTimeout,
	}
	// SCHED-GAP-1707: an exec tick killed by the scanner ctx (the effective
	// session deadline) is a PARTIAL row — mark it now, before the status
	// classification below lands TickTimeout. The exec path has no gateway
	// usage to spread (cost resolution below measures the window), so the
	// partial mark is the visibility: telemetry_partial=1 named
	// tick_deadline on a row that would otherwise read 0/0/0.
	execTimedOut := err != nil &&
		(strings.Contains(err.Error(), "signal: killed") || strings.Contains(err.Error(), "killed"))

	if err != nil {
		if strings.Contains(err.Error(), "signal: killed") || strings.Contains(err.Error(), "killed") {
			outcome.Status = TickTimeout
		} else {
			outcome.Status = TickFailed
			outcome.Error = err.Error()
		}
	} else {
		outcome.Status = TickCompleted
	}

	outcome.ExitCode = st.cmd.ProcessState.ExitCode()
	outcome.Duration = finished.Sub(st.Started)

	// TASK-ROUTER-002: a tick that ran with a (provider, model) pair and
	// ended TIMED OUT or FAILED records the failure into the circuit
	// state — the breaker cooldown then cools the pair across ticks
	// (router_spawn.py excludes open pairs from future heads). Completed
	// ticks already recorded success at spawn time. Empty pairs
	// (custom-command spawns) are skipped by the recorder.
	if (outcome.Status == TickTimeout || outcome.Status == TickFailed) && st.spawner != nil {
		if st.provider != "" || st.model != "" {
			st.spawner.recordCircuitFailure(st.provider, st.model, "tick "+string(outcome.Status))
		}
	}

	// Cost provenance order (SCHED-GAP-127): real telemetry wins. Only when
	// telemetry is absent does the resolved lane decide marginal cost — prepaid
	// lanes record a real $0 as estimated_subincluded; PAYG lanes keep the
	// public sticker estimate. The sticker remains separately derivable from
	// token totals and the active price map (price_as_of / price_source).
	if outcome.Status == TickCompleted || outcome.Status == TickTimeout {
		workdir := ""
		if st.cmd != nil && st.cmd.Dir != "" {
			workdir = st.cmd.Dir
		}
		resolved := resolveTickCost(st.spawner.foremanHome, workdir, st.Project,
			st.provider, st.model, st.rate, st.Started, finished, st.clock())
		outcome.CostUSD = resolved.costUSD
		outcome.TokensIn = resolved.tokensIn
		outcome.TokensOut = resolved.tokensOut
		outcome.CostSource = resolved.source
		log.Printf("COST: project=%s tick=%s marginal_usd=%.6f sticker_usd=%.6f source=%s provider=%s model=%s",
			st.Project, st.TickID, resolved.costUSD, resolved.stickerUSD, resolved.source, st.provider, st.model)
		// Measure real git work the foreman produced this tick (exec path only —
		// gateway spawns have no process/repo baseline). SCHED-GAP-1652: a failed
		// measurement is stamped with the -1 sentinel, never 0 — 27% of ticks
		// recorded as zero-commit had in fact committed, and a 0 that means "we
		// could not tell" is how that stayed invisible. terminalOutcome() reads
		// >0 as an artifact, so -1 leaves the outcome a dry_run while the data
		// still says "unknown" rather than "nothing".
		if st.cmd != nil && st.cmd.Dir != "" {
			var gerr error
			// SCHED-GAP-17034 ARM1: measureExecGitDelta resolves the repo the
			// lane actually commits to (resolveWorkdirForTickOrDefault —
			// session repo, workdir-if-git, repo_url checkout) before the
			// delta runs; the pre-fix call measured st.cmd.Dir blind, so a
			// stand-in lane observed scratch while its commits landed in the
			// target repo and the tick closed dry_run with commits=0.
			outcome.Commits, outcome.FilesChanged, gerr = st.measureExecGitDelta(finished)
			if gerr != nil {
				outcome.Commits, outcome.FilesChanged = -1, -1
				log.Printf("WARN: tick %s git delta NOT measured: %v — commits/files stamped -1 (unknown), NOT evidence of no work",
					st.TickID, gerr)
			}
		} else {
			dir := ""
			if st.cmd != nil {
				dir = st.cmd.Dir
			}
			outcome.Commits, outcome.FilesChanged = -1, -1
			log.Printf("WARN: tick %s git delta NOT measured: no usable baseline (preCommits=%d, cmdDir=%q) — commits/files stamped -1 (unknown), NOT evidence of no work",
				st.TickID, st.preCommits, dir)
		}
	}

	// SCHED-GAP-1707: stamp the partial mark on the exec timeout row (after
	// cost/git resolution so the mark describes the FINAL telemetry legs).
	if execTimedOut {
		outcome.TelemetryPartial = true
		outcome.TelemetryPartialReason = TelemetryPartialTickDeadline
	}

	// SCHED-GAP-085: closure-evidence gate on the EXEC completion path. Runs
	// after the git work was measured and only when the tick otherwise
	// completes — a row closed within this tick's window with NO
	// reasoning/commit_hash/worker_summary turns the completed outcome into a
	// failed one (lifecycle.Complete records status=failed/outcome=failed).
	// Pre-existing violations are flagged inside the gate (WARN + HIGH
	// board_closure event) and leave the outcome untouched. gwFailErr early
	// return above is SCHED-GAP-079's gate — unchanged.
	if outcome.Status == TickCompleted {
		windowEnd := st.completeAt
		if windowEnd.IsZero() {
			windowEnd = finished
		}
		if err := st.boardClosureGate(st.Started, windowEnd); err != nil {
			outcome.Status = TickFailed
			outcome.Error = err.Error()
			outcome.ExitCode = -1
		}
	}

	log.Printf("TICK: %s %s → %s (%v)", st.Project, st.TickID, outcome.Status, outcome.Duration.Round(time.Second))
	return outcome
}

// closePipes closes the process pipes (exec path only).
func (st *SpawnedTick) closePipes() {
	if st.stdout != nil {
		_ = st.stdout.Close()
	}
	if st.stderr != nil {
		_ = st.stderr.Close()
	}
}

// boardClosureGate runs the SCHED-GAP-085 closure-evidence gate on the tick's
// board: rows CLOSED within the tick window [windowStart, windowEnd] (i.e.
// completed_at inside the window) without any of reasoning/commit_hash/
// worker_summary evidence reject the tick. Pre-existing violations
// (completed_at before windowStart) are flagged via WARN log + a
// board_closure event but do NOT fail the tick; since SCHED-GAP-163 that event
// is throttled per project (see boardClosureEmission below): one HIGH while the
// violation set is unchanged, then nothing until closureViolationReMindGap has
// elapsed, then a MEDIUM reminder. Projects without a board file
// (findBoardFile false) are a no-op. Returns a non-empty error when the tick
// must be rejected (status=failed / outcome=failed via lifecycle.Complete) —
// the in-window reject path has NO throttle and NO demotion: a fresh violation
// always fails the tick.
func (st *SpawnedTick) boardClosureGate(windowStart, windowEnd time.Time) error {
	if st == nil || st.workdir == "" {
		return nil
	}
	boardPath, ok := findBoardFile(st.workdir)
	if !ok {
		return nil // no board file — gate is a no-op
	}
	violations, err := BoardClosureViolations(boardPath)
	if err != nil {
		// Unreadable board: never fail the tick on a side-file read error.
		log.Printf("WARN [board_closure]: cannot read board %s: %v", boardPath, err)
		return nil
	}
	if len(violations) == 0 {
		return nil
	}

	var rejected []ClosureViolation
	var flagged []ClosureViolation
	for _, v := range violations {
		closedAt, ok := parseBoardCompletedAt(v.CompletedAt)
		if !ok || closedAt.Before(windowStart) || closedAt.After(windowEnd) {
			// Unparseable or pre-existing (closed before this tick's window) —
			// flag, never reject: the tick did not cause it.
			flagged = append(flagged, v)
			continue
		}
		rejected = append(rejected, v)
	}

	if len(flagged) > 0 {
		// SCHED-GAP-163: the flagged set is sorted before anything is built
		// from it — the event payload's violation order and the dedup
		// fingerprint are both derived from the SORTED set, so a board
		// re-append (same rows, different line order) cannot look like a
		// change.
		sort.Slice(flagged, func(i, j int) bool {
			if flagged[i].ID != flagged[j].ID {
				return flagged[i].ID < flagged[j].ID
			}
			return flagged[i].CompletedAt < flagged[j].CompletedAt
		})
		fingerprint := ClosureViolationFingerprint(flagged)

		var names []string
		for _, v := range flagged {
			names = append(names, v.ID+"(missing "+strings.Join(v.MissingFields, ",")+")")
		}
		log.Printf("WARN [board_closure]: pre-existing closure-evidence violations on %s (tick %s closed %d row(s) in-window): %s",
			st.Project, st.TickID, len(rejected), strings.Join(names, ", "))

		severity, message, reminder, suppress := st.boardClosureEmission(fingerprint, len(flagged), st.clock().Now())
		if !suppress && st.spawner != nil && st.spawner.events != nil {
			details := make([]map[string]any, 0, len(flagged))
			for _, v := range flagged {
				details = append(details, map[string]any{
					"id":             v.ID,
					"missing_fields": v.MissingFields,
					"completed_at":   v.CompletedAt,
				})
			}
			payload := map[string]any{
				"project":         st.Project,
				"tick_id":         st.TickID,
				"violations":      details,
				"fingerprint":     fingerprint,
				"violation_count": len(flagged),
			}
			if reminder {
				payload["reminder"] = true
			}
			st.spawner.events.Emit(context.Background(), severity, "board_closure", message, payload)
		}
	}

	if len(rejected) == 0 {
		return nil
	}
	var names []string
	for _, v := range rejected {
		names = append(names, v.ID+"(missing "+strings.Join(v.MissingFields, ",")+")")
	}
	return fmt.Errorf("board closure-evidence gate: %d row(s) closed within this tick's window without evidence: %s",
		len(rejected), strings.Join(names, ", "))
}

// closureViolationMessage is the stable message of the board_closure event for
// pre-existing closure-evidence violations. It is kept VERBATIM (SCHED-GAP-085
// wording) because it is the dedup/query key the SCHED-GAP-163 throttle reads
// its own prior emissions by.
const closureViolationMessage = "pre-existing board closure-evidence violations"

// closureViolationReminderMessage is the demoted re-mind form emitted when the
// violation SET is unchanged but closureViolationReMindGap has elapsed
// (SCHED-GAP-163). The events table has no WARN level (CHECK constraint
// CRITICAL/HIGH/MEDIUM/LOW/INFO), so MEDIUM carries the demoted tier — same
// precedent as SCHED-GAP-061's recovered eval-stall event.
const closureViolationReminderMessage = "pre-existing board closure-evidence violations (still unresolved)"

// closureViolationReMindGap is the minimum spacing between board_closure
// closure-evidence events for the same project while the violation SET is
// unchanged (SCHED-GAP-163), mirroring starvationThrottleWindow
// (alert_escalation.go) and evalStallReEmitGap (loop.go). Without it the same
// unrepairable legacy rows re-emit HIGH on EVERY tick that touches the project
// — measured 337 HIGH board_closure events between 2026-09-17 and 2026-09-18
// alone, across crier/bunker/chimera-v2/hermes-canopy/9router/h3/… — which is
// the SCHED-GAP-061 desensitization failure repeating: permanent HIGH noise
// hides real HIGHs. A changed set is never throttled (it emits HIGH
// immediately); an unchanged set is re-minded at most once per window.
const closureViolationReMindGap = 7 * 24 * time.Hour

// lastBoardClosureEvent reads the most recent board_closure emission for one
// project from the events table and returns its created_at timestamp plus the
// fingerprint recorded in its details ("" for legacy rows written before
// SCHED-GAP-163, which carried no fingerprint). ok=false means "no usable
// prior emission" — no row at all, or a created_at that cannot be parsed.
//
// The message filter deliberately matches BOTH the original message and the
// demoted reminder form: the reminder row is itself the latest emission, and
// matching only the original message would make it invisible to the next tick
// — so the reminder would re-emit on every single tick instead of once per
// window, which is the spam class this throttle exists to close.
//
// The query style mirrors AlertEscalator.lastConsecutiveFailureEvent
// (alert_escalation.go): parameter-bound json_extract on details.project so
// similarly-named projects never collide, no string interpolation.
func (s *Spawner) lastBoardClosureEvent(ctx context.Context, project string) (time.Time, string, bool, error) {
	if s == nil || s.db == nil {
		return time.Time{}, "", false, nil
	}
	var ts, fingerprint string
	err := s.db.QueryRowContext(ctx,
		`SELECT created_at, COALESCE(json_extract(details,'$.fingerprint'),'')
		 FROM events
		 WHERE component = 'board_closure'
		   AND message IN (?, ?)
		   AND json_extract(details,'$.project') = ?
		 ORDER BY created_at DESC, id DESC LIMIT 1`,
		closureViolationMessage, closureViolationReminderMessage, project).Scan(&ts, &fingerprint)
	if err == sql.ErrNoRows {
		return time.Time{}, "", false, nil
	}
	if err != nil {
		return time.Time{}, "", false, err
	}
	t, perr := time.Parse(time.RFC3339, ts)
	if perr != nil {
		// Legacy/precision variants — RFC3339Nano. Anything still unparsable
		// is treated as "no prior emission" (fail open, emit HIGH).
		if t2, err2 := time.Parse(time.RFC3339Nano, ts); err2 == nil {
			t = t2
		} else {
			return time.Time{}, fingerprint, false, nil
		}
	}
	return t, fingerprint, true, nil
}

// boardClosureEmission decides what — if anything — to emit for the current
// pre-existing closure-evidence violation set (SCHED-GAP-163). fingerprint is
// ClosureViolationFingerprint of the (sorted) flagged set, count its size, now
// the tick's completion time.
//
// Decision table:
//
//	no prior emission for this project, OR the prior row carries no/legacy
//	(empty) fingerprint, OR the fingerprint differs
//	    -> HIGH  closureViolationMessage (first occurrence, or the set CHANGED)
//	same fingerprint AND now-prior <  closureViolationReMindGap
//	    -> suppress = true: emit nothing; a WARN line names the suppression and
//	       the reminder due time
//	same fingerprint AND now-prior >= closureViolationReMindGap
//	    -> MEDIUM closureViolationReminderMessage, reminder = true
//
// Infrastructure failures FAIL OPEN: a nil spawner, a nil db, or a query error
// all return HIGH exactly as the pre-SCHED-GAP-163 gate did, so the signal is
// never silently swallowed (the reason is logged).
func (st *SpawnedTick) boardClosureEmission(fingerprint string, count int, now time.Time) (severity EventSeverity, message string, reminder, suppress bool) {
	severity, message = SeverityHigh, closureViolationMessage
	if st.spawner == nil || st.spawner.db == nil {
		log.Printf("WARN [board_closure]: SCHED-GAP-163 throttle unavailable for %s (spawner=%t db=%t) — emitting HIGH (fail open)",
			st.Project, st.spawner != nil, st.spawner != nil && st.spawner.db != nil)
		return severity, message, false, false
	}
	prior, priorFP, ok, err := st.spawner.lastBoardClosureEvent(context.Background(), st.Project)
	if err != nil {
		log.Printf("WARN [board_closure]: SCHED-GAP-163 throttle query failed for %s: %v — emitting HIGH (fail open)", st.Project, err)
		return severity, message, false, false
	}
	if !ok || priorFP == "" || priorFP != fingerprint {
		return severity, message, false, false
	}
	elapsed := now.Sub(prior)
	if elapsed < closureViolationReMindGap {
		log.Printf("WARN [board_closure]: SCHED-GAP-163 suppressed repeat closure-evidence event for %s (%d unchanged violation(s), fingerprint %s, last emitted %s ago) — reminder due %s",
			st.Project, count, fingerprint, elapsed.Round(time.Second),
			prior.Add(closureViolationReMindGap).Format(time.RFC3339))
		return severity, message, false, true
	}
	return SeverityMedium, closureViolationReminderMessage, true, false
}

// parseBoardCompletedAt parses the completed_at formats found on this board:
// RFC3339 ("2026-08-14T04:55:29Z", "2026-08-30T05:55:00+00:00") and the
// appender's naive UTC stamps ("2026-08-28 00:15:20", with optional
// fractional seconds). Naive stamps are read as UTC — the appender writes
// UTC (event timestamps match tick IDs, which are UTC by convention).
func parseBoardCompletedAt(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05.999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.ParseInLocation(layout, s, time.UTC); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func splitCommand(cmd string) []string {
	// Simple split for shell commands. Does basic quote handling.
	var parts []string
	var current string
	inQuote := false
	for _, c := range cmd {
		switch c {
		case '"':
			inQuote = !inQuote
		case ' ':
			if inQuote {
				current += string(c)
			} else if current != "" {
				parts = append(parts, current)
				current = ""
			}
		default:
			current += string(c)
		}
	}
	if current != "" {
		parts = append(parts, current)
	}
	return parts
}

// SetClock installs the clock this spawner reads and waits on (SCHED-GAP-169).
// nil keeps the wall clock.
func (s *Spawner) SetClock(c clock.Clock) { s.clk.Set(c) }

// clock returns the spawner's clock, never nil.
func (s *Spawner) clock() clock.Clock { return s.clk.Get() }

// clock returns the clock this tick follows: its owning spawner's, else the
// wall clock (a tick constructed without a spawner is never simulated).
func (st *SpawnedTick) clock() clock.Clock {
	if st.spawner != nil {
		return st.spawner.clock()
	}
	return clock.Real()
}

// withLoadPriority wraps a resolved local executable before its environment,
// working directory and pipes are attached. Preserve Go's lookup errors.
func (p PackedProject) withLoadPriority(cmd *exec.Cmd) *exec.Cmd {
	if p.loadAdmission.nice == 0 || cmd.Err != nil {
		return cmd
	}
	args := make([]string, 0, len(cmd.Args)+3)
	args = append(args, "-n", strconv.Itoa(p.loadAdmission.nice), "--", cmd.Path)
	return exec.Command("nice", append(args, cmd.Args[1:]...)...)
}
