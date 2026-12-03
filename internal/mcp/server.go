package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/coding-hermes/scheduler/internal/blocks"
	"github.com/coding-hermes/scheduler/internal/bus"
	"github.com/coding-hermes/scheduler/internal/clock"
	"github.com/coding-hermes/scheduler/internal/lanehook"
	"github.com/coding-hermes/scheduler/internal/scheduler"
	"github.com/coding-hermes/scheduler/internal/version"
)

// Server is the MCP-over-HTTP server for Hermes integration.
type Server struct {
	// clk is the server's time seam (SCHED-GAP-169). NewServer seeds it from
	// the loop's clock so MCP-written timestamps share the scheduler's
	// timeline; the zero value reads as the wall clock.
	clk  clock.Seam
	db   *sql.DB
	loop *scheduler.Loop
	// blocksStore is the JSONL-backed deploy groups/templates store
	// (internal/blocks), shared with the API server. Installed by main.go
	// via SetBlocksStore; when nil the blocks tools answer a clear
	// configuration error instead of panicking.
	blocksStore *blocks.Store
	// hooks is the armed lane-hook definition set (S13), shared with the tick
	// path via SetHooks. nil = the hooks tools answer an explicit
	// configuration error (fail-closed), never an empty list.
	hooks *lanehook.Set
	// wakeFirer (SCHED-GAP-17002) is the wake-table runner's external-fire
	// entry, installed by main.go via SetWakeFirer. nil = wakes_fire answers
	// an explicit configuration error instead of pretending to fire.
	wakeFirer func(ctx context.Context, id string) (any, bool, error)
	// observatoryCollector (SCHED-GAP-1592) is the dashboard-side snapshot
	// collector behind the observatory_snapshot tool. An interface so the
	// MCP package does not import the dashboard; nil = the tool answers an
	// explicit configuration error (fail-closed, never fabricated data).
	observatoryCollector interface {
		CollectObservatory(window, namespace string) (json.RawMessage, error)
	}
	// started is when this server was built. It is the origin for the
	// metrics_get uptime_s field (the daemon constructs the MCP server at
	// boot, so this is daemon uptime). Seeded in NewServer from the same
	// clock the rest of the server reads time through.
	started time.Time
	// auth is the resolved operator-credential configuration shared with the
	// REST mutation gate (SCHED-GAP-1619, installed by main.go via
	// SetOperatorAuth). Nil = authOff fail-closed: every mutating tools/call
	// is refused, reads stay open.
	auth OperatorAuth
	// federationQuery is the REMOTE-010 shared query entry point —
	// api.Server.FederationQueryHandler, installed by main.go via
	// SetFederationQueryHandler so the fed_* tools compute their answers
	// through the ONE internal query entry point the HTTP surface runs
	// (spec §3: an adapter that computes an answer itself is a bug). Nil =
	// not wired: the fed_* tools fail closed with a configuration error
	// instead of answering anything themselves.
	federationQuery federationQueryEntry
	// allowedOrigins (DOGFOOD-045) is the daemon's own origin set behind
	// the transport's DNS-rebinding guard: Origin headers must match one
	// of these, or the request's own loopback/IP-literal host, or be
	// absent. Installed by main.go via SetAllowedOrigins (DaemonOrigins);
	// nil/empty keeps the loopback/IP-literal arm working unconfigured.
	allowedOrigins map[string]bool
}

// NewServer creates an MCP server.
func NewServer(db *sql.DB, loop *scheduler.Loop) *Server {
	s := &Server{db: db, loop: loop}
	if loop != nil {
		s.SetClock(loop.Clock())
	}
	s.started = s.clock().Now()
	return s
}

// SetClock installs the clock this server reads time through (SCHED-GAP-169).
// nil keeps the current clock.
func (s *Server) SetClock(c clock.Clock) { s.clk.Set(c) }

// clock returns the server's clock, never nil.
func (s *Server) clock() clock.Clock { return s.clk.Get() }

// SetBlocksStore installs the JSONL-backed deploy groups/templates store
// behind the groups_*/templates_*/groups_deploy MCP tools. Mirrors
// api.Server.SetBlocksStore: main.go resolves the store paths once (the
// --db dir by default, --groups-file/--templates-file or [scheduler] TOML
// overrides) so MCP and the REST API read and write the SAME JSONL files.
func (s *Server) SetBlocksStore(st *blocks.Store) {
	s.blocksStore = st
}

// SetObservatoryCollector wires the dashboard-side snapshot collector behind
// the observatory_snapshot tool (SCHED-GAP-1592). Nil (never wired) = the
// tool answers an explicit configuration error — never fabricated data.
func (s *Server) SetObservatoryCollector(c interface {
	CollectObservatory(window, namespace string) (json.RawMessage, error)
}) {
	s.observatoryCollector = c
}

// SetFederationQueryHandler installs the REMOTE-010 shared query entry
// point — the daemon's ONE api.Server's FederationQueryHandler — so the
// fed_* tools answer through the SAME internal query entry point the HTTP
// surface runs (spec §3: every adapter "calls the SAME internal query
// entry point"). Wiring the live server means MCP shares the HTTP
// surface's replay window (§2.5), freshness/stale clock (§2.2) and the §4
// cross-box read audit row; a nil call (or no call) leaves the fail-closed
// arm: the fed_* tools answer a configuration error, never a locally
// computed answer.
func (s *Server) SetFederationQueryHandler(fn func(q bus.QueryEnvelope, caller string) bus.ResponseEnvelope) {
	s.federationQuery = fn
}

// Handler returns HTTP handler for MCP endpoints. Every request passes the
// DOGFOOD-045 Origin guard first: the transport refuses cross-origin
// requests (DNS rebinding) with 403 before any protocol handling — including
// the GET/405 path — so no verb, envelope, or tool payload is ever served to
// a foreign origin.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", s.handleMCP)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.originAllowed(r) {
			refuseCrossOrigin(w, r.Header.Get("Origin"))
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// MCPRequest is the JSON-RPC envelope from MCP clients.
type MCPRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *int            `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// MCPResponse is the JSON-RPC response envelope.
type MCPResponse struct {
	JSONRPC string      `json:"jsonrpc"`
	ID      *int        `json:"id,omitempty"`
	Result  interface{} `json:"result,omitempty"`
	Error   *MCPError   `json:"error,omitempty"`
}

// MCPError is a JSON-RPC error.
type MCPError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// ToolDefinition is an MCP tool schema.
type ToolDefinition struct {
	Name        string                 `json:"name"`
	Description string                 `json:"description"`
	InputSchema map[string]interface{} `json:"inputSchema"`
}

var tools = []ToolDefinition{
	{
		Name:        "fleet_status",
		Description: "Return fleet-wide status: total projects, active ticks, budget",
		InputSchema: map[string]interface{}{"type": "object", "properties": map[string]interface{}{}},
	},
	{
		Name:        "fleet_projects",
		Description: "List all managed projects with weight, priority, and last tick info",
		InputSchema: map[string]interface{}{"type": "object", "properties": map[string]interface{}{}},
	},
	{
		Name:        "fleet_lane_tree",
		Description: "Lane hierarchy (SCHED-GAP-1587): the fleet's parent→children tree — a project is one primary foreman lane plus its satellites. Roots carry is_root=true and depth 0; every child carries its parent name and depth = parent + 1. Disabled lanes keep their position; a dangling parent keeps its name visible and surfaces as a root. Mirrors GET /api/v1/lanes/tree.",
		InputSchema: map[string]interface{}{"type": "object", "properties": map[string]interface{}{}},
	},
	{
		Name:        "fleet_project_detail",
		Description: "Get detailed info for one project including tick history",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name": map[string]interface{}{"type": "string", "description": "Project name"},
			},
			"required": []string{"name"},
		},
	},
	{
		Name:        "fleet_set_weight",
		Description: "Set a project's weight (1-100). Higher weight = more budget consumed per tick.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name":   map[string]interface{}{"type": "string", "description": "Project name"},
				"weight": map[string]interface{}{"type": "integer", "description": "New weight (1-100)"},
			},
			"required": []string{"name", "weight"},
		},
	},
	{
		Name:        "fleet_set_priority",
		Description: "Set a project's priority (1-10). Higher priority = more frequent ticks.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name":     map[string]interface{}{"type": "string", "description": "Project name"},
				"priority": map[string]interface{}{"type": "integer", "description": "New priority (1-10)"},
			},
			"required": []string{"name", "priority"},
		},
	},
	{
		Name:        "fleet_set_cooldown",
		Description: "Set minimum seconds between successive ticks for a project.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name":     map[string]interface{}{"type": "string", "description": "Project name"},
				"cooldown": map[string]interface{}{"type": "integer", "description": "Cooldown seconds"},
			},
			"required": []string{"name", "cooldown"},
		},
	},
	{
		Name:        "fleet_set_decay",
		Description: "Set a project's urgency decay rate. Higher = urgency builds faster when idle.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name":  map[string]interface{}{"type": "string", "description": "Project name"},
				"decay": map[string]interface{}{"type": "number", "description": "Decay rate (default 1.0)"},
			},
			"required": []string{"name", "decay"},
		},
	},
	{
		Name:        "fleet_set_model",
		Description: "Set a project's model/provider pair as ONE coherent unit — a model without its provider is a misroute, so both are required together.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name":     map[string]interface{}{"type": "string", "description": "Project name"},
				"model":    map[string]interface{}{"type": "string", "description": "Model id (e.g. glm-5.3-flash)"},
				"provider": map[string]interface{}{"type": "string", "description": "Provider serving the model (e.g. zai-glm-default)"},
			},
			"required": []string{"name", "model", "provider"},
		},
	},
	{
		Name:        "fleet_set_budget",
		Description: "Set a project's USD spend caps. Only the fields you pass are written (the others stay unchanged); <= 0 means unlimited for that window.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name":   map[string]interface{}{"type": "string", "description": "Project name"},
				"daily":  map[string]interface{}{"type": "number", "description": "Per-UTC-day spend cap (USD); <= 0 = unlimited"},
				"weekly": map[string]interface{}{"type": "number", "description": "Per-UTC-week spend cap (USD, Monday 00:00 UTC reset); <= 0 = unlimited"},
				"final":  map[string]interface{}{"type": "number", "description": "One-time lifetime spend cap (USD); <= 0 = unlimited"},
			},
			"required": []string{"name"},
		},
	},
	{
		Name:        "fleet_set_prompt",
		Description: "Set the project's extra foreman prompt. An empty prompt clears back to the namespace default; prompt_mode is \"append\" (default) or \"replace\".",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name":        map[string]interface{}{"type": "string", "description": "Project name"},
				"prompt":      map[string]interface{}{"type": "string", "description": "Extra foreman prompt text (empty clears back to the namespace default)"},
				"prompt_mode": map[string]interface{}{"type": "string", "description": "\"append\" (default) appends to the namespace default_prompt; \"replace\" replaces it entirely"},
			},
			"required": []string{"name", "prompt"},
		},
	},
	{
		Name:        "fleet_set_enabled",
		Description: "Enable or disable (pause) a project. Disabling stamps disabled_at/by/reason provenance; re-enabling clears it (same GAP-044 semantics as the REST PUT).",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name":    map[string]interface{}{"type": "string", "description": "Project name"},
				"enabled": map[string]interface{}{"type": "boolean", "description": "true = schedule the project, false = pause it"},
			},
			"required": []string{"name", "enabled"},
		},
	},
	{
		Name:        "fleet_pause",
		Description: "Pause a project (disable scheduling).",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name": map[string]interface{}{"type": "string", "description": "Project name"},
			},
			"required": []string{"name"},
		},
	},
	{
		Name:        "fleet_resume",
		Description: "Resume a paused project.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name": map[string]interface{}{"type": "string", "description": "Project name"},
			},
			"required": []string{"name"},
		},
	},
	{
		Name:        "fleet_add",
		Description: "Add a new project to the fleet. Accepts repo or repo_url (alias) for the git URL. The optional routing/config fields mirror POST /api/v1/projects; unset fields take the REST create defaults.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name":              map[string]interface{}{"type": "string", "description": "Project name"},
				"repo":              map[string]interface{}{"type": "string", "description": "Git repo URL"},
				"repo_url":          map[string]interface{}{"type": "string", "description": "Alias for repo (REST-style name)"},
				"workdir":           map[string]interface{}{"type": "string", "description": "Local working directory"},
				"weight":            map[string]interface{}{"type": "integer", "description": "Initial weight (default 10)"},
				"priority":          map[string]interface{}{"type": "integer", "description": "Initial priority 1-10 (default 5)"},
				"cooldown_s":        map[string]interface{}{"type": "integer", "description": "Initial cooldown seconds (default 900)"},
				"model":             map[string]interface{}{"type": "string", "description": "Model id for the spawn chain"},
				"provider":          map[string]interface{}{"type": "string", "description": "Provider serving the model"},
				"namespace_id":      map[string]interface{}{"type": "string", "description": "Namespace to assign the project to (FK; must exist)"},
				"deliver":           map[string]interface{}{"type": "string", "description": "Delivery target platform:chat_id:thread_id (e.g. telegram:-100...:12)"},
				"daily_budget_usd":  map[string]interface{}{"type": "number", "description": "Per-UTC-day spend cap (USD); <= 0 = unlimited"},
				"weekly_budget_usd": map[string]interface{}{"type": "number", "description": "Per-UTC-week spend cap (USD); <= 0 = unlimited"},
				"final_budget_usd":  map[string]interface{}{"type": "number", "description": "One-time lifetime spend cap (USD); <= 0 = unlimited"},
				"prompt":            map[string]interface{}{"type": "string", "description": "Extra foreman prompt text"},
				"prompt_mode":       map[string]interface{}{"type": "string", "description": "\"append\" (default) or \"replace\""},
			},
			"required": []string{"name", "repo", "workdir"},
		},
	},
	{
		Name:        "fleet_ticks",
		Description: "List recent ticks with optional project filter.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"project": map[string]interface{}{"type": "string", "description": "Filter by project name"},
				"limit":   map[string]interface{}{"type": "integer", "description": "Max results (default 20)"},
			},
		},
	},
	{
		Name:        "fleet_evaluate",
		Description: "Force immediate evaluation cycle.",
		InputSchema: map[string]interface{}{"type": "object", "properties": map[string]interface{}{}},
	},
	{
		Name:        "fleet_pause_scheduler",
		Description: "Pause the entire scheduler loop.",
		InputSchema: map[string]interface{}{"type": "object", "properties": map[string]interface{}{}},
	},
	{
		Name:        "fleet_resume_scheduler",
		Description: "Resume the scheduler loop.",
		InputSchema: map[string]interface{}{"type": "object", "properties": map[string]interface{}{}},
	},
	{
		Name:        "groups_list",
		Description: "List all deploy groups (named project lists) from the scheduler's groups.jsonl store",
		InputSchema: map[string]interface{}{"type": "object", "properties": map[string]interface{}{}},
	},
	{
		Name:        "groups_get",
		Description: "Get one deploy group by name",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name": map[string]interface{}{"type": "string", "description": "Group name"},
			},
			"required": []string{"name"},
		},
	},
	{
		Name:        "groups_create",
		Description: "Create a deploy group (a named list of scheduler projects a template can be deployed to)",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name":        map[string]interface{}{"type": "string", "description": "Group name (no whitespace)"},
				"description": map[string]interface{}{"type": "string", "description": "What the group is for"},
				"projects":    map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}, "description": "Member project names"},
			},
			"required": []string{"name"},
		},
	},
	{
		Name:        "groups_update",
		Description: "Partially update a deploy group (projects and/or description)",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name": map[string]interface{}{"type": "string", "description": "Group name"},
				"patch": map[string]interface{}{
					"type": "object",
					"properties": map[string]interface{}{
						"projects":    map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}},
						"description": map[string]interface{}{"type": "string"},
					},
				},
			},
			"required": []string{"name", "patch"},
		},
	},
	{
		Name:        "groups_delete",
		Description: "Delete a deploy group",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name": map[string]interface{}{"type": "string", "description": "Group name"},
			},
			"required": []string{"name"},
		},
	},
	{
		Name:        "templates_list",
		Description: "List all deploy templates (named task definitions) from the scheduler's templates.jsonl store",
		InputSchema: map[string]interface{}{"type": "object", "properties": map[string]interface{}{}},
	},
	{
		Name:        "templates_get",
		Description: "Get one deploy template by name",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name": map[string]interface{}{"type": "string", "description": "Template name"},
			},
			"required": []string{"name"},
		},
	},
	{
		Name:        "templates_create",
		Description: "Create a deploy template (a named list of task definitions deployable to groups)",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name":        map[string]interface{}{"type": "string", "description": "Template name (no whitespace)"},
				"description": map[string]interface{}{"type": "string", "description": "What the template deploys"},
				"tasks": map[string]interface{}{
					"type":        "array",
					"description": "Task definitions ({id_pattern,title,detail,labels}); title required",
					"items": map[string]interface{}{
						"type": "object",
						"properties": map[string]interface{}{
							"id_pattern": map[string]interface{}{"type": "string", "description": "Task id pattern ({TEMPLATE},{DATE},{PROJECT},{TASK} placeholders)"},
							"title":      map[string]interface{}{"type": "string", "description": "Task title"},
							"detail":     map[string]interface{}{"type": "string", "description": "Task detail/body"},
							"labels":     map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}, "description": "Capability tags"},
						},
					},
				},
			},
			"required": []string{"name", "tasks"},
		},
	},
	{
		Name:        "templates_update",
		Description: "Partially update a deploy template (description and/or tasks)",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name": map[string]interface{}{"type": "string", "description": "Template name"},
				"patch": map[string]interface{}{
					"type": "object",
					"properties": map[string]interface{}{
						"description": map[string]interface{}{"type": "string"},
						"tasks": map[string]interface{}{
							"type":  "array",
							"items": map[string]interface{}{"type": "object"},
						},
					},
				},
			},
			"required": []string{"name", "patch"},
		},
	},
	{
		Name:        "templates_delete",
		Description: "Delete a deploy template",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name": map[string]interface{}{"type": "string", "description": "Template name"},
			},
			"required": []string{"name"},
		},
	},
	{
		Name:        "groups_deploy",
		Description: "Deploy a template's task rows to every member project of a group (dry_run plans without writing)",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"group":    map[string]interface{}{"type": "string", "description": "Group name"},
				"template": map[string]interface{}{"type": "string", "description": "Template name"},
				"dry_run":  map[string]interface{}{"type": "boolean", "description": "Plan only — write nothing (default false)"},
			},
			"required": []string{"group", "template"},
		},
	},
	{
		Name:        "observatory_snapshot",
		Description: "Compute one Observatory snapshot over the tick history: tick-rate buckets, per-namespace allocation (volume share vs configured weight) and failure heatmap (SCHED-GAP-1592). window: seconds or 1h/6h/24h/7d (default 6h); namespace: optional namespace id filter",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"window":    map[string]interface{}{"type": "string", "description": "Window in seconds or shorthand 1h/6h/24h/7d (default 6h)"},
				"namespace": map[string]interface{}{"type": "string", "description": "Namespace id filter (absent = all namespaces)"},
			},
		},
	},
	{
		Name:        "gateway_errors",
		Description: "Count ticks NOT run because the gateway refused them, over the last 24h (SCHED-GAP-1654): total, by_class (unavailable_503 / rate_limited_429 / connection_refused, every class present even at 0) and by_project rows ordered by total descending. Counts gateway_availability events only — exec-fallback rescues, auth rejections and tick deadlines keep their own classification",
		InputSchema: map[string]interface{}{"type": "object", "properties": map[string]interface{}{}},
	},
	{
		Name:        "events_list",
		Description: "Read the scheduler event log; since returns only events with id > since (incremental tail polling)",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"since":     map[string]interface{}{"type": "integer", "description": "Return only events with id > since"},
				"limit":     map[string]interface{}{"type": "integer", "description": "Max results (default 100)"},
				"severity":  map[string]interface{}{"type": "string", "description": "Filter by severity (CRITICAL/HIGH/MEDIUM/LOW/INFO)"},
				"component": map[string]interface{}{"type": "string", "description": "Filter by component"},
			},
		},
	},
	{
		Name:        "peers_list",
		Description: "List federation peers with freshness (stale flag computed against the peer freshness window)",
		InputSchema: map[string]interface{}{"type": "object", "properties": map[string]interface{}{}},
	},
	{
		Name:        "peers_register",
		Description: "Register or refresh a federation peer (identity only — does not refresh liveness)",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"id":           map[string]interface{}{"type": "string", "description": "Stable peer identity"},
				"url":          map[string]interface{}{"type": "string", "description": "Peer base URL"},
				"version":      map[string]interface{}{"type": "string", "description": "Peer version string"},
				"capabilities": map[string]interface{}{"type": "string", "description": "Free-form capability string (e.g. control,query)"},
			},
			"required": []string{"id", "url"},
		},
	},
	{
		Name:        "peers_heartbeat",
		Description: "Stamp a registered peer's last_contact to now (liveness; does NOT auto-register)",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"id": map[string]interface{}{"type": "string", "description": "Registered peer id"},
			},
			"required": []string{"id"},
		},
	},
	{
		Name:        "peers_events",
		Description: "REMOTE-006 durable per-peer event slice (mirrors GET /api/v1/peers/events and GET /api/v1/peers/{id}/events): last-seen event, replay high-water mark (last_event_id), counted dedupe drops. Omit id for every scheduler ('*')",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"id":           map[string]interface{}{"type": "string", "description": "Peer id (optional; omit or '*' for all schedulers)"},
				"scheduler_id": map[string]interface{}{"type": "string", "description": "Alias of id — accepted so a retry naming this field resolves instead of being silently ignored"},
			},
		},
	},
	{
		Name:        "cadence",
		Description: "Configured-vs-achieved run rates per lane (mirrors GET /api/v1/cadence, SOL-CADENCE): target_runs_per_day, achieved_runs_per_day and target_deficit_per_day over a 7-day window, plus admission_governor (SCHED-GAP-1745) — tasks_board rows are board-driven and carry no pin-derived target/deficit",
		InputSchema: map[string]interface{}{"type": "object", "properties": map[string]interface{}{}},
	},
	{
		Name:        "agents_list",
		Description: "List the scheduler's registered agents — the execution targets work can be handed to (mirrors GET /api/v1/agents, SCHED-GAP-1665): name, capabilities, endpoint, registered_at, updated_at. ADVISORY inventory: the relay, not this registry, decides whether an agent exists. Optional capability filter keeps only agents declaring that token.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"capability": map[string]interface{}{"type": "string", "description": "Keep only agents declaring this capability token (e.g. dispatch)"},
			},
		},
	},
	{
		Name:        "agents_register",
		Description: "Register or refresh an agent in the scheduler's registry (mirrors POST /api/v1/agents, SCHED-GAP-1665; operator credential required). name is the registry key and the bus identity; capabilities is a free-form comma list (normalized on write); endpoint is an optional absolute http(s) relay base URL (empty = inherit the scheduler's [crier] url). Re-registering refreshes capabilities/endpoint and preserves registered_at.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name":         map[string]interface{}{"type": "string", "description": "Agent bus identity (letters, digits, '.', '_', '-')"},
				"capabilities": map[string]interface{}{"type": "string", "description": "Free-form comma list (e.g. control, dispatch)"},
				"endpoint":     map[string]interface{}{"type": "string", "description": "Optional absolute http(s) relay base URL for this agent"},
			},
			"required": []string{"name"},
		},
	},
	{
		Name:        "agents_unregister",
		Description: "Remove an agent from the scheduler's registry (mirrors DELETE /api/v1/agents/{name}, SCHED-GAP-1665; operator credential required). An unknown name is a not-found error, never a silent success. Routing is unaffected: the dispatch-targets file, not the registry, decides which agent runs a lane.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name": map[string]interface{}{"type": "string", "description": "Registered agent name"},
			},
			"required": []string{"name"},
		},
	},
	{
		Name:        "lane_links_list",
		Description: "Lane relationship map (SCHED-GAP-1700): every recorded parent→child lane link — MANY-TO-MANY, within or across namespaces — with each endpoint's namespace and a derived cross_namespace flag (mirrors GET /api/v1/links). REFERENCE/LOOKUP ONLY: these links never change admission, cadence, cooldown, weight or pick order. Optional filters: lane (either endpoint), parent, child.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"lane":   map[string]interface{}{"type": "string", "description": "Match edges where this lane is EITHER endpoint"},
				"parent": map[string]interface{}{"type": "string", "description": "Match edges whose parent is this lane (i.e. its children)"},
				"child":  map[string]interface{}{"type": "string", "description": "Match edges whose child is this lane (i.e. its parents)"},
			},
		},
	},
	{
		Name:        "lane_link_add",
		Description: "Record one parent→child lane link (mirrors POST /api/v1/links, operator credential required). Both endpoints must name real lanes; the edge is refused with a named error when it names the same lane twice, would close a cycle, or already exists. Reference/lookup only — it never changes scheduling.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"parent_lane": map[string]interface{}{"type": "string", "description": "Parent endpoint lane name"},
				"child_lane":  map[string]interface{}{"type": "string", "description": "Child endpoint lane name"},
				"note":        map[string]interface{}{"type": "string", "description": "Optional free-text annotation"},
			},
			"required": []string{"parent_lane", "child_lane"},
		},
	},
	{
		Name:        "lane_link_remove",
		Description: "Remove one parent→child lane link (mirrors DELETE /api/v1/links, operator credential required). A link that does not exist is a not-found error, never a silent success.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"parent_lane": map[string]interface{}{"type": "string", "description": "Parent endpoint lane name"},
				"child_lane":  map[string]interface{}{"type": "string", "description": "Child endpoint lane name"},
			},
			"required": []string{"parent_lane", "child_lane"},
		},
	},
	{
		Name:        "lane_relations",
		Description: "Who is X related to (SCHED-GAP-1700): direction=parents|children returns the DIRECT parents/children, direction=ancestors|descendants the transitive closure nearest hop first (depth + via edge per node). One call answers the question — no client-side walk, no name-suffix heuristic. Mirrors GET /api/v1/links/{parents,children,ancestors,descendants}.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"lane":      map[string]interface{}{"type": "string", "description": "The lane to look up"},
				"direction": map[string]interface{}{"type": "string", "enum": []string{"parents", "children", "ancestors", "descendants"}, "description": "Direction of the walk (default parents)"},
			},
			"required": []string{"lane"},
		},
	},
	{
		Name:        "lane_is_ancestor",
		Description: "Is Y an ancestor of X (SCHED-GAP-1700): the reachability answer plus the witness path and hop count, in one call (mirrors GET /api/v1/links/ancestor). A lane is never its own ancestor.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"lane":     map[string]interface{}{"type": "string", "description": "The descendant lane (X)"},
				"ancestor": map[string]interface{}{"type": "string", "description": "The lane tested as ancestor (Y)"},
			},
			"required": []string{"lane", "ancestor"},
		},
	},
	// ── CTL-003: parity with the remaining /api/v1 control + read routes ──
	// One tool per uncovered openapi operation (namespaces CRUD/projects/move,
	// project delete/spawn/bump/unbump, tick detail, config, queue, metrics).
	// The parity guard (mcp_api_parity_test.go) fails the build if a route
	// ships without a tool here.
	{
		Name:        "namespaces_list",
		Description: "List all namespaces (enabled and disabled) — the allocation pools projects are assigned to",
		InputSchema: map[string]interface{}{"type": "object", "properties": map[string]interface{}{}},
	},
	{
		Name:        "namespaces_get",
		Description: "Get one namespace by id (weight, caps, admission_mode, load_gate, wave config)",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"id": map[string]interface{}{"type": "string", "description": "Namespace id"},
			},
			"required": []string{"id"},
		},
	},
	{
		Name:        "namespaces_create",
		Description: "Create a namespace. Field names match the REST body; id and a positive weight are required.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"id":             map[string]interface{}{"type": "string", "description": "Namespace id (unique slug, e.g. \"coding-hermes\")"},
				"weight":         map[string]interface{}{"type": "integer", "description": "Relative weight for proportional allocation (1..100, required)"},
				"reserved":       map[string]interface{}{"type": "number", "description": "Guaranteed fractional floor budget units (>= 0)"},
				"hard_cap":       map[string]interface{}{"type": "integer", "description": "Maximum budget; 0 = no cap"},
				"max_concurrent": map[string]interface{}{"type": "integer", "description": "Max ticks running at once in this namespace; 0 = unlimited (global cap still applies)"},
				"enabled":        map[string]interface{}{"type": "boolean", "description": "Disabled namespaces get zero allocation"},
				"description":    map[string]interface{}{"type": "string", "description": "Human-readable label"},
				"default_prompt": map[string]interface{}{"type": "string", "description": "Foreman prompt default for this namespace's projects"},
				"model_chain":    map[string]interface{}{"type": "string", "description": "Ordered model@provider hops (JSON array string)"},
				"wave_enabled":   map[string]interface{}{"type": "boolean", "description": "Allow concurrent wave scheduling in this namespace"},
				"admission_mode": map[string]interface{}{"type": "string", "description": "\"cooldown\" (default) or \"tasks\""},
				"load_gate":      map[string]interface{}{"type": "string", "description": "\"off\" opts this namespace out of the load gate; empty = gate applies"},
			},
			"required": []string{"id", "weight"},
		},
	},
	{
		Name:        "namespaces_update",
		Description: "Partially update a namespace (only the fields you pass are written). Patch fields are top-level (same shape as the REST PUT body) or nested under \"patch\".",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"id":             map[string]interface{}{"type": "string", "description": "Namespace id"},
				"weight":         map[string]interface{}{"type": "integer", "description": "New weight"},
				"reserved":       map[string]interface{}{"type": "number", "description": "New fractional reserved floor (>= 0)"},
				"hard_cap":       map[string]interface{}{"type": "integer", "description": "New hard cap (0 = no cap)"},
				"max_concurrent": map[string]interface{}{"type": "integer", "description": "New max concurrent ticks (0 = unlimited)"},
				"enabled":        map[string]interface{}{"type": "boolean", "description": "Enable/disable the namespace"},
				"description":    map[string]interface{}{"type": "string", "description": "New description"},
				"default_prompt": map[string]interface{}{"type": "string", "description": "New namespace foreman prompt default"},
				"model_chain":    map[string]interface{}{"type": "string", "description": "New model chain (JSON array string)"},
				"wave_enabled":   map[string]interface{}{"type": "boolean", "description": "Wave switch"},
				"admission_mode": map[string]interface{}{"type": "string", "description": "\"cooldown\" or \"tasks\""},
				"load_gate":      map[string]interface{}{"type": "string", "description": "\"off\" or \"\""},
				"patch":          map[string]interface{}{"type": "object", "description": "Optional nested patch object carrying the same fields"},
			},
			"required": []string{"id"},
		},
	},
	{
		Name:        "namespaces_delete",
		Description: "Delete a namespace. confirm=true soft-deletes it (enabled=false, members unassigned, row retained); confirm=true&purge=true hard-deletes the row. Refused while the namespace still has ENABLED member projects.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"id":      map[string]interface{}{"type": "string", "description": "Namespace id"},
				"confirm": map[string]interface{}{"type": "boolean", "description": "Required: acknowledges the soft delete"},
				"purge":   map[string]interface{}{"type": "boolean", "description": "Also hard-delete the row permanently (requires confirm=true)"},
			},
			"required": []string{"id", "confirm"},
		},
	},
	{
		Name:        "namespaces_projects",
		Description: "List the projects assigned to a namespace (enabled and disabled alike)",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"id": map[string]interface{}{"type": "string", "description": "Namespace id"},
			},
			"required": []string{"id"},
		},
	},
	{
		Name:        "namespaces_move",
		Description: "Assign a project to a namespace (sets the project's namespace_id). Returns the updated project.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"id":      map[string]interface{}{"type": "string", "description": "Target namespace id"},
				"project": map[string]interface{}{"type": "string", "description": "Project name to move"},
			},
			"required": []string{"id", "project"},
		},
	},
	{
		Name:        "project_delete",
		Description: "Delete a project. confirm=true soft-deletes it (enabled=false, row retained, disable provenance + event logged); confirm=true&purge=true hard-deletes the row. Refused while the project is ENABLED — pause it first.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name":    map[string]interface{}{"type": "string", "description": "Project name"},
				"confirm": map[string]interface{}{"type": "boolean", "description": "Required: acknowledges the soft delete"},
				"purge":   map[string]interface{}{"type": "boolean", "description": "Also hard-delete the row permanently (requires confirm=true)"},
			},
			"required": []string{"name", "confirm"},
		},
	},
	{
		Name:        "project_spawn",
		Description: "Spawn a tick for a project immediately (bypasses cooldown). Returns the real stored tick_id, resolvable via tick_get. Refused with the scheduler's error when the project already has a tick in flight.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name": map[string]interface{}{"type": "string", "description": "Project name"},
			},
			"required": []string{"name"},
		},
	},
	{
		Name:        "project_bump",
		Description: "Temporarily accelerate a project (bump): run at a small cooldown for up to 8 ticks, then auto-revert. reason is REQUIRED; ticks default 5 (1..8); cooldown defaults 7200s and must be >= 7200s. Refused while the project is disabled or already bumped.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name":     map[string]interface{}{"type": "string", "description": "Project name"},
				"ticks":    map[string]interface{}{"type": "integer", "description": "Ticks to run at the bump cooldown, 1..8 (default 5)"},
				"cooldown": map[string]interface{}{"type": "integer", "description": "Bump cooldown seconds, >= 7200 (default 7200)"},
				"reason":   map[string]interface{}{"type": "string", "description": "Why the speed-up is needed (required — bumps are auditable)"},
			},
			"required": []string{"name", "reason"},
		},
	},
	{
		Name:        "project_unbump",
		Description: "Manually abort an active bump, restoring the exact pre-bump cooldown state (Phase A only). Errors when the project does not exist or has no active bump.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name": map[string]interface{}{"type": "string", "description": "Project name"},
			},
			"required": []string{"name"},
		},
	},
	{
		Name:        "tick_get",
		Description: "Get one tick by id, including tick_workers when the tick dispatched a worker wave (serial ticks return the tick alone)",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"id": map[string]interface{}{"type": "string", "description": "Tick id (as returned by fleet_ticks or project_spawn)"},
			},
			"required": []string{"id"},
		},
	},
	{
		Name:        "config_get",
		Description: "Resolved runtime config, HONEST SUBSET of GET /api/v1/config: db_path, weight_budget, paused, gateway_response_timeout, version. The main.go-resolved snapshot fields (listen, min_interval, max_interval, num_levels, max_concurrent, tick_timeout, auto_disable_*, gateway.*, duckbrain) are NOT reachable from MCP and are listed in \"omitted\" — read them from the REST endpoint.",
		InputSchema: map[string]interface{}{"type": "object", "properties": map[string]interface{}{}},
	},
	{
		Name:        "queue_get",
		Description: "The scheduling queue: enabled projects ordered by urgency, descending (same query as GET /api/v1/queue). urgency is the api handler's priority-only fallback — the MCP server holds no resolved-config interval range, so the payload states that in urgency_source.",
		InputSchema: map[string]interface{}{"type": "object", "properties": map[string]interface{}{}},
	},
	{
		Name:        "metrics_get",
		Description: "Fleet metrics in one read-only call (mirror of GET /api/v1/metrics): spawns by namespace/outcome, deferrals by reason, orphan nudges by path, active/queued ticks by namespace, cooldown-expired-unscheduled, tick duration p50/p90/p99, gateway drain-503s, zero-output committed ticks. Every block carries available=true|false — an absent source reports available=false with a reason instead of a zero. ticks.global_cap is not derivable over MCP and is listed in \"unavailable\".",
		InputSchema: map[string]interface{}{"type": "object", "properties": map[string]interface{}{}},
	},
	{
		Name:        "features_get",
		Description: "Per-feature live usage counters (mirror of GET /api/v1/features, SCHED-GAP-131): every tracked mechanism (bump_arming, wave_ticks, admission_mode, load_gate_deferrals, dedupe_suppressions) with use_count + first/last-used timestamps, plus the admission_mode row gauge. 0 = never fired — the dead-feature reaper's data source.",
		InputSchema: map[string]interface{}{"type": "object", "properties": map[string]interface{}{}},
	},
	{
		Name:        "features_prune_candidates",
		Description: "Dead-feature reaper report (mirror of GET /api/v1/features/prune-candidates, SCHED-GAP-131): mechanisms never used or last used more than `weeks` ago (default 8). Flag only — nothing is auto-deleted.",
		InputSchema: map[string]interface{}{"type": "object", "properties": map[string]interface{}{
			"weeks": map[string]interface{}{"type": "integer", "description": "Prune window in weeks (default 8)."},
		}},
	},
	{
		Name:        "cooldown_residue",
		Description: "Cooldown-pin residue detector (mirror of GET /api/v1/cooldown/residue, SCHED-GAP-1670): ENABLED lanes whose live cooldown_s sits strictly BELOW their own stored operator pin — the 'wake residue, NOT intent' class. Read-only: never mutates; reconciliation happens on the pin write paths (fleet.toml import / API PUT cooldown_pin_s), not here.",
		InputSchema: map[string]interface{}{"type": "object", "properties": map[string]interface{}{}},
	},
	// ── REMOTE-010: federation query tools (federation-query-spec §3, the
	// "MCP" row) — `fed_query` (the generic escape hatch) + one tool per
	// §2.3 read-catalogue op. Every fed_* tool routes to the SAME internal
	// query entry point the HTTP surface runs (the ONE contract); the
	// definitions live in federationTools()/federation_query.go so the
	// catalogue stays one generated list. All reads.
}

// Register the REMOTE-010 federation tools additively — the registry stays
// one list clients enumerate via tools/list (the README/endpoints parity
// guards count it).
var _ = func() struct{} { tools = append(tools, federationTools()...); return struct{}{} }()

// S13 lane hooks (CTL-003 parity with /api/v1/hooks*).
var _ = func() struct{} { tools = append(tools, hooksTools()...); return struct{}{} }()

// SCHED-GAP-17002 — wake tables (CTL-003 parity with /api/v1/wakes*).
var _ = func() struct{} { tools = append(tools, wakeTools()...); return struct{}{} }()

// handleMCP routes MCP protocol requests.
func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	// DOGFOOD-046: MCP Streamable HTTP (2025-03-26) requires a transport-level
	// refusal for verbs this endpoint does not implement. GET is the SSE-stream
	// verb and this server offers no stream, so it MUST answer 405 Method Not
	// Allowed with no JSON-RPC envelope — a -32600 body served with HTTP 200
	// reads to a strict client as a successful (if odd) RPC reply.
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	var req MCPRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeMCPError(w, nil, -32700, "Parse error: "+err.Error())
		return
	}

	// JSON-RPC 2.0 §4.1: the server MUST NOT reply to a Notification, and MCP
	// Streamable HTTP says a POST whose body is solely notifications/responses
	// answers 202 Accepted with an empty body. A body with no "id" member is
	// such a message (notifications/initialized, notifications/cancelled, ...);
	// replying -32601 with a null id is doubly wrong — it answers a
	// notification AND emits a malformed response envelope.
	if req.ID == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	switch req.Method {
	case "initialize":
		s.handleInitialize(w, req)
	case "tools/list":
		s.handleToolsList(w, req)
	case "tools/call":
		s.handleToolsCall(w, r, req)
	case "ping":
		// MCP Utilities/Ping: the receiver MUST answer promptly with an empty
		// result object. Clients that keepalive with ping read a -32601 as a
		// dead server.
		writeMCPResult(w, req.ID, map[string]interface{}{})
	default:
		writeMCPError(w, req.ID, -32601, fmt.Sprintf("Method not found: %s", req.Method))
	}
}

func (s *Server) handleInitialize(w http.ResponseWriter, req MCPRequest) {
	writeMCPResult(w, req.ID, map[string]interface{}{
		"protocolVersion": "2024-11-05",
		"capabilities": map[string]interface{}{
			"tools": map[string]bool{},
		},
		"serverInfo": map[string]interface{}{
			"name":    "coding-hermes-scheduler",
			"version": version.Current(),
		},
	})
}

func (s *Server) handleToolsList(w http.ResponseWriter, req MCPRequest) {
	writeMCPResult(w, req.ID, map[string]interface{}{
		"tools": tools,
	})
}

func (s *Server) handleToolsCall(w http.ResponseWriter, r *http.Request, req MCPRequest) {
	type callParams struct {
		Name      string                 `json:"name"`
		Arguments map[string]interface{} `json:"arguments"`
	}
	var params callParams
	if err := json.Unmarshal(req.Params, &params); err != nil {
		writeMCPError(w, req.ID, -32602, "Invalid params: "+err.Error())
		return
	}

	// SCHED-GAP-1749: classify the tool name against the registry BEFORE the
	// gate. An unknown tool is a client contract error, not a credential
	// refusal — the fail-closed isMutatingTool default otherwise presents a
	// typo'd name as a mutation and answers -32001 without the registry ever
	// speaking (and writes an mcp.auth row for a tool that does not exist).
	// Known tools keep the SCHED-GAP-1619 ordering: the mutation gate runs
	// BEFORE invokeTool, so a refused mutating call never reaches tool code.
	if !knownTool(params.Name) {
		writeMCPError(w, req.ID, -32000, fmt.Sprintf("%s: %s", ErrUnknownTool, params.Name))
		return
	}

	// SCHED-GAP-1619: the mutation gate runs BEFORE invokeTool — a refused
	// mutating call never reaches tool code, so no state changes and the
	// refusal (with its mcp.auth audit row) is the whole response. Reads
	// pass straight through.
	if !s.gateToolCall(w, r, req, params.Name) {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	result, err := s.invokeTool(ctx, params.Name, params.Arguments)
	if err != nil {
		writeMCPError(w, req.ID, -32000, err.Error())
		return
	}

	writeMCPResult(w, req.ID, map[string]interface{}{
		"content": []map[string]interface{}{
			{"type": "text", "text": result},
		},
	})
}

func (s *Server) invokeTool(ctx context.Context, name string, args map[string]interface{}) (string, error) {
	switch name {
	case "fleet_status":
		return s.toolFleetStatus(ctx)
	case "fleet_projects":
		return s.toolFleetProjects(ctx)
	case "fleet_lane_tree":
		return s.toolFleetLaneTree(ctx)
	case "fleet_project_detail":
		return s.toolFleetProjectDetail(ctx, args)
	case "fleet_set_weight":
		return s.toolFleetSetWeight(ctx, args)
	case "fleet_set_priority":
		return s.toolFleetSetPriority(ctx, args)
	case "fleet_set_cooldown":
		return s.toolFleetSetCooldown(ctx, args)
	case "fleet_set_decay":
		return s.toolFleetSetDecay(ctx, args)
	case "fleet_set_model":
		return s.toolFleetSetModel(ctx, args)
	case "fleet_set_budget":
		return s.toolFleetSetBudget(ctx, args)
	case "fleet_set_prompt":
		return s.toolFleetSetPrompt(ctx, args)
	case "fleet_set_enabled":
		return s.toolFleetSetEnabled(ctx, args)
	case "fleet_pause":
		return s.toolFleetPause(ctx, args)
	case "fleet_resume":
		return s.toolFleetResume(ctx, args)
	case "fleet_add":
		return s.toolFleetAdd(ctx, args)
	case "fleet_ticks":
		return s.toolFleetTicks(ctx, args)
	case "fleet_evaluate":
		return s.toolFleetEvaluate()
	case "fleet_pause_scheduler":
		return s.toolFleetPauseScheduler()
	case "fleet_resume_scheduler":
		return s.toolFleetResumeScheduler()
	case "groups_list":
		return s.toolGroupsList(ctx)
	case "groups_get":
		return s.toolGroupsGet(ctx, args)
	case "groups_create":
		return s.toolGroupsCreate(ctx, args)
	case "groups_update":
		return s.toolGroupsUpdate(ctx, args)
	case "groups_delete":
		return s.toolGroupsDelete(ctx, args)
	case "templates_list":
		return s.toolTemplatesList(ctx)
	case "templates_get":
		return s.toolTemplatesGet(ctx, args)
	case "templates_create":
		return s.toolTemplatesCreate(ctx, args)
	case "templates_update":
		return s.toolTemplatesUpdate(ctx, args)
	case "templates_delete":
		return s.toolTemplatesDelete(ctx, args)
	case "groups_deploy":
		return s.toolGroupsDeploy(ctx, args)
	case "observatory_snapshot":
		return s.toolObservatorySnapshot(args)
	case "gateway_errors":
		return s.toolGatewayErrors()
	case "events_list":
		return s.toolEventsList(ctx, args)
	case "peers_list":
		return s.toolPeersList(ctx)
	case "peers_register":
		return s.toolPeersRegister(ctx, args)
	case "peers_heartbeat":
		return s.toolPeersHeartbeat(ctx, args)
	case "peers_events":
		return s.toolPeersEvents(ctx, args)
	case "cadence":
		return s.toolCadence(ctx)
	// SCHED-GAP-17002 — wake tables (CTL-003 parity with /api/v1/wakes*).
	case "wakes_list":
		return s.toolWakesList(ctx, args)
	case "wakes_get":
		return s.toolWakesGet(ctx, args)
	case "wakes_create":
		return s.toolWakesCreate(ctx, args)
	case "wakes_cancel":
		return s.toolWakesCancel(ctx, args)
	case "wakes_fire":
		return s.toolWakesFire(ctx, args)
	// S13 — lane hooks (CTL-003 parity with /api/v1/hooks*).
	case "hooks_list":
		return s.toolHooksList(ctx, args)
	case "hooks_plan":
		return s.toolHooksPlan(ctx, args)
	case "hooks_reload":
		return s.toolHooksReload(ctx, args)
	case "hooks_upsert":
		return s.toolHooksUpsert(ctx, args)
	case "hooks_delete":
		return s.toolHooksDelete(ctx, args)
	// SCHED-GAP-1665 — the agent registry (CTL-003 parity with
	// /api/v1/agents + /api/v1/agents/{name}).
	case "agents_list":
		return s.toolAgentsList(ctx, args)
	case "agents_register":
		return s.toolAgentsRegister(ctx, args)
	case "agents_unregister":
		return s.toolAgentsUnregister(ctx, args)
	// SCHED-GAP-1700 — the lane relationship map (CTL-003 parity with
	// /api/v1/links + its five traversal reads).
	case "lane_links_list":
		return s.toolLaneLinksList(ctx, args)
	case "lane_link_add":
		return s.toolLaneLinkAdd(ctx, args)
	case "lane_link_remove":
		return s.toolLaneLinkRemove(ctx, args)
	case "lane_relations":
		return s.toolLaneRelations(ctx, args)
	case "lane_is_ancestor":
		return s.toolLaneIsAncestor(ctx, args)
	case "namespaces_list":
		return s.toolNamespacesList(ctx)
	case "namespaces_get":
		return s.toolNamespacesGet(ctx, args)
	case "namespaces_create":
		return s.toolNamespacesCreate(ctx, args)
	case "namespaces_update":
		return s.toolNamespacesUpdate(ctx, args)
	case "namespaces_delete":
		return s.toolNamespacesDelete(ctx, args)
	case "namespaces_projects":
		return s.toolNamespacesProjects(ctx, args)
	case "namespaces_move":
		return s.toolNamespacesMove(ctx, args)
	case "project_delete":
		return s.toolProjectDelete(ctx, args)
	case "project_spawn":
		return s.toolProjectSpawn(ctx, args)
	case "project_bump":
		return s.toolProjectBump(ctx, args)
	case "project_unbump":
		return s.toolProjectUnbump(ctx, args)
	case "tick_get":
		return s.toolTickGet(ctx, args)
	case "config_get":
		return s.toolConfigGet(ctx)
	case "queue_get":
		return s.toolQueueGet(ctx)
	case "metrics_get":
		return s.toolMetricsGet(ctx)
	case "features_get":
		return s.toolFeaturesGet(ctx)
	case "features_prune_candidates":
		return s.toolFeaturesPruneCandidates(ctx, args)
	case "cooldown_residue":
		return s.toolCooldownResidue(ctx)
	case "fed_query":
		return s.toolFedQuery(ctx, args)
	case "fed_peer_status", "fed_fleet_status", "fed_projects_list",
		"fed_queue_get", "fed_ticks_list", "fed_events_list":
		return s.toolFedOpQuery(ctx, name, args)
	default:
		return "", fmt.Errorf("unknown tool: %s", name)
	}
}

// -- helpers --

func writeMCPResult(w http.ResponseWriter, id *int, result interface{}) {
	resp := MCPResponse{JSONRPC: "2.0", ID: id, Result: result}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func writeMCPError(w http.ResponseWriter, id *int, code int, msg string) {
	resp := MCPResponse{JSONRPC: "2.0", ID: id, Error: &MCPError{Code: code, Message: msg}}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func jsonString(v interface{}) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func getStringArg(args map[string]interface{}, key string) string {
	if v, ok := args[key]; ok {
		if s, ok := v.(string); ok {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func getIntArg(args map[string]interface{}, key string) int {
	if v, ok := args[key]; ok {
		switch n := v.(type) {
		case float64:
			return int(n)
		case int:
			return n
		}
	}
	return 0
}

func getFloatArg(args map[string]interface{}, key string) float64 {
	if v, ok := args[key]; ok {
		switch n := v.(type) {
		case float64:
			return n
		case int:
			return float64(n)
		}
	}
	return 1.0
}
