package scheduler

import (
	"log"
	"sync"
	"time"
)

// SCHED-GAP-17097: a restart can leave the daemon with NO gateway client for
// hours. The per-tick nil-client path already books a DEFERRED tick and emits
// a HIGH event, but that is one line per tick — 3.5 hours of them read as
// routine lane deferrals rather than one fleet-wide outage, and nothing says
// WHICH endpoint/key source failed to resolve.
//
// gatewayClientMissingWarner adds the missing fleet-level voice: ONE loud line
// per window naming the missing endpoint/key source and how many admissions
// deferred since the previous line. It never changes an outcome — it can only
// add a log line — so every error path is a plain return.
const gatewayClientMissingWindow = 5 * time.Minute

// gatewayClientMissingWarner is guarded by its own mutex, deliberately not
// S.mu: the dispatch path must never contend on the active-tick lock to write
// an observability line (same doctrine as gwMu).
type gatewayClientMissingWarner struct {
	mu         sync.Mutex
	last       time.Time
	suppressed int
}

// note records one nil-client admission attempt. It returns true only when it
// emitted the windowed warning; the per-tick DEFERRED line stays the caller's.
func (w *gatewayClientMissingWarner) note(now time.Time, endpoint, keySource, project string, logf func(string, ...any)) bool {
	if logf == nil {
		logf = log.Printf
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.last.IsZero() && now.Sub(w.last) < gatewayClientMissingWindow {
		w.suppressed++
		return false
	}
	deferred := w.suppressed
	w.last = now
	w.suppressed = 0

	ep := endpoint
	if ep == "" {
		ep = "unset (no --gateway-url and no global endpoint resolved)"
	}
	ks := keySource
	if ks == "" {
		ks = "unset (no gateway key resolved)"
	}
	logf("GATEWAY-CLIENT: NONE INSTALLED — every dispatch defers until the reconnector derives one "+
		"(project=%s endpoint=%s key_source=%s; %d admission(s) deferred since the previous line; "+
		"re-warn every %s until a client is installed, SCHED-GAP-17097)",
		project, ep, ks, deferred, gatewayClientMissingWindow)
	return true
}
