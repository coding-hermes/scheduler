package scheduler

// SCHED-GAP-17091 — the classifier and belt units behind the no-hops storm
// fix. The spawn-level RED-proof lives in schedgap17091_ladder_empty_test.go;
// this file pins the decision points themselves:
//
//   - ClassifyGatewayError gains the router_refusal class keyed on the
//     EXISTING isRouterRefusal/routerRefusalMarkers table (TR-340/TR-172
//     single authority — no second marker list), and the gateway_internal
//     class for the gateway's own state texts (drain, OOM-kill).
//   - The plain-text legs (failed-session envelope, the non-stream client's
//     "gateway error: …" rendering) classify identically to the
//     *GatewayStatusError siblings.
//   - CircuitClient.RecordFailure refuses any reason matching the marker
//     vocabulary WITHOUT invoking the circuit script (the belt).
//   - gatewayErrorClassChargesPair: only the verdicts that are genuine
//     provider-health evidence charge a pair.

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestSCHED17091_ClassifyGatewayError_RoutingAndInternalClasses(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "storm 503 no-hops is router_refusal",
			err: &GatewayStatusError{StatusCode: http.StatusServiceUnavailable,
				msg: "gateway POST: HTTP 503: no open hop for this request failure_reason: no-hops"},
			want: GatewayErrClassRouterRefusal,
		},
		{
			name: "unservable-rating 503 is router_refusal",
			err: &GatewayStatusError{StatusCode: http.StatusServiceUnavailable,
				msg: `gateway POST: HTTP 503: {"error": "no eligible model for this rating", "failure_reason": "unservable-rating"}`},
			want: GatewayErrClassRouterRefusal,
		},
		{
			name: "registry-missing 503 is router_refusal",
			err: &GatewayStatusError{StatusCode: http.StatusServiceUnavailable,
				msg: `gateway POST: HTTP 503: {"error": "registry-missing for lane docs"}`},
			want: GatewayErrClassRouterRefusal,
		},
		{
			name: "plain 503 stays unavailable_503 (still charges a pair)",
			err: &GatewayStatusError{StatusCode: http.StatusServiceUnavailable,
				msg: "gateway POST: HTTP 503: upstream connect error"},
			want: GatewayErrClassUnavailable503,
		},
		{
			name: "drain 503 is gateway_internal",
			err: &GatewayStatusError{StatusCode: http.StatusServiceUnavailable,
				msg: "gateway POST: HTTP 503: invalid_request_error: Gateway is draining existing work; retry shortly."},
			want: GatewayErrClassGatewayInternal,
		},
		{
			name: "OOM-kill 502 is gateway_internal (non-503 5xx arm)",
			err: &GatewayStatusError{StatusCode: http.StatusBadGateway,
				msg: "gateway POST: HTTP 502: oom-killed: gateway worker process 8642 exceeded the memory limit"},
			want: GatewayErrClassGatewayInternal,
		},
		{
			name: "plain 502 keeps no availability class",
			err:  &GatewayStatusError{StatusCode: http.StatusBadGateway, msg: "gateway POST: HTTP 502: bad gateway"},
			want: "",
		},
		{
			name: "429 stays rate_limited_429",
			err:  &GatewayStatusError{StatusCode: http.StatusTooManyRequests, msg: "gateway POST: HTTP 429: slow down"},
			want: GatewayErrClassRateLimited429,
		},
		{
			name: "client-rendered no-hops envelope classifies like its 503 sibling",
			err:  errors.New("gateway error: server_error — gateway upstream: HTTP 503: no open hop for this request failure_reason: no-hops"),
			want: GatewayErrClassRouterRefusal,
		},
		{
			name: "client-rendered drain envelope is gateway_internal",
			err:  errors.New("gateway error: invalid_request_error — Gateway is draining existing work; retry shortly."),
			want: GatewayErrClassGatewayInternal,
		},
		{
			name: "provider text without the gateway envelope prefix is never scanned",
			err:  errors.New("provider 500: CUDA out of memory on hop 3"),
			want: "",
		},
		{
			name: "refused dial stays connection_refused",
			err:  errors.New(`Post "http://127.0.0.1:8642/v1/responses": dial tcp 127.0.0.1:8642: connect: connection refused`),
			want: GatewayErrClassConnRefused,
		},
		{
			name: "nil is not a class",
			err:  nil,
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyGatewayError(tc.err); got != tc.want {
				t.Errorf("ClassifyGatewayError(%v) = %q, want %q", tc.err, got, tc.want)
			}
			// The spawn path hands the classifier a WRAPPED error — the
			// verdict must survive the wrap.
			wrapped := fmt.Errorf("gateway unreachable and exec fallback disabled: %w", tc.err)
			if got := ClassifyGatewayError(wrapped); got != tc.want {
				t.Errorf("ClassifyGatewayError(wrapped) = %q, want %q (verdict must survive a wrap)", got, tc.want)
			}
		})
	}
}

func TestSCHED17091_ChargePredicateMatchesZeroPairContract(t *testing.T) {
	charging := []string{
		GatewayErrClassUnavailable503, // plain 503 outage — pinned charged by the 16974 no-verdict arm
		GatewayErrClassConnRefused,    // refused dial
		"",                            // provider timeout / plain 5xx / 401-family terminal errors
	}
	for _, class := range charging {
		if !gatewayErrorClassChargesPair(class) {
			t.Errorf("gatewayErrorClassChargesPair(%q) = false, want true — genuine provider evidence must charge", class)
		}
	}
	for _, class := range []string{GatewayErrClassRateLimited429, GatewayErrClassRouterRefusal, GatewayErrClassGatewayInternal} {
		if gatewayErrorClassChargesPair(class) {
			t.Errorf("gatewayErrorClassChargesPair(%q) = true, want false — gateway state must never charge a pair", class)
		}
	}
}

func TestSCHED17091_CircuitClientRefusesRefusalReasons(t *testing.T) {
	stormReason := "gateway failure: gateway POST: HTTP 503: no open hop for this request failure_reason: no-hops"

	t.Run("belt refuses the storm reason without running the script", func(t *testing.T) {
		capture := filepath.Join(t.TempDir(), "circuit_calls.txt")
		cc := NewCircuitClient([]string{writeFakeCircuit(t, capture)}, 0)
		if ok := cc.RecordFailure(t.Context(), "prov-one", "model-one", stormReason); ok {
			t.Error("RecordFailure returned true for a router-refusal reason — the belt must refuse it")
		}
		if _, err := os.Stat(capture); !os.IsNotExist(err) {
			t.Errorf("circuit script was invoked for a refusal reason — the belt must refuse BEFORE the subprocess (capture exists: %v)", err)
		}
	})

	t.Run("belt still records genuine provider reasons", func(t *testing.T) {
		capture := filepath.Join(t.TempDir(), "circuit_calls.txt")
		cc := NewCircuitClient([]string{writeFakeCircuit(t, capture)}, 0)
		if ok := cc.RecordFailure(t.Context(), "prov-one", "model-one", "gateway 401/403 rejected pair"); !ok {
			t.Fatal("RecordFailure returned false for a genuine provider reason")
		}
		if n := circuitCallCountTolerant(t, capture); n != 1 {
			t.Fatalf("circuit invocations = %d, want 1 — the belt must not over-refuse", n)
		}
	})

	t.Run("RecordSuccess is unaffected by the belt", func(t *testing.T) {
		capture := filepath.Join(t.TempDir(), "circuit_calls.txt")
		cc := NewCircuitClient([]string{writeFakeCircuit(t, capture)}, 0)
		if ok := cc.RecordSuccess(t.Context(), "prov-two", "model-two"); !ok {
			t.Fatal("RecordSuccess returned false on a healthy script")
		}
		if n := circuitCallCountTolerant(t, capture); n != 1 {
			t.Fatalf("circuit invocations = %d, want 1", n)
		}
	})
}

func TestSCHED17091_GatewayTextRoutingClassMatchesStatusShapes(t *testing.T) {
	// The failed-session / envelope legs carry only TEXT — the same verdict
	// must fall out of it as from the wrapped *GatewayStatusError shapes.
	if got := gatewayTextRoutingClass("gateway upstream: HTTP 503: no open hop for this request failure_reason: no-hops"); got != GatewayErrClassRouterRefusal {
		t.Errorf("gatewayTextRoutingClass(no-hops text) = %q, want %q", got, GatewayErrClassRouterRefusal)
	}
	if got := gatewayTextRoutingClass("invalid_request_error: Gateway is draining existing work; retry shortly."); got != GatewayErrClassGatewayInternal {
		t.Errorf("gatewayTextRoutingClass(drain text) = %q, want %q", got, GatewayErrClassGatewayInternal)
	}
	for _, clean := range []string{
		"provider 500: internal tensor error",
		"session_persistence_failed: database disk image is malformed",
		"",
	} {
		if got := gatewayTextRoutingClass(clean); got != "" {
			t.Errorf("gatewayTextRoutingClass(%q) = %q, want \"\" — clean provider text must never read as a routing outcome", clean, got)
		}
	}
	if got := ClassifyGatewayError(&GatewayStatusError{StatusCode: http.StatusServiceUnavailable, msg: "x"}); got != GatewayErrClassUnavailable503 {
		t.Errorf("plain 503 = %q, want %q (the plain-503 charge path must stay intact)", got, GatewayErrClassUnavailable503)
	}
}
