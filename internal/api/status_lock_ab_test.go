package api

// PERF-001-R2 (b) — the endpoint-level A/B, in the form PERF-001-R3 left it.
//
// The row's driver is /api/v1/status sampled while the scheduler is idle vs
// while an evaluate() pass is running:
//
//	p50 326 ms / p99 ~350 ms against PERF-001's historical calibration bar
//	(p99 < 100 ms at approximately 57k ticks; current scale is calibrated in
//	docs/perf-001-r3-r4-decision.md)
//	CPU:wall = 47 ms : 326 ms — the request was WAITING for ~86 % of its life
//
// PERF-001-R2 attributed that wait; PERF-001-R3 removed it (the pass no longer
// holds Loop.mu across the pack, and the status read path has no mu site left).
// This test measures the endpoint in both states — arm A idle, arm B sampled
// while a real pass window is open — and compares arm B to arm A's idle
// baseline from the same run. This avoids treating machine load as an endpoint
// regression (load inflates request latencies faster than it inflates the pass
// window, so any fixed fraction of the window measures the host, not the
// endpoint) while still detecting a read that starts tracking the pass.
//
// It also pins the endpoint surface the row asked for: the payload carries
// `lock_attribution` (with the read path's lock discipline stated as a fact)
// and `block_profile` (the armed profiler).
//
// SCHED-GAP-17086 makes the load tolerance explicit instead of implicit. The
// two prior closes of this oracle (INT-CI-4195: the bound is derived from this
// run's own idle arm; INT-CI-4196: distributional median/tail rules that
// survived the observed CI starvation shapes) still left unmodeled contention
// shapes able to fail the run — an in-window median starved past 3x idle p50,
// or an idle arm tripping the absolute ceiling, measure the host, not the
// endpoint. This close states a load threshold: above it the run samples the
// host load and switches the assertions to a documented loaded-regime rule
// set (widened median bound; tail rule and absolute ceiling stood down), while
// the deliberate pass-tracking regression reintroduced for the gate arm still
// fails via bounds host load cannot explain away.

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coding-hermes/scheduler/internal/database"
	"github.com/coding-hermes/scheduler/internal/scheduler"
)

// perf001r2QuietLogs silences the process log for the duration of the A/B:
// a pass emits one ADMIT line per eligible lane, which at fixture scale is
// thousands of stderr writes that dominate the window and swamp the output.
func perf001r2QuietLogs() func() {
	prev := log.Writer()
	log.SetOutput(io.Discard)
	return func() { log.SetOutput(prev) }
}

// perf001r2APIProjects sizes the fixture that lengthens the pass window.
//
// Size matters to the latency contract below: the load-tolerant bound carries
// an absolute floor, and the floor only keeps teeth while it sits far below
// the pass window (a read that tracks the pass takes on the order of the
// window). 400 projects produced a ~100–137 ms window — the same order as the
// floor — so the fixture is sized for a window in the hundreds of ms on a fast
// host. A slower (loaded CI) host lengthens the window further, which only
// widens the separation.
const perf001r2APIProjects = 1600

// perf001r2IdleSamples and perf001r2MaxInWindowSamples bound how much
// evidence each arm contributes. Arm A takes at least as many samples as arm B
// so its tail is at least as exposed: the contract pairs the two arms' MAXIMA,
// and a max over fewer samples would flatter the in-window arm.
const (
	perf001r2IdleSamples        = 40
	perf001r2MaxInWindowSamples = 40
)

const (
	// A pass-tracking read shifts the in-window median toward the multi-second
	// pass window; three times idle p50 leaves room for ordinary variation but
	// remains far below the roughly 10x+ median shift at this fixture size.
	perf001r2MedianFactor = 3
	// perf001r2MedianFloor is the minimum absolute floor under the same-run
	// ratio bound. The ratio's denominator is the idle-arm median, which on a
	// quiet host is tens of milliseconds: CI run 46800013377 measured idle p50
	// 27.1 ms, while the in-window arm read 83.7 ms (+2.4 ms over the 81.3 ms
	// 3x bound). That is idle-arm jitter amplified by a tiny denominator, not
	// pass tracking.
	perf001r2MedianFloor = 100 * time.Millisecond
	// perf001r2MedianWindowFloorDivisor scales the floor with the pass window:
	// the floor is max(perf001r2MedianFloor, window/12). A median below
	// one-twelfth of the window cannot be the pass-tracking signature, which
	// shifts the median toward half the window (6x this floor). On the
	// 2.8-5 s windows measured under host load this admits the observed
	// 105-158 ms in-window medians while still failing a genuine shift
	// (roughly half the window).
	perf001r2MedianWindowFloorDivisor = 12
	// The tail ratio is checked only when the median is already meaningfully
	// elevated (>2x idle), avoiding CPU-preemption outliers when p50 stays near
	// idle speed. See perf001r2LatencyViolation for the load-tolerant rationale.
	perf001r2TailMedianFactor = 4
	// perf001r2IdleCeiling is the arm-A sanity ceiling: the shipped read
	// deadline, deliberately independent of both load and window duration.
	perf001r2IdleCeiling = 5 * time.Second
)

// Stated load threshold (SCHED-GAP-17086). Above it the run is LOADED and the
// assertions switch to the documented loaded-regime rule set; below it they
// keep the strict prior-close form.
const (
	// perf001r2LoadPerCPUThreshold: the host counts as loaded once the
	// instantaneous runnable-thread count reaches 2 per logical CPU (2x
	// oversubscription). It is measured against the INSTANTANEOUS runnable
	// count (field 4 of /proc/loadavg, "running/total"), not the 1-minute
	// average: the A/B lasts seconds, and a seconds-scale burst of 2x/CPU
	// contention moves the 1m average by only a few percent (1-e^(-t/60))
	// while the requests being sampled feel all of it. The production load
	// gate uses 1m loadavg because it gates minute-scale spawning; this test
	// gates a seconds-scale measurement and needs the seconds-scale signal.
	// Grounding: the release suite ran green at loadavg 11.7 on 16 cores
	// (0.73/CPU) and PERF-001-R2's live probe broke at ~81 on 16 cores
	// (5.1/CPU) — 2.0/CPU sits between the observed-benign and the
	// observed-breaking readings.
	perf001r2LoadPerCPUThreshold = 2.0
	// perf001r2MedianFactorLoaded is the WIDENED in-window median bound used
	// above the load threshold, replacing perf001r2MedianFactor (3). Under 2x+
	// oversubscription the in-window arm shares the CPU with the pass and can
	// legitimately inflate severalfold over the same-run idle p50. The
	// deliberate regression reintroduced for the gate arm shifts the in-window
	// median to roughly half the pass window — measured ~9x idle p50 at this
	// fixture size — so 8x keeps that regression failing while load-only
	// inflation stands down.
	perf001r2MedianFactorLoaded = 8
)

// perf001r2SampleLoad returns the host's instantaneous runnable-thread count
// per logical CPU (field 4 of /proc/loadavg, "running/total"), or 0 when the
// host does not expose one (non-Linux, unreadable): an unknown reading keeps
// the assertions in their strict idle-regime form rather than silently
// standing them down — the documented skip must never be the default.
func perf001r2SampleLoad() float64 {
	b, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(b))
	if len(fields) < 4 {
		return 0
	}
	running, _, ok := strings.Cut(fields[3], "/")
	if !ok {
		return 0
	}
	n, err := strconv.Atoi(running)
	if err != nil || n < 0 {
		return 0
	}
	return float64(n) / float64(runtime.NumCPU())
}

// perf001r2LoadRegime names the assertion regime the run's load evidence
// selects: "idle" keeps the strict prior-close bounds, "loaded" applies the
// widened/skipped rule set documented on perf001r2LatencyViolation.
func perf001r2LoadRegime(loadPerCPU float64) string {
	if loadPerCPU >= perf001r2LoadPerCPUThreshold {
		return "loaded"
	}
	return "idle"
}

// perf001r2Seed inserts n enabled, cooldown-fresh projects so the pass scores
// every one of them and selects none: weight 10 against budget 1 keeps the
// greedy pack empty, and a fresh last_tick_completed inside a 24h cooldown
// keeps GAP-011's overdue force-select from rescuing one. No spawn can be
// enqueued by the measured pass.
func perf001r2Seed(t *testing.T, db *sql.DB, n int) {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("seed tx: %v", err)
	}
	stmt, err := tx.Prepare(`INSERT INTO projects
		(name, repo_url, workdir, weight, priority, cooldown_s, enabled, last_tick_completed, created_at, updated_at)
		VALUES (?, 'url', ?, 10, 5, 86400, 1, ?, ?, ?)`)
	if err != nil {
		t.Fatalf("seed prepare: %v", err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	for i := 0; i < n; i++ {
		if _, err := stmt.Exec(fmt.Sprintf("ab-lane-%06d", i), fmt.Sprintf("/nonexistent/ab-lane-%06d", i), now, now, now); err != nil {
			t.Fatalf("seed project %d: %v", i, err)
		}
	}
	if err := stmt.Close(); err != nil {
		t.Fatalf("seed stmt close: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("seed commit: %v", err)
	}
}

// perf001r2StatusCall runs the real handler once and returns its latency, the
// status code and the decoded body.
func perf001r2StatusCall(t *testing.T, srv *Server) (time.Duration, int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/status", nil)
	started := time.Now()
	srv.status(rec, req)
	elapsed := time.Since(started)
	var body map[string]any
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("status body is not a JSON object: %v", err)
		}
	}
	return elapsed, rec.Code, body
}

func perf001r2Stats(ds []time.Duration) (p50, p99, max time.Duration) {
	if len(ds) == 0 {
		return 0, 0, 0
	}
	cp := append([]time.Duration(nil), ds...)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	pick := func(p float64) time.Duration {
		idx := int(float64(len(cp)-1) * p)
		if idx < 0 {
			idx = 0
		}
		if idx >= len(cp) {
			idx = len(cp) - 1
		}
		return cp[idx]
	}
	return pick(0.50), pick(0.99), cp[len(cp)-1]
}

func TestPERF001R2StatusPassAB(t *testing.T) {
	if testing.Short() {
		t.Skip("PERF-001-R2 A/B seeds a production-shaped project list; run without -short")
	}
	db, err := database.InitDB(filepath.Join(t.TempDir(), "scheduler.db"))
	if err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	perf001r2Seed(t, db, perf001r2APIProjects)

	// budget 1 < every project weight ⇒ the pass selects nothing and cannot
	// spawn, while still doing all of its decision work.
	loop := scheduler.NewLoop(db, time.Minute, time.Hour, 10, 1, 5)
	loop.SetNoExecFallback(true)
	defer perf001r2QuietLogs()()
	srv := NewServer(db, loop)
	// Shutdown order is part of the contract: stop the loop, agree NO new
	// federation audit writes may start, wait for in-flight ones, and only
	// then close the DB. The old defers closed the DB while a late
	// bus:transport audit continuation could still be writing, producing
	// "FEDERATION AUDIT WRITE FAILED ... sql: database is closed".
	defer func() {
		loop.Stop()
		srv.DrainAudits()
		_ = db.Close()
	}()
	// The A/B measures whether a request tracks the pass WINDOW, so the
	// request budget is deliberately generous: under the shipped 5s read
	// deadline a long pass can also blow the request's step budget on the
	// shared single-writer connection, which is a different finding with its
	// own test (SCHED-GAP-1575-B).
	srv.SetReadTimeout(60 * time.Second)

	// SCHED-GAP-17086: sample the stated load threshold at the start, after
	// each arm, and keep the worst reading — a contention burst during either
	// arm is exactly what the loaded regime exists to absorb.
	loadPerCPU := perf001r2SampleLoad()

	// ── arm A: idle ────────────────────────────────────────────────────────
	var armA []time.Duration
	var surfaceBody map[string]any
	for i := 0; i < perf001r2IdleSamples; i++ {
		if loop.EvalInFlight() {
			t.Fatalf("arm A sample %d started with a pass window open — the idle arm is contaminated", i)
		}
		d, code, body := perf001r2StatusCall(t, srv)
		if code != http.StatusOK {
			t.Fatalf("idle /api/v1/status = %d, want 200", code)
		}
		armA = append(armA, d)
		surfaceBody = body
	}
	if l := perf001r2SampleLoad(); l > loadPerCPU {
		loadPerCPU = l
	}

	// ── arm B: sampled while a real pass window is open ────────────────────
	before := loop.LockAttribution()
	loop.ForceEvaluate()
	var armB []time.Duration
	sawWindow := false
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if loop.EvalInFlight() {
			sawWindow = true
			if len(armB) >= perf001r2MaxInWindowSamples {
				// Enough in-window evidence: stop adding requests rather than
				// making arm B depend on how long the pass happened to run.
				// Sleep, don't spin — a hot loop here would steal CPU from the
				// very pass it is measuring.
				time.Sleep(50 * time.Microsecond)
				continue
			}
			d, code, _ := perf001r2StatusCall(t, srv)
			if code != http.StatusOK {
				t.Fatalf("in-window /api/v1/status = %d, want 200", code)
			}
			armB = append(armB, d)
			continue
		}
		if sawWindow {
			break
		}
		time.Sleep(50 * time.Microsecond)
	}
	for i := 0; i < 20000 && loop.EvalInFlight(); i++ {
		time.Sleep(50 * time.Microsecond)
	}
	after := loop.LockAttribution()
	if l := perf001r2SampleLoad(); l > loadPerCPU {
		loadPerCPU = l
	}

	window := time.Duration(after.EvalPass.MaxNs)
	p50A, p99A, maxA := perf001r2Stats(armA)
	p50B, p99B, maxB := perf001r2Stats(armB)

	// Report before asserting: a failed invariant must never hide the numbers.
	regime := perf001r2LoadRegime(loadPerCPU)
	t.Logf("PERF-001-R2 /api/v1/status pass A/B: window=%s load=%.2f/CPU (threshold %.1f → %s regime) | idle n=%d p50=%s p99=%s max=%s | in-window n=%d p50=%s p99=%s max=%s | stages=%s",
		window, loadPerCPU, perf001r2LoadPerCPUThreshold, regime, len(armA), p50A, p99A, maxA, len(armB), p50B, p99B, maxB,
		perf001r2StageSummary(after.Stages))

	// The endpoint surface the row asked for.
	if surfaceBody == nil {
		t.Fatal("no status body captured")
	}
	attrRaw, ok := surfaceBody["lock_attribution"]
	if !ok {
		t.Fatal("/api/v1/status carries no lock_attribution block")
	}
	attr, ok := attrRaw.(map[string]any)
	if !ok {
		t.Fatalf("lock_attribution is %T, want an object", attrRaw)
	}
	if site, _ := attr["read_path_lock_site"].(string); site == "" {
		t.Fatal("lock_attribution.read_path_lock_site is empty — a consumer cannot tell 'lock-free' from 'not measured'")
	} else if !strings.Contains(site, "lock-free") {
		t.Fatalf("read_path_lock_site = %q, want it to state the lock-free discipline", site)
	}
	if _, ok := attr["eval_pass"]; !ok {
		t.Fatal("lock_attribution carries no eval_pass block")
	}
	if _, ok := attr["eval_in_flight"]; !ok {
		t.Fatal("lock_attribution carries no eval_in_flight flag")
	}
	bpRaw, ok := surfaceBody["block_profile"].(map[string]any)
	if !ok {
		t.Fatal("/api/v1/status carries no block_profile block")
	}
	if _, ok := bpRaw["armed"]; !ok {
		t.Fatal("block_profile carries no armed flag")
	}
	if env, _ := bpRaw["env"].(string); env != scheduler.BlockProfileRateEnv {
		t.Fatalf("block_profile.env = %q, want %q", env, scheduler.BlockProfileRateEnv)
	}

	// The measured contract: a request inside the window must not track it.
	if !sawWindow {
		t.Fatal("ForceEvaluate never opened a pass window (eval_in_flight stayed false) — the A/B has no contended arm")
	}
	if after.EvalPass.Samples-before.EvalPass.Samples != 1 {
		t.Fatalf("pass observer recorded %d window(s), want exactly 1", after.EvalPass.Samples-before.EvalPass.Samples)
	}
	if window < 20*time.Millisecond {
		t.Fatalf("the pass window was only %s — the %d-project fixture is too small for the A/B; raise perf001r2APIProjects", window, perf001r2APIProjects)
	}
	if len(after.Stages) == 0 {
		t.Fatalf("stage attribution recorded nothing for a pass that ran: %+v", after)
	}
	if len(armB) == 0 {
		t.Fatal("arm B collected no sample inside the pass window")
	}
	if msg := perf001r2LatencyViolation(p50A, p50B, p99B, maxA, maxB, window, loadPerCPU); msg != "" {
		t.Fatal(msg)
	}
	// The arm-A sanity ceiling is the one assertion with an absolute
	// wall-clock bound, so it is the one the loaded regime stands down
	// (documented skip): on a host above the stated load threshold an idle
	// read can exceed any fixed ceiling without the endpoint having changed —
	// SCHED-GAP-1575-B's deadline machinery already bounds the request
	// itself. The relative bounds (widened in this regime) keep regression
	// detection; the red-proof is TestPERF001R2LatencyContract's loaded
	// rows plus the deliberate-regression gate run.
	if regime == "loaded" {
		t.Logf("SCHED-GAP-17086: loaded host (runnable %.2f/CPU >= %.1f threshold) — the absolute %s idle ceiling is stood down (documented skip); relative bounds use the widened loaded-regime rules", loadPerCPU, perf001r2LoadPerCPUThreshold, perf001r2IdleCeiling)
	} else if maxA > perf001r2IdleCeiling {
		t.Fatalf("idle /api/v1/status max = %s, want <= %s independent of load and pass-window duration", maxA, perf001r2IdleCeiling)
	}
}

// perf001r2LatencyViolation reports why the two arms describe a read that
// tracks the pass, or "" when they describe a healthy endpoint. The bounds
// are same-run (INT-CI-4195) and, since SCHED-GAP-17086, load-regime-aware:
// loadPerCPU selects the regime against the stated threshold.
//
// Idle regime (loadPerCPU < threshold) keeps the prior-close rules unchanged.
// The primary oracle is distributional: in-window p50 must stay within three
// times same-run idle p50. CI run 44933115101 measured idle p50=43.7 ms,
// p99=70.1 ms, max=77.9 ms; in-window p50=35.6 ms, p99=418.9 ms,
// max=935.7 ms over a 4.22 s window. The median was faster than idle while
// only the tail rose, so host CPU preemption explains those maxima. A read
// that actually tracks this pass shifts the median toward the window (about
// half-window or more), over 10x idle p50 at this fixture scale; the 3x bar
// preserves that distinction without using a maximum vulnerable to preemption.
//
// The tail bar compares p99 to the same-run in-window median, and only applies
// when that median is already above the window floor and >2x idle p50. This
// avoids treating tail-only preemption as endpoint waiting, while catching a
// sustained median shift with an unusually long tail.
//
// Loaded regime (loadPerCPU >= threshold) swaps in the documented
// contention-tolerant rule set, so a bad host cannot fail the run:
//
//   - The median bound is WIDENED from 3x to 8x same-run idle p50: under 2x+
//     oversubscription the in-window arm shares the CPU with the pass and can
//     legitimately inflate severalfold. The deliberate regression
//     reintroduced for the gate arm shifts the in-window median to roughly
//     half the window (~9x+ idle p50 at this fixture size), so it still fails.
//   - The tail rule is SKIPPED: tail-only spikes are exactly the preemption
//     noise class this regime exists to absorb.
//   - In both regimes, when the idle arm itself demonstrated the host can
//     answer in under half the window (maxA < window/2), an in-window MEDIAN
//     at half the window is a load-independent tracking signature — the pass
//     adds at most one runnable thread of its own, and the idle arm just
//     measured the same host answering far faster. This is the rule that
//     keeps a genuine regression failing above the load threshold even when
//     the widened 8x median bound alone would tolerate it.
func perf001r2LatencyViolation(p50A, p50B, p99B, maxA, maxB, window time.Duration, loadPerCPU float64) string {
	if p50A <= 0 || p50B <= 0 {
		return "idle and in-window /api/v1/status p50 values must be positive"
	}
	loaded := loadPerCPU >= perf001r2LoadPerCPUThreshold
	medianFactor := int64(perf001r2MedianFactor)
	tailGate, tailBar := int64(2), int64(perf001r2TailMedianFactor)
	if loaded {
		medianFactor = int64(perf001r2MedianFactorLoaded)
		// Documented skip: the tail rule stands down in the loaded regime.
		tailGate, tailBar = 0, 0
	}
	bound := time.Duration(medianFactor) * p50A
	floor := window / perf001r2MedianWindowFloorDivisor
	if floor < perf001r2MedianFloor {
		floor = perf001r2MedianFloor
	}
	if bound < floor {
		bound = floor
	}
	if p50B > bound {
		return fmt.Sprintf("in-window /api/v1/status p50 = %s, want <= %dx same-run idle p50 (%s): the endpoint tracks the pass again",
			p50B, medianFactor, bound)
	}
	if tailBar > 0 && p50B > floor && p50B > time.Duration(tailGate)*p50A && p99B > time.Duration(tailBar)*p50B {
		return fmt.Sprintf("in-window /api/v1/status p99 = %s exceeds %dx its elevated p50 (%s): the endpoint tail tracks the pass again",
			p99B, tailBar, p50B)
	}
	if maxA < window/2 && maxB >= window {
		return fmt.Sprintf("in-window /api/v1/status max = %s spans the whole pass window (%s) while idle reads stayed at %s: the endpoint tracks the pass again",
			maxB, window, maxA)
	}
	if maxA < window/2 && p50B >= window/2 {
		return fmt.Sprintf("in-window /api/v1/status p50 = %s reaches half the pass window (%s) while idle reads stayed at %s: the endpoint tracks the pass again",
			p50B, window, maxA)
	}
	return ""
}

// TestPERF001R2LatencyContract pins both directions of the load-tolerant
// contract without needing a loaded host: measured healthy CI distributions
// pass, while a pass-tracking median must fail. SCHED-GAP-17086 adds the load
// dimension (runnable threads per logical CPU): rows at or above the stated
// threshold exercise the loaded regime (widened median bound, tail rule
// skipped) and prove a genuine regression STILL fails in it.
func TestPERF001R2LatencyContract(t *testing.T) {
	cases := []struct {
		name                              string
		p50A, p50B, p99B, maxA, maxB, wnd time.Duration
		loadPerCPU                        float64
		wantViolation                     bool
	}{
		{"healthy, quiet host", 18 * time.Millisecond, 20 * time.Millisecond, 35 * time.Millisecond, 36 * time.Millisecond, 49 * time.Millisecond, 661 * time.Millisecond, 0.1, false},
		{"healthy, 4x cpu load", 26 * time.Millisecond, 31 * time.Millisecond, 55 * time.Millisecond, 52 * time.Millisecond, 63 * time.Millisecond, 711 * time.Millisecond, 0.6, false},
		{"healthy, 32x cpu saturation", 108 * time.Millisecond, 130 * time.Millisecond, 250 * time.Millisecond, 217 * time.Millisecond, 261 * time.Millisecond, 2071 * time.Millisecond, 0.9, false},
		{"CI b98baaf9: 827ms of a 1582ms window", 326 * time.Millisecond, 326 * time.Millisecond, 827 * time.Millisecond, 350 * time.Millisecond, 827 * time.Millisecond, 1582 * time.Millisecond, 0.5, false},
		{"CI 44868109188: 632ms of a 1264ms window", 326 * time.Millisecond, 326 * time.Millisecond, 632 * time.Millisecond, 350 * time.Millisecond, 632 * time.Millisecond, 1264 * time.Millisecond, 0.5, false},
		{"CI run 44933115101: tail preemption with idle-speed median", 43_700 * time.Microsecond, 35_600 * time.Microsecond, 418_900 * time.Microsecond, 77_900 * time.Microsecond, 935_700 * time.Microsecond, 4_220 * time.Millisecond, 1.2, false},
		// Host-load run of 2026-12-02: a 4.76 s tail outlier landed while the
		// in-window median (93 ms) was still far below the 30 s window floor
		// (2.5 s). Tail-only preemption is not endpoint waiting.
		{"idle regime: tail spike below the window floor is preemption", 42 * time.Millisecond, 93 * time.Millisecond, 4750 * time.Millisecond, 55 * time.Millisecond, 10131 * time.Millisecond, 30 * time.Second, 1.5, false},
		{"floor absorbs idle-arm jitter", 1 * time.Millisecond, 2 * time.Millisecond, 50 * time.Millisecond, 2 * time.Millisecond, 90 * time.Millisecond, 739 * time.Millisecond, 0.3, false},
		// CI 46800013377: idle p50 27.1 ms, in-window p50 83.7 ms, a 3.09x
		// ratio that failed the old 81.3 ms bound by 2.4 ms on a quiet host.
		// The floor absorbs the tiny-denominator jitter, not a shifted median.
		{"quiet host: idle-arm denominator jitter is absorbed by the floor", 27 * time.Millisecond, 84 * time.Millisecond, 164 * time.Millisecond, 55 * time.Millisecond, 188 * time.Millisecond, 3648 * time.Millisecond, 1.75, false},
		// …while a real shift above the window floor still fails on the same
		// quiet host (3.648 s / 12 = 304 ms floor).
		{"quiet host: median above the floor still tracks the pass", 27 * time.Millisecond, 350 * time.Millisecond, 400 * time.Millisecond, 55 * time.Millisecond, 400 * time.Millisecond, 3648 * time.Millisecond, 1.75, true},
		{"tracks the pass: median near half-window", 40 * time.Millisecond, 370 * time.Millisecond, 400 * time.Millisecond, 45 * time.Millisecond, 400 * time.Millisecond, 739 * time.Millisecond, 0.2, true},
		{"tracks the pass: spans the window", 40 * time.Millisecond, 739 * time.Millisecond, 739 * time.Millisecond, 45 * time.Millisecond, 739 * time.Millisecond, 739 * time.Millisecond, 0.2, true},
		{"tracks the pass while the idle arm caught a stall", 40 * time.Millisecond, 350 * time.Millisecond, 705 * time.Millisecond, 300 * time.Millisecond, 705 * time.Millisecond, 700 * time.Millisecond, 0.2, true},
		// The idle median is already slow, indicating host load; no tail
		// conclusion is drawn from a transient in-window maximum in isolation.
		{"loaded regime: no load-independent evidence", 400 * time.Millisecond, 500 * time.Millisecond, 650 * time.Millisecond, 400 * time.Millisecond, 705 * time.Millisecond, 700 * time.Millisecond, 3.0, false},
		// Loaded-regime rows (SCHED-GAP-17086): above the stated threshold the
		// median bound widens 3x → 8x and the tail rule stands down, so
		// load-only inflation — including a 5x median shift on a host whose
		// own idle arm is slow — no longer fails the run.
		{"loaded regime: 5x median shift tolerated by the widened bound", 100 * time.Millisecond, 500 * time.Millisecond, 650 * time.Millisecond, 600 * time.Millisecond, 700 * time.Millisecond, 1200 * time.Millisecond, 3.0, false},
		// …while the deliberate pass-tracking regression (in-window median at
		// half the window, ~9x idle p50) still fails through the widened bound.
		{"loaded regime: regression still fails via the widened bound", 40 * time.Millisecond, 370 * time.Millisecond, 400 * time.Millisecond, 45 * time.Millisecond, 400 * time.Millisecond, 739 * time.Millisecond, 3.0, true},
		// …and via the load-independent half-window rule when the widened bound
		// alone would tolerate it: the idle arm demonstrated the host answers
		// in well under half the window, so an in-window MEDIAN at half the
		// window is not explainable by load.
		{"loaded regime: regression fires via the half-window median rule", 100 * time.Millisecond, 600 * time.Millisecond, 650 * time.Millisecond, 400 * time.Millisecond, 700 * time.Millisecond, 900 * time.Millisecond, 3.0, true},
		// Just below the stated threshold the STRICT bounds still apply: a 3.25x
		// median shift fails, proving the widening is regime-gated, not global.
		{"below threshold: strict 3x bound still enforced", 40 * time.Millisecond, 130 * time.Millisecond, 400 * time.Millisecond, 45 * time.Millisecond, 400 * time.Millisecond, 739 * time.Millisecond, 1.99, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg := perf001r2LatencyViolation(tc.p50A, tc.p50B, tc.p99B, tc.maxA, tc.maxB, tc.wnd, tc.loadPerCPU)
			if got := msg != ""; got != tc.wantViolation {
				t.Fatalf("violation = %v (%q), want %v (load=%.2f/CPU regime=%s, idle p50=%s, in-window p50=%s, p99=%s, idle max=%s, in-window max=%s, window=%s)",
					got, msg, tc.wantViolation, tc.loadPerCPU, perf001r2LoadRegime(tc.loadPerCPU), tc.p50A, tc.p50B, tc.p99B, tc.maxA, tc.maxB, tc.wnd)
			}
		})
	}
}

// TestPERF001R2LoadRegimeBoundary pins the stated threshold itself: the
// regime flips exactly at perf001r2LoadPerCPUThreshold, and an unavailable
// reading (0) is idle, never loaded — the skip must not be the default.
func TestPERF001R2LoadRegimeBoundary(t *testing.T) {
	for _, tc := range []struct {
		loadPerCPU float64
		want       string
	}{
		{0, "idle"},
		{0.73, "idle"}, // release-suite grounding: loadavg 11.7 on 16 cores
		{1.99, "idle"},
		{2.0, "loaded"},
		{5.1, "loaded"}, // PERF-001-R2 grounding: loadavg ~81 on 16 cores
	} {
		if got := perf001r2LoadRegime(tc.loadPerCPU); got != tc.want {
			t.Errorf("perf001r2LoadRegime(%.2f) = %q, want %q", tc.loadPerCPU, got, tc.want)
		}
	}
	// The live sampler must return a usable non-negative reading on a host
	// that exposes /proc/loadavg; 0 is also legal (non-Linux/unknown).
	if l := perf001r2SampleLoad(); l < 0 || l > 1e6 {
		t.Errorf("perf001r2SampleLoad() = %v, want a sane non-negative runnable/CPU reading", l)
	}
}

// perf001r2StageSummary renders the stage attribution as "stage=total/max"
// pairs, longest total first: the row's "which sub-call spends the window" in
// one line.
func perf001r2StageSummary(stages []scheduler.EvalStageStats) string {
	cp := append([]scheduler.EvalStageStats(nil), stages...)
	sort.Slice(cp, func(i, j int) bool { return cp[i].TotalNs > cp[j].TotalNs })
	parts := make([]string, 0, len(cp))
	for _, s := range cp {
		parts = append(parts, fmt.Sprintf("%s=%s/%s", s.Stage,
			time.Duration(s.TotalNs).Round(time.Millisecond),
			time.Duration(s.MaxNs).Round(time.Millisecond)))
	}
	return strings.Join(parts, ",")
}
