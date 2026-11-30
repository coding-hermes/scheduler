package scheduler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/coding-hermes/scheduler/internal/clock"
)

// ErrGatewayKeyRejected is the terminal classification for gateway 401/403
// responses (GAP-035). During the 2026-08-04 outage the gateway silently
// rejected per-foreman "fk-*" keys and every spawn kept failing with no
// distinct signal — 8208+ failed ticks fleet-wide. Anything that wraps this
// sentinel is an AUTH rejection, not a transient gateway error: the spawn
// path treats it as terminal (no exec fallback, no retry flood) and emits a
// HIGH event so a key regression is immediately visible.
var ErrGatewayKeyRejected = errors.New("gateway key rejected")

// ErrGatewayTransient is the classification for transport-level gateway
// failures that are worth a bounded retry (SCHED-GAP-080): response-body
// read errors and unmarshal errors. HTTP 5xx responses are classified via
// *GatewayStatusError instead, and network/timeout failures via *url.Error;
// IsTransientGatewayErr recognizes all three. It is never used for 401/403 —
// those stay ErrGatewayKeyRejected (terminal, GAP-035, no retry flood).
var ErrGatewayTransient = errors.New("gateway transient error")

// ErrTickDeadlineExceeded (SCHED-GAP-1684) wraps context.DeadlineExceeded when
// the TICK's own session deadline — not the per-turn watch and not the
// gateway — tore down an in-flight POST. Spawn's deferral site checks for it
// BEFORE gatewayTransientBlip: our own wall is TickTimeout semantics, never a
// transient blip to defer. Deliberately NOT transient (IsTransientGatewayErr
// is false): a wall-dead POST must not re-enter the SCHED-GAP-080 retry loop,
// and it must not read as a mid-run blip if the deadline raced a real drop.
var ErrTickDeadlineExceeded = errors.New("tick deadline exceeded")

// GatewayStatusError carries the HTTP status code of a non-2xx, non-auth
// gateway response (SCHED-GAP-080). The message is byte-identical to the
// legacy plain-error text ("gateway POST: HTTP <code>: <detail>") so
// existing assertions on error text keep passing; the StatusCode field lets
// the spawn path classify 5xx as transient and retry.
//
// SCHED-GAP-136: retryAfter carries the server's Retry-After hint (parsed
// seconds-form only; the gateway's 503 drain response sends
// "Retry-After: 1"). 0 = absent/unparseable. The spawn retry loop uses it
// as a FLOOR on its backoff sleep — never below what the server asked for.
type GatewayStatusError struct {
	StatusCode int
	RetryAfter time.Duration
	msg        string
}

// Error returns the legacy gateway error text (unchanged from pre-GAP-080).
func (e *GatewayStatusError) Error() string {
	return e.msg
}

// isRouterRefusal reports whether err is the routing layer DECLINING to serve a
// pair — HTTP 503 whose body carries failure_reason "unservable-rating".
//
// Why this is not just "a 5xx": a refusal is a verdict about the pair and the
// tick's complexity class, so advancing the fallback chain is the correct
// response (the next pair may serve what this one could not). An outage, a
// timeout, or a 500 is not a verdict about anything and must stay single-attempt
// — walking the chain through an outage multiplies load on a sick gateway.
//
// Measured 2026-11-03: four code-factory satellite ticks on
// z-ai/glm-5.3-flash@xkiro died with chain_length=0 because this class of error
// landed in the "other errors keep single-attempt behavior" bucket.
//
// routerRefusalMarkers are the texts the task-router uses for its OWN "I declined
// to route" 503s. Kept identical to the router's _ROUTER_GENERATED_MARKERS
// (task-router scripts/router_server.py, TR-340) on purpose: the router already
// decided this text is evidence about the RATING and the GATES, never about the
// (provider, model) pair. The scheduler must reach the same conclusion, or it
// charges a pair for the router's veto and, worse, kills a tick whose fallback
// could have served it.
//
// Measured 2026-11-03 20:21:15: ticks died with `gateway HTTP 503 ...
// {"error": "no open hop for this request"}` — a refusal the first cut of
// isRouterRefusal did not classify, because it only knew "unservable-rating".
var routerRefusalMarkers = []string{
	"no open hop",
	"no-hops",
	"no hops",
	"unservable-rating",
	"registry-missing",
	"no eligible model",
}

// routerRefusalMatches scans body (already lowercased by callers) for the
// router-refusal vocabulary. THE single text-level authority for "this text
// is the router declining to route": isRouterRefusal uses it on the
// *GatewayStatusError body, gatewayTextIsRoutingOutcome uses it on a bare
// error message (the failed-session envelope), and circuit_client.go's belt
// uses it on a record-failure reason. No second marker table may exist.
func routerRefusalMatches(body string) bool {
	for _, marker := range routerRefusalMarkers {
		if strings.Contains(body, marker) {
			return true
		}
	}
	return false
}

func isRouterRefusal(err error) bool {
	var gse *GatewayStatusError
	if !errors.As(err, &gse) {
		return false
	}
	if gse.StatusCode != http.StatusServiceUnavailable {
		return false
	}
	return routerRefusalMatches(strings.ToLower(gse.msg))
}

// gatewayInternalMarkers are the texts the GATEWAY produces about ITS OWN
// state — never about a (provider, model) pair. The drain response and an
// OOM-kill mass-failure are gateway/host events; charging a pair for them is
// what opened 102 pairs during the 2026-11-30 no-hops storm's sibling shapes
// (SCHED-GAP-17091). Kept deliberately narrow: "oom-killed"/"oomkilled" and
// "out of memory" are the host OOM verdicts; "gateway is draining"/"draining
// existing work" is the drain response's own text. A plain 5xx with none of
// these stays outside this class.
var gatewayInternalMarkers = []string{
	"gateway is draining",
	"draining existing work",
	"out of memory",
	"oom-killed",
	"oomkilled",
	"oom kill",
	"oom killed",
}

// gatewayInternalTextMatches scans body (already lowercased by callers) for
// the gateway-internal vocabulary above — the single authority for "this
// text is the gateway reporting its own state".
func gatewayInternalTextMatches(body string) bool {
	for _, marker := range gatewayInternalMarkers {
		if strings.Contains(body, marker) {
			return true
		}
	}
	return false
}

// gatewayTextRoutingClass maps a bare gateway error TEXT — no
// *GatewayStatusError wrapper — to its routing/gateway-internal class:
// the failed-session envelope (resp.Error.Message) and the non-stream
// client's "gateway error: <type> — <message>" rendering both arrive as
// plain text, and they must classify EXACTLY like their *GatewayStatusError
// siblings or the body-blind leg re-opens the storm. "" when the text names
// no routing/gateway-internal outcome.
func gatewayTextRoutingClass(text string) string {
	if text == "" {
		return ""
	}
	b := strings.ToLower(text)
	if routerRefusalMatches(b) {
		return GatewayErrClassRouterRefusal
	}
	if gatewayInternalTextMatches(b) {
		return GatewayErrClassGatewayInternal
	}
	return ""
}

// gatewayTextIsRoutingOutcome reports whether a bare gateway error TEXT names
// a ROUTING or gateway-internal outcome (no-hops refusal, drain, OOM-kill).
func gatewayTextIsRoutingOutcome(text string) bool {
	return gatewayTextRoutingClass(text) != ""
}

// gatewayErrorClassChargesPair reports whether a ClassifyGatewayError verdict
// is genuine provider-health evidence worth a circuit pair (TASK-ROUTER-002).
// Three classes are NOT: rate_limited_429 (pacing, never reached a model),
// router_refusal and gateway_internal (gateway state — SCHED-GAP-17091: the
// 2026-11-30 storm opened 102 pairs because everything-but-429 was charged).
// Every other verdict — including "" (a provider timeout, a plain 5xx) and
// connection_refused — charges, exactly as before this row.
func gatewayErrorClassChargesPair(class string) bool {
	switch class {
	case GatewayErrClassRateLimited429, GatewayErrClassRouterRefusal, GatewayErrClassGatewayInternal:
		return false
	}
	return true
}

// IsTransientGatewayErr reports whether err is a transient gateway failure
// worth a bounded same-pair retry (SCHED-GAP-080): HTTP 5xx responses, the
// gateway's HTTP 429 self-saturation response, network/timeout errors from
// client.Do (*url.Error), and read/unmarshal failures (ErrGatewayTransient).
// 401/403 are NEVER transient — they classify as ErrGatewayKeyRejected
// (terminal, GAP-035) and the retry path must not touch them. nil is never
// transient.
func IsTransientGatewayErr(err error) bool {
	if err == nil {
		return false
	}
	// Auth rejections stay terminal — the 2026-08-04 flood guard (GAP-035).
	if errors.Is(err, ErrGatewayKeyRejected) {
		return false
	}
	// A router REFUSAL is a verdict, not a blip (SCHED-GAP-16974). The routing
	// layer already decided this pair cannot serve this class of tick, so
	// re-POSTing the identical request to the identical pair cannot change the
	// answer — it only burns the transient budget before the chain advance that
	// was the right response all along. Measured in the spawn-level test for
	// 16974: refusals were retried 3 times on the same pair before advancing.
	// Note this does NOT weaken outage handling: a plain 5xx carries no router
	// marker, stays transient, and keeps its bounded same-pair retry.
	if isRouterRefusal(err) {
		return false
	}
	var gse *GatewayStatusError
	if errors.As(err, &gse) {
		return gse.StatusCode >= http.StatusInternalServerError || gse.StatusCode == http.StatusTooManyRequests
	}
	// client.Do wraps network failures, timeouts and context cancellation in
	// *url.Error — all transient (the tick context bounds the retry window).
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return true
	}
	return errors.Is(err, ErrGatewayTransient)
}

// gatewayTransientBlip reports whether a TERMINAL gateway error — one that has
// already exhausted the SCHED-GAP-080 bounded same-pair retry — is a transient
// BLIP the harness should DEFER (SCHED-GAP-203) rather than charge to the lane.
//
// This is deliberately NOT the same predicate as IsTransientGatewayErr, and the
// difference is the whole point of the row. "Worth retrying" and "never the
// lane's fault" are different questions, and two sub-classes of the retryable
// set answer the second one NO:
//
//   - context.DeadlineExceeded / context.Canceled: our OWN deadline expired
//     (the tick ctx, or a cancelled drain). The tick consumed the wall time it
//     was given — that is TickTimeout semantics with its own, already-shipped
//     contract ("no timeout backoff"), not a gateway blip. Deferring it would
//     silently convert a runaway tick into an invisible one.
//
//   - *GatewayStatusError (HTTP 5xx, the drain 503 included): a gateway
//     REFUSAL that already has its own failure class (SCHED-GAP-143's
//     ticks.failure_reason gateway_drain / gateway_transport, SCHED-GAP-136's
//     Retry-After pacing, and the auto-disable exclusion both surfaces share).
//     Those rows stay failures WITH a marker — the design that SCHED-GAP-134/143
//     landed deliberately — so the deferral path must not swallow them.
//
// What IS a blip, and what the live evidence (SCHED-GAP-203) actually measured:
//
//   - ErrGatewayTransient: the response body could not be read, could not be
//     unmarshalled, or an SSE stream ended without a terminal event — the
//     mid-run drop shape.
//   - *url.Error: the dial/handshake never completed. NOTE this shape is NOT
//     wrapped in ErrGatewayTransient (gateway_client.go returns
//     fmt.Errorf("gateway POST: %w", err) around the *url.Error), which is why
//     a predicate built on errors.Is(err, ErrGatewayTransient) alone would fix
//     only half the measured sample — the refused connect
//     (`gateway POST: Post "http://127.0.0.1:8642/v1/responses": dial tcp …:
//     connect: connection refused`, 5 of the 9 ticks) would keep failing.
func gatewayTransientBlip(err error) bool {
	if !IsTransientGatewayErr(err) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	// Everything left is a blip EXCEPT *GatewayStatusError (HTTP 5xx / drain).
	// The gateway's own HTTP 429 self-saturation is also a deferrable
	// availability refusal; it is retried by the bounded loop and, once the
	// budget is exhausted, booked as gateway_rate_limited rather than a lane
	// failure.
	var gse *GatewayStatusError
	if errors.As(err, &gse) {
		return gse.StatusCode == http.StatusTooManyRequests
	}
	return true
}

// Gateway availability error classes (SCHED-GAP-1654). These name the three
// ways a gateway REFUSES work for reasons that are not the lane's fault and
// not (until this row) distinguishable in the event log:
//
//	unavailable_503  — the endpoint answered HTTP 503. On this fleet that is
//	                   overwhelmingly the drain response ("Gateway is
//	                   draining"), i.e. a gateway restart or a saturated
//	                   handler, but a proxy in front of the gateway produces
//	                   the same code, so the class names the CODE, not a
//	                   guessed cause.
//	rate_limited_429 — the endpoint answered HTTP 429. The request was
//	                   refused for pacing; it never reached a model.
//	connection_refused — no HTTP response at all: the dial was refused
//	                   (dead listener / restarted box). Transport-level, so
//	                   the class is derived from the error chain, not from a
//	                   status code.
//
// SCHED-GAP-17091 adds the two GATEWAY-STATE classes — gateway state is never
// provider-health evidence, and (unlike the three above) never charges a
// circuit pair:
//
//	router_refusal   — HTTP 503 whose body carries a routerRefusalMarkers
//	                   verdict (no-hops, unservable-rating, …): the ROUTING
//	                   layer declined to serve — an empty-ladder outcome the
//	                   chain walk itself produced, not a dead pair.
//	gateway_internal — the gateway answering about ITS OWN state (the drain
//	                   503, an OOM-kill mass-failure): one gateway-wide event,
//	                   zero pairs.
//
// Anything else — auth rejections (GAP-035), 5xx that is not 503, deadline
// expiries, unparseable bodies — is deliberately NOT an availability class:
// those already have their own classification and must not be laundered into
// "the gateway was down".
const (
	GatewayErrClassUnavailable503  = "unavailable_503"
	GatewayErrClassRateLimited429  = "rate_limited_429"
	GatewayErrClassConnRefused     = "connection_refused"
	GatewayErrClassRouterRefusal   = "router_refusal"
	GatewayErrClassGatewayInternal = "gateway_internal"
)

// GatewayErrorClassOrder is the reporting order of the closed vocabulary
// above. Surfaces that emit or count per class iterate this slice so every
// class is present in output even at zero (never a null the reader has to
// interpret). SCHED-GAP-17091 appends the two gateway-state classes: a
// router_refusal / gateway_internal verdict is gateway ROUTING state, never
// provider-health evidence, and the availability report must render both
// classes explicitly rather than dropping their rows.
var GatewayErrorClassOrder = []string{
	GatewayErrClassUnavailable503,
	GatewayErrClassRateLimited429,
	GatewayErrClassConnRefused,
	GatewayErrClassRouterRefusal,
	GatewayErrClassGatewayInternal,
}

// ClassifyGatewayError returns the gateway availability class of err, or ""
// when err is not a gateway-availability failure (nil included). It is the
// SINGLE classification authority for the availability path: the spawn path
// emits its per-tick event from this verdict and nothing downstream may
// re-derive the class from error text.
//
// Precedence: a *GatewayStatusError names the code (503/429) — the gateway
// answered, so its own status is authoritative. Only when there is no status
// does the error chain get inspected for a refused dial
// (errors.Is(err, syscall.ECONNREFUSED) covers client.Do's *url.Error →
// *net.OpError → *os.SyscallError chain), with the lowercased message as the
// text-level fallback for a wrapped/hosted proxy that only reports the
// phrase. 401/403 never classify: ErrGatewayKeyRejected is terminal
// (GAP-035) and an auth regression must stay visible as such, not become
// gateway unavailability.
func ClassifyGatewayError(err error) string {
	if err == nil {
		return ""
	}
	var gse *GatewayStatusError
	if errors.As(err, &gse) {
		// SCHED-GAP-17091: a router refusal is a ROUTING verdict — the
		// empty-ladder 503 the chain walk itself produced — and reuses the
		// single-authority isRouterRefusal/routerRefusalMarkers vocabulary
		// (TR-340/TR-172). Classified BEFORE the status mapping: both it and
		// the drain 503 below are 503s, and the marker is the narrower,
		// deliberate verdict.
		if isRouterRefusal(err) {
			return GatewayErrClassRouterRefusal
		}
		// The gateway answering about its own state (drain, OOM-kill) is
		// gateway-internal at any 5xx status: one gateway-wide event, never
		// provider-health evidence.
		if gse.StatusCode >= http.StatusInternalServerError && gatewayInternalTextMatches(strings.ToLower(gse.msg)) {
			return GatewayErrClassGatewayInternal
		}
		switch gse.StatusCode {
		case http.StatusServiceUnavailable:
			return GatewayErrClassUnavailable503
		case http.StatusTooManyRequests:
			return GatewayErrClassRateLimited429
		}
		return ""
	}
	// SCHED-GAP-17091: the non-stream client renders a 2xx session error
	// envelope as a PLAIN error — "gateway error: <type> — <message>" — and
	// no status survives the trip. Scan ONLY the gateway-rendered part (after
	// the client's own prefix) for the routing vocabulary: a no-hops envelope
	// must classify exactly like its 503 sibling at the terminal site, or the
	// envelope leg re-opens the storm through the ""-class default charge.
	// Raw provider/network error text never carries this prefix and is never
	// scanned here.
	if s := err.Error(); strings.Contains(s, "gateway error: ") {
		rendered := s[strings.Index(s, "gateway error: ")+len("gateway error: "):]
		if class := gatewayTextRoutingClass(rendered); class != "" {
			return class
		}
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return GatewayErrClassConnRefused
	}
	if strings.Contains(strings.ToLower(err.Error()), "connection refused") {
		return GatewayErrClassConnRefused
	}
	return ""
}

// gatewayDropLabel names the gateway failure about to cost a tick its run, for
// the drop wrapper's message (SCHED-GAP-16940). Before this helper the wrapper
// said "gateway unreachable" for EVERY drop, including the 502/500 the gateway
// itself answered — the operator read "unreachable" about a process that had
// just replied. The label states only what the evidence shows:
//
//   - *GatewayStatusError: the endpoint answered, so the label carries the
//     status it returned (e.g. "gateway HTTP 502"). The detail body rides the
//     wrapped error verbatim, which is what the row's criterion 1 asks for.
//   - anything else: no HTTP answer was obtained (refused dial, teardown,
//     unreadable body) — "gateway unreachable" is then a measurement, not a
//     guess.
//
// "exec fallback disabled" is appended by the caller and stays in every
// variant: it is the real OUTCOME (this fleet runs --no-exec-fallback), not a
// cause, and several runbooks and tests key on it.
func gatewayDropLabel(err error) string {
	var gse *GatewayStatusError
	if errors.As(err, &gse) {
		return fmt.Sprintf("gateway HTTP %d", gse.StatusCode)
	}
	return "gateway unreachable"
}

// GatewayClient calls the Hermes gateway API instead of spawning processes.
type GatewayClient struct {
	// clk is this component's time seam (SCHED-GAP-169). The zero value
	// reads as the wall clock; NewLoop propagates its own clock here so a
	// test that installs a simulator clock drives the whole component tree,
	// not just evaluate().
	clk        clockSeam
	baseURL    string
	apiKey     string
	httpClient *http.Client
	timeout    time.Duration
}

// NewGatewayClient creates a client targeting the Hermes gateway API.
func NewGatewayClient(baseURL, apiKey string, timeout time.Duration) *GatewayClient {
	return &GatewayClient{
		baseURL: baseURL,
		apiKey:  apiKey,
		httpClient: &http.Client{
			Timeout: timeout,
		},
		timeout: timeout,
	}
}

// ResponseRequest mirrors the Hermes /v1/responses request body.
type ResponseRequest struct {
	Input           string `json:"input"`
	Model           string `json:"model,omitempty"`
	Provider        string `json:"provider,omitempty"`         // empty = gateway default (was silently defaulting fleet spawns to the main key)
	RequireApproval *bool  `json:"require_approval,omitempty"` // nil = use gateway default, false = disable approvals
	// Stream (SCHED-GAP-119): true asks the gateway for the SSE surface so
	// the scheduler can observe turn activity and apply an IDLE deadline
	// instead of GAP-117's wall clock. Omitted (nil) on the legacy path.
	Stream *bool `json:"stream,omitempty"`
}

// Response mirrors the Hermes /v1/responses response body.
type Response struct {
	ID     string         `json:"id"`
	Status string         `json:"status"`
	Model  string         `json:"model"`
	Output []OutputItem   `json:"output"`
	Usage  Usage          `json:"usage"`
	Error  *ResponseError `json:"error,omitempty"`
	// UsagePresent (SCHED-GAP-16947) records whether the terminal envelope
	// carried a `usage` object AT ALL — the distinction between an absent key
	// and a measured zero, which the plain Usage struct cannot express (both
	// decode to 0). Measured 2026-10-29: 22.5% of dry tick traces carry no
	// tokens_out field, and booking that absence as a measured 0 is exactly
	// how a silent session reads as an idle one. Populated by UnmarshalJSON on
	// every decode path (JSON body and the SSE terminal envelope); a struct
	// literal in a test leaves it false, which is the correct "no envelope"
	// default.
	UsagePresent bool `json:"-"`
}

// UnmarshalJSON decodes the envelope and records usage-key PRESENCE. The
// alias type drops the method set (so there is no recursion) but keeps every
// JSON tag; the second decode reads only the raw `usage` value to distinguish
// "the gateway sent no usage object" from "the gateway measured 0 tokens".
func (r *Response) UnmarshalJSON(data []byte) error {
	type responseAlias Response
	var alias responseAlias
	if err := json.Unmarshal(data, &alias); err != nil {
		return err
	}
	var probe struct {
		Usage json.RawMessage `json:"usage"`
	}
	if err := json.Unmarshal(data, &probe); err == nil {
		alias.UsagePresent = len(probe.Usage) > 0 && !bytes.Equal(bytes.TrimSpace(probe.Usage), []byte("null"))
	}
	*r = Response(alias)
	return nil
}

// OutputItem is a message or tool call in the response output.
type OutputItem struct {
	Type    string         `json:"type"`
	Role    string         `json:"role,omitempty"`
	Content []ContentBlock `json:"content,omitempty"`
}

// ContentBlock is a block of content (text, tool_use, etc.)
type ContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// Usage holds token usage info.
type Usage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	TotalTokens  int `json:"total_tokens"`
}

// ResponseError is an error from the API.
type ResponseError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
}

// maxRawErrorDetail (DOGFOOD-036) caps the raw-body fallback in
// authErrorDetail. Every failed tick row used to store ~4.16KB of the
// gateway's raw 503 body (the 4096-byte read cap plus the "gateway POST: "
// prefix) because the live shape's `error` field is a plain string the object
// envelope could not decode — the diagnostic blob was duplicated per tick and
// ~79% of GET /api/v1/ticks?limit=300 payload. Structured fields are
// extracted first; only a non-JSON body is truncated here.
const maxRawErrorDetail = 256

// gatewayErrorBodyMaxBytes bounds the non-2xx body read at the HTTP surface.
// The 503 drain/refusal bodies on this fleet carry the error string, a
// failure_reason and a ~4KB `_router` diagnostic object, so the read must be
// large enough for json.Unmarshal to see the COMPLETE document — a truncated
// body fails to parse and would silently fall back to the raw-text path even
// with the string shape supported. authErrorDetail caps what is STORED, not
// what is read.
const gatewayErrorBodyMaxBytes = 64 * 1024

// authErrorDetail extracts a human-readable detail from a gateway error
// body. Preference order:
//
//  1. the object envelope {"error": {"type", "message"}} (keeps the gateway's
//     own classification, e.g. "auth_error: Invalid gateway API key");
//  2. the plain-string shape the live gateway actually sends on 503 drain and
//     router refusals (DOGFOOD-036): {"error": "<text>", "failure_reason":
//     "<why>", "_router": {...}}. The error string renders as-is (it already
//     carries its type prefix, e.g. "invalid_request_error: Gateway is
//     draining existing work; retry shortly."), the router-internal `_router`
//     blob is dropped, and failure_reason is appended when present so
//     isRouterRefusal keeps classifying from the rendered text;
//  3. a raw-body fallback for non-JSON bodies, truncated to maxRawErrorDetail
//     so a diagnostic blob can never flood the ticks table again.
func authErrorDetail(body []byte) string {
	var envelope struct {
		Error ResponseError `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err == nil {
		switch {
		case envelope.Error.Type != "" && envelope.Error.Message != "":
			return envelope.Error.Type + ": " + envelope.Error.Message
		case envelope.Error.Message != "":
			return envelope.Error.Message
		}
	}
	var strEnvelope struct {
		Error         string `json:"error"`
		FailureReason string `json:"failure_reason"`
	}
	if err := json.Unmarshal(body, &strEnvelope); err == nil && strEnvelope.Error != "" {
		if strEnvelope.FailureReason != "" {
			return strEnvelope.Error + " failure_reason: " + strEnvelope.FailureReason
		}
		return strEnvelope.Error
	}
	raw := strings.TrimSpace(string(body))
	if len(raw) > maxRawErrorDetail {
		raw = string([]rune(raw)[:maxRawErrorDetail])
	}
	return raw
}

// ExtractText returns the first output_text block content, or empty string.
func (r *Response) ExtractText() string {
	for _, item := range r.Output {
		if item.Type == "message" {
			for _, block := range item.Content {
				if block.Type == "output_text" {
					return block.Text
				}
			}
		}
	}
	return ""
}

// HasAssistantMessage reports whether the response carries any assistant
// output item (role="assistant").
//
// SCHED-GAP-205: a status="completed" response with NO assistant output item
// but non-zero token usage is a provider that billed for tokens and never
// produced a real assistant message — the same zero-assistant shape as the
// 102 instant-death (0/0 tokens), only with real billing behind it. Empty
// Output with 0/0 usage stays 102's domain; this helper feeds the gate arm
// that catches the non-zero-token zero-assistant completion.
func (r *Response) HasAssistantMessage() bool {
	for _, item := range r.Output {
		if item.Role == "assistant" {
			return true
		}
	}
	return false
}

// Ping checks whether the gateway API is reachable and authenticated with
// the client's shared daemon key.
func (g *GatewayClient) Ping(ctx context.Context) error {
	return g.health(ctx, "")
}

// ValidateKey probes the gateway with the given key (GAP-035). A per-project
// key is validated BEFORE dispatch so a rejected key fails the tick fast with
// a clear classification instead of burning a full SendResponse cycle (and
// potentially thousands of them fleet-wide). Returns ErrGatewayKeyRejected
// (wrapped) on 401/403, a plain error on other failures. A gateway whose
// /health does not authenticate keys returns nil — the SendResponse status
// check is the dispatch-time backstop.
func (g *GatewayClient) ValidateKey(ctx context.Context, key string) error {
	return g.health(ctx, key)
}

// health performs the authenticated /health probe shared by Ping (daemon
// key) and ValidateKey (per-project key). 401/403 are classified as
// ErrGatewayKeyRejected so callers can distinguish a key regression from a
// transient gateway outage.
func (g *GatewayClient) health(ctx context.Context, key string) error {
	req, err := http.NewRequestWithContext(ctx, "GET", g.baseURL+"/health", nil)
	if err != nil {
		return err
	}
	g.setAuth(req, key)
	resp, err := g.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, gatewayErrorBodyMaxBytes))
		return fmt.Errorf("%w (HTTP %d): %s", ErrGatewayKeyRejected, resp.StatusCode, authErrorDetail(body))
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("gateway health: HTTP %d", resp.StatusCode)
	}
	return nil
}

// SendResponse sends a prompt to the gateway and returns the text result.
// This replaces exec.Command("hermes", "chat", "-q", prompt, ...)
//
// key overrides the client's default API key for this one request. Pass ""
// to use the daemon-level shared key (--gateway-key). Foreman spawns pass
// project.GatewayKey when set, so each foreman authenticates with its own
// key (Bane 2026-07-31).
func (g *GatewayClient) SendResponse(ctx context.Context, prompt, model, provider, key string) (*Response, error) {
	return g.SendResponseWithSessionKey(ctx, prompt, model, provider, key, "")
}

// SendResponseWithSessionKey is SendResponse plus the optional
// X-Hermes-Session-Key header. A non-empty sessionKey scopes the run under
// that stable identifier (SCHED-GAP-074): scheduler ticks pass their tick id
// so Hermes records it as sessions.session_key for durable tick attribution.
// This is independent of the response/envelope identifier stored in
// ticks.session_id. An empty sessionKey sends no header, matching legacy behavior exactly.
func (g *GatewayClient) SendResponseWithSessionKey(ctx context.Context, prompt, model, provider, key, sessionKey string) (*Response, error) {
	noApproval := false
	reqBody := ResponseRequest{
		Input:           prompt,
		Model:           model,
		Provider:        provider,
		RequireApproval: &noApproval, // scheduler agents never need approval
	}
	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", g.baseURL+"/v1/responses",
		bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if sessionKey != "" {
		req.Header.Set("X-Hermes-Session-Key", sessionKey)
	}
	g.setAuth(req, key)

	resp, err := g.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gateway POST: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	// GAP-035: the gateway response STATUS is authoritative. Before this
	// guard, a 401 whose body happened to be valid JSON without an "error"
	// field unmarshalled into an empty Response and the spawn "succeeded"
	// silently — the exact failure mode of the 2026-08-04 outage. 401/403
	// are classified as ErrGatewayKeyRejected (terminal, no retry flood);
	// any other non-2xx fails the request instead of pretending success.
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, gatewayErrorBodyMaxBytes))
		return nil, fmt.Errorf("%w (HTTP %d): %s", ErrGatewayKeyRejected, resp.StatusCode, authErrorDetail(body))
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, gatewayErrorBodyMaxBytes))
		// SCHED-GAP-080: carry the status code so the spawn path can
		// classify 5xx as transient. Error() text is byte-identical to the
		// legacy plain error ("gateway POST: HTTP <code>: <detail>").
		// SCHED-GAP-136: parse Retry-After (seconds-form) so the retry
		// loop can honor the server's pacing hint.
		retryAfter := time.Duration(0)
		if ra := resp.Header.Get("Retry-After"); ra != "" {
			if secs, err := strconv.Atoi(strings.TrimSpace(ra)); err == nil && secs > 0 {
				retryAfter = time.Duration(secs) * time.Second
			}
		}
		return nil, &GatewayStatusError{
			StatusCode: resp.StatusCode,
			RetryAfter: retryAfter,
			msg:        fmt.Sprintf("gateway POST: HTTP %d: %s", resp.StatusCode, authErrorDetail(body)),
		}
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		// SCHED-GAP-080: a body-read failure is transport-level transient —
		// the response was accepted but never fully received.
		return nil, fmt.Errorf("read response: %w: %w", ErrGatewayTransient, err)
	}

	var result Response
	if err := json.Unmarshal(body, &result); err != nil {
		// SCHED-GAP-080: an unparseable 2xx body is a gateway-side transient
		// (e.g. a 500 HTML error page behind a 200, or mid-restart garbage).
		return nil, fmt.Errorf("unmarshal response: %w: %w", ErrGatewayTransient, err)
	}

	if result.Error != nil {
		return nil, fmt.Errorf("gateway error: %s — %s", result.Error.Type, result.Error.Message)
	}

	return &result, nil
}

// setAuth sets the Authorization header. A non-empty key overrides the
// client default (per-foreman key); empty falls back to the shared daemon key.
func (g *GatewayClient) setAuth(req *http.Request, key string) {
	effective := key
	if effective == "" {
		effective = g.apiKey
	}
	if effective != "" {
		req.Header.Set("Authorization", "Bearer "+effective)
	}
}

// ResetHttpClient replaces the internal http.Client with a fresh one,
// avoiding stale connection pools after a gateway restart.
func (g *GatewayClient) ResetHttpClient() {
	g.httpClient = &http.Client{Timeout: g.timeout}
}

// SetClock installs the clock this gateway client reads and waits on
// (SCHED-GAP-169). nil keeps the wall clock.
func (g *GatewayClient) SetClock(c clock.Clock) { g.clk.Set(c) }

// clock returns the client's clock, never nil.
func (g *GatewayClient) clock() clock.Clock { return g.clk.Get() }
