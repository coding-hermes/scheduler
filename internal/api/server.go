package api

import (
	"context"
	"database/sql"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coding-hermes/scheduler/internal/blocks"
	"github.com/coding-hermes/scheduler/internal/clock"
	"github.com/coding-hermes/scheduler/internal/database"
	"github.com/coding-hermes/scheduler/internal/lanehook"
	"github.com/coding-hermes/scheduler/internal/scheduler"
	"github.com/coding-hermes/scheduler/internal/version"
)

// Server is the HTTP API server for the fleet scheduler.
type Server struct {
	// clk is the server's time seam (SCHED-GAP-169). NewServer seeds it from
	// the loop's clock so every timestamp surface shares one timeline; the
	// zero value reads as the wall clock.
	clk     clock.Seam
	db      *sql.DB
	loop    *scheduler.Loop
	started time.Time

	// failureWindow is the number of recent ticks (per project) over which
	// the /api/v1/status per-project failure-rate breakdown is computed.
	// Zero or negative = default of 100.
	failureWindow int

	// duckbrainHealth, when set, is called to include DuckBrain sync health
	// in /api/v1/status. Kept as a func so the API package doesn't import
	// the sync package (no dependency cycle; nil = feature off).
	duckbrainHealth func() map[string]interface{}

	// wakeFirerFn (SCHED-GAP-17002) is the wake-table runner's external-fire
	// entry, wired by the daemon (SetWakeFirer). A func field, not a type:
	// the API package must not import a runner concrete. Nil = the fire
	// endpoint answers 503 (never a silent fake fire).
	wakeFirerFn func(ctx context.Context, id string) (any, bool, error)

	// observatorySnapshot (SCHED-GAP-1592) is the dashboard-side collector
	// behind /api/v1/observatory and /api/v1/observatory/stream. An
	// interface, not a concrete type, so neither package imports the other;
	// main.go wires them. Nil = fail-closed 503 (never an empty stream).
	observatorySnapshot observatorySnapshotter

	// resolvedConfig is the startup-time snapshot of the active
	// three-layer config served by GET /api/v1/config (SCHED-GAP-034).
	// Populated by main.go via SetResolvedConfig after TOML/env resolution.
	resolvedConfig ResolvedConfig

	// urgencyCalc computes engine-formula urgency scores for
	// GET /api/v1/queue (GAP-054). Built from the resolved interval range
	// (MinInterval/MaxInterval/NumLevels) by SetResolvedConfig; nil when
	// unconfigured or the range is unparseable — listQueue falls back to
	// priority-only scores in that case (tests construct the Server without
	// SetResolvedConfig).
	urgencyCalc *scheduler.UrgencyCalculator

	// blocksStore is the JSONL-backed deploy groups/templates store
	// (internal/blocks). Installed by main.go via SetBlocksStore; when nil
	// the /api/v1/groups* and /api/v1/templates* endpoints answer 503
	// (store not configured) instead of panicking.
	blocksStore *blocks.Store

	// fleetTomlPath is the resolved --config seed path (SCHED-GAP-219): the
	// config_drift block on /api/v1/status probes THIS file. Empty = the
	// historical default (~/.hermes/fleet.toml).
	fleetTomlPath string

	// hooks is the armed S13 lane-hook definition set (nil = not configured,
	// and every /api/v1/hooks route answers 503 rather than an empty list
	// that would read as "no hooks exist").
	hooks *lanehook.Set

	// readDeadline is the per-request deadline armed for the heavy DB-backed
	// read surfaces (SCHED-GAP-1575-B), installed by main.go via
	// SetReadTimeout from --api-read-timeout / SCHEDULER_API_READ_TIMEOUT /
	// [api] read_timeout. Zero = readTimeoutDefault (5s).
	readDeadline time.Duration

	// SCHED-GAP-1602: the resolved operator-authentication configuration.
	// Immutable after SetAuthConfig; read by the mutation gate (requireOperator)
	// without locking. A zero value means authOff — fail-closed: every test
	// Server without SetAuthConfig REFUSES mutations, never allows them.
	auth authConfig

	// readStepHook, when non-nil, is invoked with the step name as each
	// instrumented read step starts. It is the SCHED-GAP-1575-B test seam:
	// it lets a test stall a NAMED step deterministically and prove the
	// deadline trips naming that step. Production leaves it nil (one nil
	// check per step, no behavior change).
	readStepHook func(step string)

	// budgetSpends caches the per-project spend snapshot the
	// /api/v1/projects handler merges in (SCHED-GAP-1636) — the aggregate is
	// the endpoint's most expensive step and does not change meaningfully
	// between two seconds apart reads. See budget_spend_cache.go.
	budgetSpends budgetSpendCache

	// spendCacheTTL overrides budgetSpendCacheTTL when non-nil. Immutable
	// after SetBudgetSpendCacheTTL (zero value = package default), so the
	// readers need no lock.
	spendCacheTTL *time.Duration

	// featurePruneWeeks is the default prune window (weeks) for the
	// SCHED-GAP-131 dead-feature reaper (/api/v1/features/prune-candidates).
	// Immutable after SetFeaturePruneWeeks; zero = package default
	// (featurePruneWeeksDefault). The ?weeks= query overrides per request.
	featurePruneWeeks int

	// peerWindow (REMOTE-003 §2) is the peer-freshness window in seconds for
	// the /api/v1/peers surfaces. Immutable after SetPeerFreshnessWindow;
	// zero = database.PeerFreshnessWindowDefault (5m). A peer whose last
	// heartbeat is older renders stale=true — never "down".
	peerWindow int

	// fedReplay (REMOTE-008 §2.5) is the federation query replay window:
	// (caller, corr_id, op) → the reply already produced, so a retried
	// query returns the identical answer instead of re-reading. Built
	// lazily on the first federation query (it needs the clock seam, which
	// SetClock can install after construction); fedReplayOnce guards the
	// build.
	fedReplay     *federationReplay
	fedReplayOnce sync.Once

	// aggTransport (REMOTE-012 §5) is the aggregate's ask-side seam — the
	// per-peer transport the fan-out dials. Installed by main.go via
	// SetAggregateTransport (the bus client's Query, REMOTE-009); nil is a
	// documented posture: every leg renders as a named
	// transport_unavailable row and the aggregate still answers.
	aggTransport AggregateTransport

	// fedPolicy (REMOTE-013, federation-query-spec §4) is the per-caller
	// read policy for the federation query surface. Immutable after
	// SetFederationReadPolicy; the ZERO value is the deny-all policy —
	// every read refused with op_not_allowed — so a Server without an
	// armed policy is safe by construction (fail-closed, the SCHED-GAP-1602
	// posture carried to the read path).
	fedPolicy FederationReadPolicy

	// readPool (PERF-001-R3-R3) is the READ-ONLY handler pool opened by
	// database.OpenReadPool and installed via SetReadDB. The DB-backed GET
	// surfaces route their SELECTs through rdb() so they no longer queue
	// behind the boot orphan-resume pass (or any writer) on the single
	// serialized write connection. Nil (every test Server) = rdb() falls
	// back to s.db — the historical behavior, byte for byte.
	readPool *sql.DB

	// healthSnapshot (PERF-001-R3-R3) is the latest warm /api/v1/health DB
	// payload, refreshed by StartHealthRefresher (main.go) once per second
	// on the read pool. Non-nil = the handler serves active_ticks and the
	// stall census from here and issues NO cold SELECT on the hot path.
	healthSnapshot atomic.Pointer[healthSnapshot]

	// dbIntegrity (QA-CHS-195) is the boot-time quick_check probe outcome,
	// installed from process memory by SetDBIntegrity (main.go wires the
	// database.InitDBChecked result). The handler never RE-runs the probe —
	// that would put a full b-tree walk on the serialized read path — it
	// serves this boot stamp. Nil (every test Server without the setter) =
	// integrity "unknown", i.e. unprobed, never a fake "ok".
	dbIntegrity atomic.Pointer[dbIntegrityState]

	// healthRefresherStarted makes StartHealthRefresher idempotent.
	healthRefresherStarted atomic.Bool

	// auditMu/auditClosing/auditWG form the audit-write lifecycle. An audit
	// write runs on whatever goroutine produced the answer; a test (or a
	// future graceful-shutdown path) must be able to stop new writes and
	// wait for in-flight ones BEFORE closing the *sql.DB, otherwise a late
	// audit reports "sql: database is closed" during TempDir teardown.
	// DrainAudits takes the mutex, flips auditClosing, then waits.
	auditMu      sync.Mutex
	auditClosing bool
	auditWG      sync.WaitGroup
}

// SetAuthConfig installs the resolved operator-authentication configuration
// (SCHED-GAP-1602). main.go builds it from the --operator-token flag /
// SCHEDULER_OPERATOR_TOKEN env / [api] operator_token TOML layer (token
// mode), or --operator-user + --operator-password (basic mode), and calls
// this before the HTTP server starts. A Server that never receives it stays
// in authOff: the mutation gate answers 503 on every mutating route
// (fail-closed) while reads behave exactly as before.
func (s *Server) SetAuthConfig(cfg authConfig) {
	s.auth = cfg
}

// NewServer creates an API server.
func NewServer(db *sql.DB, loop *scheduler.Loop) *Server {
	s := &Server{
		db:            db,
		loop:          loop,
		failureWindow: 100, // default; override via SetFailureWindow
	}
	// Share the loop's clock (SCHED-GAP-169): uptime and every "age" surface
	// then measure on the same timeline as scheduling. A nil loop (unit tests)
	// keeps the wall clock.
	if loop != nil {
		s.SetClock(loop.Clock())
	} else {
		s.started = clock.Real().Now()
	}
	return s
}

// SetClock installs the clock this server reads time through (SCHED-GAP-169).
// nil keeps the current clock. Installing a clock re-anchors the uptime origin
// at that clock's instant, so a simulated run reports simulated uptime.
func (s *Server) SetClock(c clock.Clock) {
	if c == nil {
		return
	}
	s.clk.Set(c)
	s.started = c.Now()
}

// dbIntegrityState is one immutable boot-integrity stamp: the probe status
// (database.IntegrityStatusOK / FAILED / UNKNOWN) and the verbatim probe
// detail. Replaced wholesale by SetDBIntegrity; never mutated in place.
type dbIntegrityState struct {
	status string
	detail string
}

// SetDBIntegrity installs the boot-time database integrity probe outcome
// (QA-CHS-195) that /api/v1/health serves as db_integrity. The value comes
// from process memory (database.InitDBChecked), never from a live query: the
// endpoint's DB budget is for the health computes only, and a full
// quick_check walk must never queue behind (or block) the hot path. An
// unknown status value is coerced to "unknown" — never a fabricated "ok".
// detail is non-empty only for failed/unknown probes.
func (s *Server) SetDBIntegrity(status, detail string) {
	switch status {
	case database.IntegrityStatusOK, database.IntegrityStatusFailed, database.IntegrityStatusUnknown:
	default:
		status = database.IntegrityStatusUnknown
	}
	s.dbIntegrity.Store(&dbIntegrityState{status: status, detail: detail})
}

// SetObservatorySnapshot wires the dashboard-side collector behind
// /api/v1/observatory and /api/v1/observatory/stream (SCHED-GAP-1592).
// The implementation satisfies observatorySnapshotter (the dashboard's
// *Generator does, via CollectObservatory). Nil (never wired) = both routes
// fail closed with 503 — there is no honest snapshot to serve.
func (s *Server) SetObservatorySnapshot(o observatorySnapshotter) {
	s.observatorySnapshot = o
}

// clock returns the server's clock, never nil.
func (s *Server) clock() clock.Clock { return s.clk.Get() }

// clockStatus renders the server clock's mode + sim scale for /api/v1/health
// (SCHED-GAP-1632). The mode word is derived from the SAME clock.Describe()
// string the boot line prints ("real", "sim (scale=1000 …)"), so the API can
// never disagree with the boot log; an unknown/future implementation still
// reports mode "custom" (clock.Describe's contract). scale is 1 for the real
// clock and the current multiplier for a sim clock.
func (s *Server) clockStatus() map[string]interface{} {
	clk := s.clock()
	describe := clock.Describe(clk)
	scale := 1.0
	if sc, ok := clk.(interface{ Scale() float64 }); ok {
		scale = sc.Scale()
	}
	mode := describe
	// "sim (scale=… …)" → "sim"; describe is a single word for every
	// in-repo non-sim clock, kept verbatim ("real" / "fixed …" / "custom").
	if i := strings.IndexByte(describe, ' '); i >= 0 {
		mode = describe[:i]
	}
	return map[string]interface{}{
		"mode":  mode,
		"scale": scale,
	}
}

// SetFailureWindow sets the number of recent ticks per project used for the
// /api/v1/status per-project failure-rate breakdown (SCHED-GAP-018).
func (s *Server) SetFailureWindow(n int) {
	if n > 0 {
		s.failureWindow = n
	}
}

// SetDuckBrainHealth registers a provider for DuckBrain sync health so the
// status endpoint can surface fallback state (reachable, spool depth, etc).
func (s *Server) SetDuckBrainHealth(fn func() map[string]interface{}) {
	s.duckbrainHealth = fn
}

// SetReadTimeout arms the per-request deadline for the heavy DB-backed read
// surfaces (SCHED-GAP-1575-B): /api/v1/status, /api/v1/projects,
// /api/v1/namespaces, /api/v1/ticks and the JSONL-backed groups/templates
// lists. A step that exceeds it answers 504 with the helper name instead of
// hanging the handler on the single serialized SQLite connection.
//
// It also records the value on the resolved-config snapshot so
// GET /api/v1/config reports the ARMED deadline — the runtime deadline and
// the introspection surface are one value, never two that can drift.
// A non-positive value is ignored (the readTimeoutDefault of 5s applies);
// the flag/env/TOML layers treat <= 0 the same way.
func (s *Server) SetReadTimeout(d time.Duration) {
	if d <= 0 {
		return
	}
	s.readDeadline = d
	s.resolvedConfig.APIReadTimeout = d.String()
}

// SetBlocksStore installs the JSONL-backed deploy groups/templates store
// served by the /api/v1/groups* and /api/v1/templates* endpoints (including
// the template deploy action). main.go resolves the store paths (--db dir by
// default, --groups-file/--templates-file or [scheduler] TOML overrides) and
// calls this before the HTTP server starts. A Server without a store answers
// 503 on those routes.
func (s *Server) SetBlocksStore(st *blocks.Store) {
	s.blocksStore = st
}

// Handler returns an http.Handler for all API routes.
//
// SCHED-GAP-1602: mutating routes are gated behind requireOperator (see
// auth_gate.go for the threat model and the fail-closed contract). The gate
// lives INSIDE the handlers, not as mux middleware, so the read surface is
// untouched and every gated handler keeps its own 405 semantics for wrong
// methods.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", s.health)
	// SCHED-GAP-204-A: DB-free liveness probe. Registered next to health so
	// the ops watchdog can cheap-probe here first; see live's doc comment.
	mux.HandleFunc("/api/v1/live", s.live)
	mux.HandleFunc("/api/v1/status", s.status)
	mux.HandleFunc("/api/v1/config", s.config)
	mux.HandleFunc("/api/v1/projects", s.handleProjects)
	// S13 lane hooks: file is the source of truth, these are the read plan and
	// the validated writer.
	// SCHED-GAP-17002: wake tables.
	mux.HandleFunc("/api/v1/wakes", s.wakeRoute)
	mux.HandleFunc("/api/v1/wakes/", s.wakeRoute)

	mux.HandleFunc("/api/v1/hooks", s.handleHooks)
	mux.HandleFunc("/api/v1/hooks/plan", s.handleHookPlan)
	mux.HandleFunc("/api/v1/hooks/reload", s.handleHookReload)
	mux.HandleFunc("/api/v1/hooks/{id}", s.handleHookItem)
	mux.HandleFunc("/api/v1/projects/", s.handleProjectByID)
	// SCHED-GAP-1587: lane tree views. /lanes/tree is the hierarchical
	// parent→children surface resolved through database.BuildLaneTree;
	// /lanes is the flat listing kept for backward compatibility but
	// deprecated in docs/api.md §5 in favour of the tree.
	mux.HandleFunc("/api/v1/lanes/tree", s.handleLanesTree)
	mux.HandleFunc("/api/v1/lanes", s.handleLanes)
	// SCHED-GAP-1700: the lane relationship map — many-to-many parent/child
	// references between lanes, within or across namespaces. REFERENCE ONLY:
	// nothing in internal/scheduler reads lane_links, so no scheduling field
	// can move when a link is written. The trailing-slash subtree carries the
	// five traversal reads (parents/children/ancestors/descendants/ancestor).
	mux.HandleFunc("/api/v1/links", s.handleLinks)
	mux.HandleFunc("/api/v1/links/", s.handleLinkSub)
	mux.HandleFunc("/api/v1/cadence", s.cadence)
	mux.HandleFunc("/api/v1/namespaces", s.handleNamespaces)
	mux.HandleFunc("/api/v1/namespaces/", s.handleNamespaceByID)
	// JSONL-backed deploy groups + templates (internal/blocks).
	mux.HandleFunc("/api/v1/groups", s.handleGroups)
	mux.HandleFunc("/api/v1/groups/", s.handleGroupByID)
	mux.HandleFunc("/api/v1/templates", s.handleTemplates)
	mux.HandleFunc("/api/v1/templates/", s.handleTemplateByID)
	mux.HandleFunc("/api/v1/ticks", s.handleTicks)
	mux.HandleFunc("/api/v1/ticks/", s.handleTickByID)
	mux.HandleFunc("/api/v1/evaluate", s.evaluate)
	mux.HandleFunc("/api/v1/pause", s.pause)
	mux.HandleFunc("/api/v1/resume", s.resume)
	mux.HandleFunc("/api/v1/events", s.events)
	// CTL-002: the live push counterpart of the poll-only event log above —
	// one SSE connection instead of a client poll loop.
	mux.HandleFunc("/api/v1/events/stream", s.eventsStream)
	// SCHED-GAP-1592: the Observatory — one snapshot JSON (poll fallback)
	// and its SSE live stream. Both fail closed (503) without a wired
	// collector.
	mux.HandleFunc("/api/v1/observatory", s.observatoryGet)
	mux.HandleFunc("/api/v1/observatory/stream", s.observatoryStream)
	// SCHED-GAP-1654: ticks lost to gateway unavailability (503 / 429 /
	// refused dial), counted by error class and lane over the last 24h from
	// the spawn path's gateway_availability events.
	mux.HandleFunc("/api/v1/gateway-errors", s.handleGatewayErrors)
	mux.HandleFunc("/api/v1/queue", s.queue)
	mux.HandleFunc("/api/v1/openapi.json", s.openapi)
	// SCHED-GAP-156: the single read-only fleet-metrics endpoint (one request
	// answers spawns/deferrals/nudges/ticks/durations/drains/outcomes).
	mux.HandleFunc("/api/v1/metrics", s.metrics)
	// SCHED-GAP-131: per-feature live usage counters + the dead-feature
	// reaper's prune-candidate list (flag only, no auto-delete).
	mux.HandleFunc("/api/v1/features", s.features)
	mux.HandleFunc("/api/v1/features/prune-candidates", s.featurePruneCandidates)
	// REMOTE-003 (§2): the federation peer registry — operator-token gated
	// like every other mutating surface (see server_peers.go for the
	// rendering law: stale + last_contact, never "down").
	mux.HandleFunc("/api/v1/peers", s.handlePeers)
	mux.HandleFunc("/api/v1/peers/", s.handlePeerByID)
	// SCHED-GAP-1665: the AGENT registry — the inventory of execution
	// targets work can be handed to (name, capabilities, endpoint), backing
	// targeted tick dispatch. Operator-gated on every route, reads included
	// (fleet topology: agent names, capabilities, relay endpoints).
	mux.HandleFunc("/api/v1/agents", s.handleAgents)
	mux.HandleFunc("/api/v1/agents/", s.handleAgentByName)
	// REMOTE-008 (federation-query-spec §2 + §3 HTTP row): the read half of
	// federation — one envelope, one internal entry point, every transport
	// an adapter. Operator-gated (spec §4: fail-closed, no credential
	// configured = 503); every answered query writes an audit row.
	mux.HandleFunc("/api/v1/federation/query", s.handleFederationQuery)
	mux.HandleFunc("/api/v1/federation/catalogue", s.handleFederationCatalogue)
	// SCHED-GAP-1670: read-only cooldown-pin residue detector — enabled
	// lanes whose live cooldown_s sits strictly BELOW their own pin.
	mux.HandleFunc("/api/v1/cooldown/residue", s.cooldownResidue)
	return mux
}

// health returns server health status.
//
// The DB-free liveness counterpart is /api/v1/live (SCHED-GAP-204-A): the
// ops watchdog probes that route first and falls back to this one for the
// rich payload.
//
// SCHED-GAP-1575-B: this surface is DB-backed, so its DB calls run under
// a 1s deadline (livenessTimeout) derived from the request context — a health
// probe that cannot answer within a second is not healthy, and it must fail
// fast (504 naming the stalled helper) instead of queueing behind tick work
// on the single serialized SQLite connection.
//
// PERF-001-R3-R3: the reads go through the read-only pool (rdb), and
// active_ticks + the stall census are additionally served from the warm
// health snapshot when the boot refresher has produced one — the hot path
// then issues NO cold SELECT at all (the 16.7 GB-copy boot probe measured
// 504 at 1.001s at t+1s and t+5s when this handler had to count through the
// serialized connection the boot pass was holding). A Server without a
// refresher (every test) computes inline under the same deadline, byte for
// byte the pre-row behavior.
func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, 405, "GET only")
		return
	}
	ctx, obs := s.newRequestDeadline(r.Context(), "health", livenessTimeout)
	defer obs.finish()
	var activeTicks int
	var stall map[string]*StallCensusEntry
	if snap := s.healthSnapshot.Load(); snap != nil {
		obs.enter("healthSnapshot")
		activeTicks = snap.activeTicks
		stall = snap.stall
	} else {
		obs.enter("countActiveTicks")
		activeTicks = countActiveTicks(ctx, s.rdb())
		if !obs.check(w, ctx) {
			return
		}
		stall = stallCensus(ctx, s.rdb())
	}
	if !obs.check(w, ctx) {
		return
	}
	dbOK := "connected"
	obs.enter("PingContext")
	// Ping on the read pool: a no-op round trip that never takes a SQLite
	// lock, so it cannot queue behind the boot pass even on the first second.
	if err := s.rdb().PingContext(ctx); err != nil {
		if !obs.check(w, ctx) {
			return
		}
		dbOK = "error: " + err.Error()
	}
	if !obs.check(w, ctx) {
		return
	}
	lastEval := s.loop.LastEvalTime()
	// last_evaluation is RFC3339. Zero time serializes as "0001-01-01T00:00:00Z"
	// when the loop has never evaluated yet — callers can compare against
	// evaluation_age_seconds (which is 0 in that case) instead.
	var lastEvalStr string
	var evalAge float64
	if lastEval.IsZero() {
		lastEvalStr = ""
		evalAge = 0
	} else {
		lastEvalStr = lastEval.UTC().Format(time.RFC3339)
		evalAge = s.clock().Since(lastEval).Seconds()
	}
	// QA-CHS-195: the boot integrity probe stamp. Served from process memory
	// (see SetDBIntegrity) so the hot path never pays for it. "unknown" is the
	// honest no-probe value — `db: connected` alone must never be the only db
	// signal. When the probe FAILED the overall status degrades, so a watcher
	// keying on "status" also sees the damage.
	integrityStatus := database.IntegrityStatusUnknown
	integrityDetail := ""
	overallStatus := "ok"
	if st := s.dbIntegrity.Load(); st != nil {
		integrityStatus = st.status
		integrityDetail = st.detail
		if integrityStatus == database.IntegrityStatusFailed {
			overallStatus = "degraded"
		}
	}
	httpCount, execCount := s.loop.SpawnMethodCounts()
	payload := map[string]interface{}{
		"status": overallStatus,
		// SCHED-GAP-1738: the scheduler's own identity — the same id the
		// federation envelope carries as "peer". Without this, an operator
		// probing /api/v1/health cannot tell WHICH scheduler answered.
		"scheduler_id": database.SchedulerID(),
		// SCHED-GAP-148: version + build identity. The human-facing version
		// string stays first in source order as the operator summary;
		// build_sha/build_time are the machine-comparable fields (the
		// freshness guard and any restart script read build_sha). Same
		// resolution seam as version: ldflags injection wins, then vcs
		// build info, then "unknown".
		"version":    version.Current(),
		"build_sha":  version.CurrentCommit(),
		"build_time": version.CurrentBuildDate(),
		// SCHED-GAP-1632: the daemon's clock mode + sim scale, from the same
		// clock.Describe() source the boot line ("TIME: clock sim (scale=…)")
		// prints. Without this, a --simulate daemon is indistinguishable
		// from a real one on the API surface.
		"clock":                  s.clockStatus(),
		"uptime":                 s.clock().Since(s.started).String(),
		"db":                     dbOK,
		"active_ticks":           activeTicks,
		"last_evaluation":        lastEvalStr,
		"evaluation_age_seconds": evalAge,
		"spawns_http":            httpCount,
		"spawns_exec":            execCount,
		// SCHED-GAP-080: transient gateway spawn failures since restart
		// (auth rejections never counted), alongside the spawn counters.
		"gateway_errors": s.loop.GatewayErrorCount(),
		// SCHED-GAP-1755 AC 2: per-family stall census — stalls_24h and the
		// stall rate by namespace, with the per-turn deadline value armed per
		// family ('0s' = exempt). Present whenever the census query answers;
		// a fresh/dry fleet carries the empty map. PERF-001-R3-R3: served
		// from the warm snapshot when one exists.
		"stall_census": stall,
		// QA-CHS-195: boot integrity probe verdict (ok|failed|unknown) plus
		// the verbatim probe detail — the failing page/tree and the probe
		// policy (page budget) live HERE, next to the corrupted thing, on
		// the surface the ops watchdog already watches. Present on every
		// response; "unknown" means the boot probe did not issue a verdict.
		"db_integrity":        integrityStatus,
		"db_integrity_detail": integrityDetail,
	}
	writeJSON(w, 200, payload)
}

// live is the DB-free liveness probe (SCHED-GAP-204-A). The daemon opens ONE
// serialized SQLite connection, so the DB-backed /api/v1/health can queue
// behind tick work for seconds under a saturated fleet. This handler answers
// from process memory only — version/uptime fields — and must never touch
// s.db, the loop, or any DB-backed helper (TestLiveRoute_NoDBInteraction
// panics the DB on use and proves the route still answers). The ops watchdog
// probes it first; /api/v1/health remains the rich fallback.
func (s *Server) live(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, 405, "GET only")
		return
	}
	writeJSON(w, 200, map[string]interface{}{
		"status":    "ok",
		"version":   version.Current(),
		"build_sha": version.CurrentCommit(),
		"uptime":    s.clock().Since(s.started).String(),
		"started":   s.started.UTC().Format(time.RFC3339),
	})
}

// status returns fleet overview.
//
// SCHED-GAP-1575-B: the handler issues ~12 sequential DB calls on ONE
// serialized SQLite connection (SetMaxOpenConns(1), busy_timeout=5000), so a
// single stalled helper used to hang the whole response with no bytes and no
// status code. Every step below now runs under a per-request deadline
// (default 5s: --api-read-timeout / SCHEDULER_API_READ_TIMEOUT /
// [api] read_timeout) derived from the REQUEST context, and the first step
// that blows the budget answers 504 Gateway Timeout naming that step
// ({"error":"deadline exceeded","helper":"<step>","detail":...}) instead of
// hanging. A request that runs past 80% of the budget also emits ONE WARN
// line naming the slowest step (requestDeadline.finish), so an operator can
// see WHICH of the 12 calls is stalling before the deadline trips.
//
// Live re-probe 2026-09-24 ~07:00 local, pre-fix (the wedge this row closes):
//
//	GET /api/v1/live     -> 200 in 0.6ms
//	GET /api/v1/config   -> 200 in 0.3ms
//	GET /api/v1/projects -> 200 in 0.17s
//	GET /api/v1/status   -> curl exit 000 after an 8s bound, 0 bytes received
//
// /api/v1/status was the only stuck route. Suspects named in the row:
// spendByCostSource (PERF-001, ~43ms on 254k events rows),
// computeProjectFailureRates (SCHED-PERF-002, 18-30s on 368 projects) and
// configDriftBlock (re-reads the live ~/.hermes/fleet.toml on every hit).
func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, 405, "GET only")
		return
	}
	// SCHED-GAP-1575-B: request-scoped deadline. The context is derived from
	// r.Context() (never a bare context.Background()), so a client that goes
	// away also cancels the in-flight queries.
	ctx, obs := s.newRequestDeadline(r.Context(), "status", s.readTimeout())
	defer obs.finish()

	// SCHED-GAP-16976: OPTIONAL sections answer best-effort. Each runs under
	// its own short budget; when it cannot finish, the section is NAMED in the
	// response's "partial" list and the handler still returns 200 with the
	// required fields (active_ticks, paused, build_sha, ...). Before this, a
	// single slow section turned the whole surface into a 504 and the operator
	// learned nothing at all.
	partial := make([]string, 0, 8)
	softSection := func(step string, fn func(context.Context)) {
		sctx, cancel := context.WithTimeout(ctx, softSectionBudget)
		defer cancel()
		obs.enter(step)
		fn(sctx)
		if err := sctx.Err(); err != nil {
			partial = append(partial, step)
			log.Printf("WARN: /api/v1/status section %q skipped (%v) — answering with the required fields (SCHED-GAP-16976)", step, err)
		}
	}

	// PERF-001-R3-R3: every DB step below routes through the read-only pool
	// (rdb) so the boot orphan-resume pass — or any writer holding the single
	// serialized write connection — can no longer queue these SELECTs. The
	// measured boot-window failure this closes: on the 16.7 GB copy, /status
	// answered 5.17s at t+5s (the deadline) with computeProjectFailureRates
	// and countRecentOutcomes stalled behind boot writes on pprof.

	obs.enter("ListProjects")
	projects, err := database.ListProjects(ctx, s.rdb(), true)
	if !obs.check(w, ctx) {
		return
	}
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	// GAP-047: auto-disable policy comes from the startup resolved-config
	// snapshot. A Server built without SetResolvedConfig (tests) carries the
	// zero value → threshold == 0 → feature off, no panic.
	adThreshold := s.resolvedConfig.AutoDisableFailureRate
	adMinTicks := s.resolvedConfig.AutoDisableMinTicks
	obs.enter("countActiveTicks")
	activeTicks := countActiveTicks(ctx, s.rdb())
	if !obs.check(w, ctx) {
		return
	}
	obs.enter("countRecentOutcomes")
	recentOutcomes := countRecentOutcomes(ctx, s.rdb())
	if !obs.check(w, ctx) {
		return
	}
	// SCHED-GAP-205: informational 24h counter for the zero-assistant
	// false-green shape the tightened completion gate now fails at spawn
	// time — operators watch it drain to 0 to verify the live fix.
	obs.enter("countZeroOutputCommitted24h")
	zeroOutputCommitted24h := countZeroOutputCommitted24h(ctx, s.rdb())
	if !obs.check(w, ctx) {
		return
	}
	// Optional: measured 18-30s on 368 projects before SCHED-PERF-002.
	var failureRates map[string]ProjectFailureRate
	softSection("computeProjectFailureRates", func(sctx context.Context) {
		failureRates = computeProjectFailureRates(sctx, s.rdb(), s.failureWindow, adThreshold, adMinTicks)
	})
	// PERF-001: serve last_evaluation from the loop's in-memory state when a
	// loop is attached. evaluate() sets lastEval immediately BEFORE emitting
	// the 'evaluation started' event (internal/scheduler/tick_process.go), so
	// LastEvalTime() is the exact same timestamp the events-table query would
	// return — zero cost instead of a full scan of the events table (no index
	// on message; measured ~43ms on 254k rows). Serialization matches the
	// health handler (RFC3339 UTC, zero time → empty string). getLastEvalTime
	// remains the no-loop fallback (used by tests).
	var lastEval string
	if s.loop != nil {
		if t := s.loop.LastEvalTime(); !t.IsZero() {
			lastEval = t.UTC().Format(time.RFC3339)
		}
	} else {
		obs.enter("getLastEvalTime")
		lastEval = getLastEvalTime(ctx, s.rdb())
		if !obs.check(w, ctx) {
			return
		}
	}
	// ADV-R09/G8: the effective budget from the budget authority chain —
	// the Loop the resolved --budget/SCHEDULER_BUDGET/TOML value built.
	budgetTotal := s.effectiveBudget()
	// SCHED-GAP-1696: the admission-law violation count — the operator-visible
	// number that must read 0 (enabled foremen all tasks, enabled satellites
	// all cooldown, every enabled foreman in a tasks-mode namespace).
	nsAdmission := map[string]string{}
	if nss, nerr := database.ListNamespaces(ctx, s.rdb(), false); nerr == nil {
		for _, ns := range nss {
			nsAdmission[ns.ID] = ns.AdmissionMode
		}
	}
	admissionLawViolations := len(scheduler.AdmissionLawViolations(projects, nsAdmission))
	status := map[string]interface{}{
		// SCHED-GAP-148: build identity on the fleet-overview endpoint too.
		// version is the operator-facing summary; build_sha is the field the
		// freshness guard (ops/check-daemon-freshness.sh) compares against
		// the newest commit touching admission/scheduling code, and
		// build_time is the RFC3339 build stamp. All three come from
		// internal/version — never a literal.
		"version":         version.Current(),
		"build_sha":       version.CurrentCommit(),
		"build_time":      version.CurrentBuildDate(),
		"active_projects": len(projects),
		"active_ticks":    activeTicks,
		"paused":          s.loop != nil && s.loop.IsPaused(),
		"recent_outcomes": recentOutcomes,
		// SCHED-GAP-205: informational 24h counter for the zero-assistant
		// false-green shape the tightened completion gate now fails at
		// spawn time — watch it drain to 0 to verify the live fix.
		"zero_output_committed_24h": zeroOutputCommitted24h,
		// SCHED-GAP-1696: enabled lanes whose admission contradicts their class
		// (foreman=tasks, everything else=cooldown) + foremen outside a
		// tasks-mode namespace. Reads 0 on a clean fleet.
		"admission_law_violations": admissionLawViolations,
		"projects_failure_rates":   failureRates,
		"failure_window":           s.failureWindow,
		"last_evaluation":          lastEval,
		// ADV-R09/G8 — budget authority chain. budget_total was a literal
		// 100 at this spot (coincidentally equal to the --budget flag
		// DEFAULT, which is what a hardcoded surface pretends to report);
		// it now flows from the loop the flag/env/TOML resolution built.
		// The full chain: TOML [scheduler] weight_budget <
		// SCHEDULER_BUDGET env < --budget flag, resolved in main.go, single
		// source = the Loop. budget_source records the layer that owned the
		// effective value (main.go passes it via SetResolvedConfig;
		// "flag-default:100" means NO layer configured it — the documented
		// unset behavior is "fall back to the --budget default of 100
		// weight units", NOT a money budget: weight units are scheduling
		// admission currency, per-project USD caps live in
		// daily/weekly/final_budget_usd).
		"budget_total":  budgetTotal,
		"budget_source": s.budgetSource(),
		"auto_disable": map[string]interface{}{
			"enabled":   adThreshold > 0,
			"threshold": adThreshold,
			"window":    s.failureWindow,
			"min_ticks": adMinTicks,
		},
	}
	// Optional: lease board walk. A failure now degrades ONE field instead of
	// failing the request — the required fields are already in hand.
	var usagePools []database.UsagePoolLease
	softSection("usagePoolStats", func(sctx context.Context) {
		pools, err := database.UsagePoolStats(sctx, s.rdb())
		if err != nil {
			log.Printf("WARN: /api/v1/status usage-pool stats unavailable: %v", err)
			return
		}
		usagePools = pools
	})
	if usagePools != nil {
		status["usage_pools"] = usagePools
	}
	// ADV-R09/G8 — spend reality block: what "recorded spend" actually is.
	// Splits ticks.cost_usd by cost_source so measured/gateway money is
	// never silently blended with the estimate tier, and states the price
	// vintage the USD figures were priced at (as-of + provenance of the
	// sticker maps). One GROUP BY, no per-project loop.
	softSection("spendByCostSource", func(sctx context.Context) {
		status["spend"] = s.spendByCostSource(sctx)
	})
	// SCHED-GAP-107: active bump badge + remaining count per project.
	status["bumps"] = listActiveBumps(projects)
	// SCHED-GAP-112 / S12 §9.4: live wave load. ONE indexed query over
	// running ticks (no per-project loop, <2ms budget per S12 §14) —
	// workers NEVER enter active_ticks (W1/W3).
	var waves []activeWave
	softSection("listRunningWaves", func(sctx context.Context) {
		waves = s.listRunningWaves(sctx)
	})
	// SCHED-GAP-177: non-code family output rollup — the fleet-level view
	// of the qa/pm/sync/dogfood counters (lanes, lifetime output ticks,
	// worst zero-output streak, lanes at the alert threshold).
	softSection("laneFamilyOutputTotals", func(sctx context.Context) {
		status["lane_output_families"] = laneFamilyOutputTotals(sctx, s.rdb())
	})
	status["wave_depth_total"] = waveDepthTotal(waves)
	softSection("waveWorkersCapConfigured", func(sctx context.Context) {
		status["wave_workers_cap_configured"] = waveWorkersCapConfigured(sctx, s.rdb())
	})
	status["waves"] = waves
	// SCHED-GAP-115 (S12 §11): attributed wave cost — the cost twin of
	// wave_depth_total. Sum of tick_workers.cost_usd over running waves;
	// attribution-only figures (W4), so this is what the replica holds,
	// not an additive fleet total.
	softSection("runningWaveCostTotal", func(sctx context.Context) {
		status["wave_cost_total"] = s.runningWaveCostTotal(sctx)
	})
	// GAP-043: zero-select diagnostics — consecutive zero-select evals with
	// eligible projects present, and the eligible count at the last one.
	if s.loop != nil {
		zsCount, zsEligible, zsLast := s.loop.ZeroSelectStats()
		status["zero_select_consecutive"] = zsCount
		status["zero_select_eligible"] = zsEligible
		status["zero_select_last_at"] = zsLast
		// SCHED-GAP-080: transient gateway spawn failures since restart
		// (auth rejections never counted), alongside the health endpoint's
		// spawns_http/spawns_exec counters.
		status["gateway_errors"] = s.loop.GatewayErrorCount()
		// SCHED-GAP-117: the armed per-turn gateway POST deadline (0 =
		// disabled; a stalled POST fails the tick as "stalled" before
		// --tick-timeout).
		status["gateway_response_timeout"] = s.loop.GatewayResponseTimeout().String()
		// SCHED-GAP-1681: the armed transient-retry count (0 = single
		// attempt) sits next to its GAP-117 sibling so the knob is
		// introspectable from the same surface.
		status["gateway_transient_retries"] = s.loop.GatewayTransientRetries()
		// SCHED-GAP-155: per-reason admission-decision counters, so an
		// operator can see WHY projects are not spawning without grepping
		// the scheduler log. Every reason in the vocabulary is present
		// (0 = never seen this process), plus "admitted:<namespace>"
		// totals and "passes". Counterpart of the `ADMIT ` log lines.
		status["admission_counters"] = s.loop.AdmissionCounters()
		status["tasks_no_actionable_skips"] = scheduler.CheapAdmissionSkipCount()
		// SCHED-GAP-17007 M2: the process-lifetime count of event-stasis
		// skips — event-driven lanes (projects.event_source set) skipped
		// pre-row because their stream produced nothing since the last
		// spawn. Own field, same register as tasks_no_actionable_skips.
		status["event_stasis_skips"] = scheduler.EventStasisSkipCount()
		// SCHED-GAP-1678: the process-lifetime count of board-unchanged
		// skips — a skip increments WITHOUT a tick row existing, so
		// counting tick rows undercounts the gate's work. Own field (not
		// folded into admission_counters) because it is counted at the
		// packers' selection site, once per lane per pass.
		status["board_unchanged_skips"] = s.loop.BoardUnchangedSkips()
		// SCHED-GAP-1594: whether the per-tick git push is disabled
		// (--disable-tick-push). false = per-tick push runs at tick exit
		// (SCHED-GAP-1694, default); true = web-primary updates, the
		// fleet-strand-push cron is the only remaining pusher.
		status["tick_push_disabled"] = s.loop.TickPushDisabled()
		// PERF-001-R2: the pass-attribution block behind this endpoint's own
		// p50/p99, reconciled with PERF-001-R3's lock restructure.
		// eval_pass is the evaluate() DECISION window (the evalMu-serialized
		// Phase 1a-1c an operator read used to queue behind), eval_in_flight
		// is true only while that window is open, read_path_lock_site states
		// the read path's lock discipline as a fact (after R3 there is NO
		// Loop.mu site on this handler, so a reader cannot mistake "no
		// numbers" for "not measured"), and stages decomposes the window by
		// phase. Zero samples = "no pass has completed in this process",
		// never a derived zero.
		status["lock_attribution"] = s.loop.LockAttribution()
		// PERF-001-R2: the armed block profile, so an operator can tell
		// "the profile is off" from "the profile is armed and found
		// nothing" before trusting GET /debug/pprof/block.
		status["block_profile"] = s.loop.BlockProfileState()
	}
	if s.duckbrainHealth != nil {
		status["duckbrain"] = s.duckbrainHealth()
	}
	// SCHED-GAP-170 (observability): the gateway-health admission gate's armed
	// state and cached verdict. Deliberately OUTSIDE the loop guard above: the
	// gate is package state, and the question this block answers — "is the gate
	// even armed?" — must be answerable on a daemon whose loop never got a
	// gateway client, which is exactly the shape that was silently ungated
	// before.
	status["gateway_health_gate"] = gatewayHealthGateStatusBlock(s.loop)
	// SCHED-GAP-219: the config-drift tripwire (formerly the ops script's
	// --verify) as an API surface — DB operator pins vs the seed fleet.toml.
	softSection("configDriftBlock", func(sctx context.Context) {
		status["config_drift"] = s.configDriftBlock(sctx, s.rdb())
	})
	// The response states its own completeness: absent "partial" means every
	// section answered.
	if len(partial) > 0 {
		status["partial"] = partial
	}
	writeJSON(w, 200, status)
}

// authConfig returns the installed auth configuration (SCHED-GAP-1602);
// requireOperator reads it once per mutating request.
func (s *Server) authConfig() authConfig {
	return s.auth
}

// evaluate triggers a forced evaluation cycle.
//
// SCHED-GAP-1602: gated — identity required (fleet-wide action).
func (s *Server) evaluate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, 405, "POST only")
		return
	}
	if !s.requireOperator(w, r, "-") {
		return
	}
	s.loop.ForceEvaluate()
	writeJSON(w, 200, map[string]string{"status": "evaluation triggered"})
}

// activeBump is one entry in the /api/v1/status "bumps" array (SCHED-GAP-107).
type activeBump struct {
	Project        string `json:"project"`
	RemainingTicks int    `json:"remaining_ticks"`
	CooldownS      int    `json:"cooldown_s"`
	Reason         string `json:"reason"`
	StartedAt      string `json:"started_at"`
}

// listActiveBumps extracts the active-bump view from a project list. An
// empty (non-nil) slice is returned when no project is bumped so the status
// JSON carries "bumps": [] rather than null.
func listActiveBumps(projects []database.Project) []activeBump {
	out := make([]activeBump, 0)
	for _, p := range projects {
		if !p.BumpActive {
			continue
		}
		out = append(out, activeBump{
			Project:        p.Name,
			RemainingTicks: p.BumpRemainingTicks,
			CooldownS:      p.BumpCooldownS,
			Reason:         p.BumpReason,
			StartedAt:      p.BumpStartedAt,
		})
	}
	return out
}

// activeWave is one entry in the /api/v1/status "waves" array (SCHED-GAP-112,
// S12 §9.4) — an in-flight tick dispatching worker sessions. Cost is the
// attributed per-worker sum for this wave so far (SCHED-GAP-115, S12 §11):
// 0 until attribution rows exist, attribution-only (W4).
type activeWave struct {
	Project     string  `json:"project"`
	TickID      string  `json:"tick_id"`
	Namespace   string  `json:"namespace"`
	WorkerCount int     `json:"worker_count"`
	Cost        float64 `json:"cost"`
	StartedAt   string  `json:"started_at"`
	AgeS        int64   `json:"age_s"`
}

// listRunningWaves builds the /api/v1/status waves view from the running-wave
// rows (one indexed query). AgeS is seconds since started_at; a started_at
// that fails to parse as RFC3339 yields age 0 rather than an error — the
// status surface must never 500 on a dirty row. An empty (non-nil) slice is
// returned when no wave is running so the JSON carries "waves": [] rather
// than null (the bumps convention).
func (s *Server) listRunningWaves(ctx context.Context) []activeWave {
	rows, err := database.ListRunningWaves(ctx, s.rdb())
	if err != nil {
		log.Printf("status: list running waves: %v", err)
		return make([]activeWave, 0)
	}
	// SCHED-GAP-115: per-tick attributed cost — one indexed join, shared
	// with runningWaveCostTotal. A failed lookup leaves costs at 0 (the
	// status surface must never 500 on a dirty read).
	costs, _, err := database.RunningWaveCosts(ctx, s.rdb())
	if err != nil {
		log.Printf("status: running wave costs: %v", err)
		costs = nil
	}
	out := make([]activeWave, 0, len(rows))
	for _, w := range rows {
		var age int64
		if ts, err := time.Parse(time.RFC3339, w.StartedAt); err == nil {
			age = int64(s.clock().Since(ts).Seconds())
			if age < 0 {
				age = 0
			}
			// Normalize to RFC3339 UTC, matching the bumps convention
			// (activeBump.StartedAt) and last_evaluation.
			w.StartedAt = ts.UTC().Format(time.RFC3339)
		}
		out = append(out, activeWave{
			Project:     w.Project,
			TickID:      w.TickID,
			Namespace:   w.NamespaceID,
			WorkerCount: w.WorkerCount,
			Cost:        costs[w.TickID],
			StartedAt:   w.StartedAt,
			AgeS:        age,
		})
	}
	return out
}

// runningWaveCostTotal sums the attributed per-worker cost over all running
// waves (SCHED-GAP-115) — /api/v1/status wave_cost_total. A failed query
// returns 0 (attribution is observability; a dirty read must never 500 the
// status surface).
func (s *Server) runningWaveCostTotal(ctx context.Context) float64 {
	_, total, err := database.RunningWaveCosts(ctx, s.rdb())
	if err != nil {
		log.Printf("status: running wave costs: %v", err)
		return 0
	}
	return total
}

// waveDepthTotal sums worker_count over the running-wave rows — the fleet's
// live worker-process load. It is deliberately NOT active_ticks: a 3-worker
// wave is one tick (W1/W3) but three workers.
func waveDepthTotal(waves []activeWave) int {
	total := 0
	for _, w := range waves {
		total += w.WorkerCount
	}
	return total
}

// waveWorkersCapConfigured reports whether any namespace sets
// wave_workers_cap > 0 (S12 §9.4). DB errors degrade to false, never a 500.
func waveWorkersCapConfigured(ctx context.Context, db *sql.DB) bool {
	ok, err := database.WaveWorkersCapConfigured(ctx, db)
	if err != nil {
		log.Printf("status: wave workers cap configured: %v", err)
		return false
	}
	return ok
}

// pause suspends the scheduler loop.
//
// SCHED-GAP-1602: gated — identity required (this is the fleet-wide halt
// the row's threat model names).
func (s *Server) pause(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, 405, "POST only")
		return
	}
	if !s.requireOperator(w, r, "-") {
		return
	}
	s.loop.Pause()
	writeJSON(w, 200, map[string]string{"status": "paused"})
}

// resume unpauses the scheduler loop.
//
// SCHED-GAP-1602: gated — identity required (fleet-wide action).
func (s *Server) resume(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, 405, "POST only")
		return
	}
	if !s.requireOperator(w, r, "-") {
		return
	}
	s.loop.Resume()
	writeJSON(w, 200, map[string]string{"status": "resumed"})
}
