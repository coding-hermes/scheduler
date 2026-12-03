package scheduler

// SCHED-GAP-16982 — a relay/bus dispatch refusal is HARNESS-class, not a
// project failure.
//
// code-factory-qa was auto-disabled at a 91.3% failure rate whose denominator
// was ONE incident: 82 consecutive ticks failed with
// `bus: dispatch refused (403): GUARD_BLOCKED` from remote agent cf-node. The
// refusal happened on the Crier relay, before any project code ran, but
// HarnessFailure had no marker for it, so every refusal counted as the lane's
// own failure and kept re-arming auto-disable.
//
// The classifier must match the scheduler-owned sentinel text
// (internal/bus/dispatch.go ErrDispatchRefused) plus the relay's documented
// 403 guard detail. It must NOT match an unrelated 403 or a genuine
// project-side failure.

import (
	"testing"

	"github.com/coding-hermes/scheduler/internal/bus"
)

func TestSCHEDGAP16982_RelayDispatchRefusalIsHarnessClass(t *testing.T) {
	const wantClass = "dispatch_refused"

	refusals := []struct {
		name    string
		errText string
	}{
		{
			name:    "live stored 403 guard block",
			errText: `bus: dispatch refused (403): GUARD_BLOCKED`,
		},
		{
			name:    "full dispatch error from the bus client",
			errText: `bus: dispatch agent "cf-node" (corr 01J8Z6R5W7): bus: dispatch refused (403): GUARD_BLOCKED`,
		},
		{
			name:    "case-insensitive guard detail",
			errText: `BUS: DISPATCH REFUSED (403): guard_blocked`,
		},
		{
			name:    "other 4xx dispatch refusal",
			errText: `bus: dispatch refused (400): payload is required`,
		},
		{
			name:    "guard-block detail without the sentinel prefix",
			errText: `relay rejected delivery: GUARD_BLOCKED`,
		},
	}

	for _, tc := range refusals {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			if !HarnessFailure(tc.errText) {
				t.Errorf("HarnessFailure(%q) = false, want true — a relay dispatch refusal never reached the project and must stay out of lane accounting", tc.errText)
			}
			if FailureIsLaneAttributableT("failed", tc.errText, "") {
				t.Errorf("FailureIsLaneAttributableT(failed, %q, \"\") = true, want false — the refusal must not count against the lane", tc.errText)
			}
			if got := failureReasonClass(tc.errText); got != wantClass {
				t.Errorf("failureReasonClass(%q) = %q, want %q — the persisted class must name the relay hop, not the gateway", tc.errText, got, wantClass)
			}
		})
	}

	// Pin the scheduler-owned sentinel itself: a future rename of
	// bus.ErrDispatchRefused must fail here rather than silently stop being
	// classified.
	if !HarnessFailure(bus.ErrDispatchRefused.Error()) {
		t.Errorf("HarnessFailure(%q) = false, want true — the bus refusal sentinel must be classified", bus.ErrDispatchRefused.Error())
	}
	if got := failureReasonClass(bus.ErrDispatchRefused.Error()); got != wantClass {
		t.Errorf("failureReasonClass(%q) = %q, want %q", bus.ErrDispatchRefused.Error(), got, wantClass)
	}

	// Negative controls: a project-attributable failure and a bare 403 that
	// the relay did not refuse must keep counting against the lane.
	controls := []struct {
		name    string
		errText string
	}{
		{"project-side failure", `exit status 2: judge rejected the criteria evidence`},
		{"unrelated 403", `remote API returned 403 Forbidden`},
		{"dispatch target unknown", `bus: dispatch target unknown: no such agent`},
	}
	for _, tc := range controls {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			if HarnessFailure(tc.errText) {
				t.Errorf("HarnessFailure(%q) = true, want false — the relay-refusal marker must stay narrow", tc.errText)
			}
			if !FailureIsLaneAttributableT("failed", tc.errText, "") {
				t.Errorf("FailureIsLaneAttributableT(failed, %q, \"\") = false, want true — a control failure must still count", tc.errText)
			}
			if got := failureReasonClass(tc.errText); got != "" {
				t.Errorf("failureReasonClass(%q) = %q, want empty (project-attributable)", tc.errText, got)
			}
		})
	}
}
