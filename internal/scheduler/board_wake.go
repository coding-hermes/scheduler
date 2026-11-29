package scheduler

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coding-hermes/scheduler/internal/clock"
)

// Board-driven wake (ADV-R07, Option C).
//
// Problem: the eval loop is event-driven (slot-freed debounce + the GAP-042
// stall watchdog). A project whose board GAINS dispatchable work while the
// fleet is idle waits for the next cooldown expiry to be considered — the
// board write itself never reaches the scheduler. Observed
// implementation→board flip lag is 10–55 min (median 4.4, A4 catalog), so
// freshly-filed work routinely sits past its eligibility.
//
// Fix (Option C — wake + ordering, never veto): a watcher polls the board
// files (tasks.jsonl/tasks.md mtime) of ENABLED projects. A detected write
// arms a per-project wake that fires ~one debounce later (bounded: the
// debounce is never extended by later writes, so a wake lands at most
// debounce+poll after the FIRST observed change), reads the board through
// the R06 git-verified freshness reader, emits a board_wake event carrying
// row id + freshness verdict, and calls ForceEvaluate (loop.go). The
// freshness-checked pending count (CountPending, board_awareness.go) feeds
// the EXISTING pendingBoostUrgencyFor tier — ordering only.
//
// THE LAW (G1/G7): wall-clock cooldown remains the SOLE admission
// authority. Nothing here can veto, skip, or delay a spawn:
//   - the watcher only ADDS evaluation triggers; evaluate() and the packer
//     cooldown gates are untouched;
//   - every watcher/reader error fails OPEN — a board-list failure logs
//     and keeps the clock cadence; an unreadable board in the freshness
//     filter keeps the raw pending count (freshnessCheckedPending);
//   - SCHED-GAP-1764 wake coalescing is the one thing that can drop a
//     trigger, and its scope is the watcher's own: a lane whose last
//     CONCLUDED tick was dry_run/no_changes is not woken for its coalesce
//     window (default 1x cooldown_s). No spawn is vetoed — the clock cadence
//     and every admission gate are untouched — and each skipped wake emits
//     a WAKE-COALESCE line (see board_wake_coalesce.go);
//   - any future admission gate must live in SlotPool.spawn (slot_pool.go)
//     with a declared override (G7 ruling) — see AGENTS.md.
//
// The watcher watches itself: a separate heartbeat-watchdog goroutine
// (GAP-042 applied to this seam) emits a HIGH board_wake event when the
// poll loop stops beating. Severity is calibrated per the SCHED-GAP-061
// lesson: a dead poller is a genuine fault (not an expected idle-fleet
// recurrence), so onset is HIGH, re-emitted at most once per 30 min while
// the stall persists — the same throttle shape as checkEvalStall. A
// stalled watcher degrades the fleet to today's clock cadence; it can
// never make scheduling worse than absent.

const (
	// boardWakePollInterval is the mtime poll cadence. Polling (not
	// inotify) is deliberate: zero new dependencies, robust across
	// network filesystems, and the debounce dominates the latency
	// anyway. ~134 enabled projects stat every minute is trivial.
	boardWakePollInterval = 60 * time.Second

	// boardWakeDebounce is how long after a first-observed board change
	// the wake waits before forcing evaluation. Bounded by the observed
	// 4.4-min median implementation→board flip lag (A4): inside the
	// window a mid-flip board and its follow-up edits coalesce into one
	// wake. LATER writes never extend an armed wake.
	boardWakeDebounce = 5 * time.Minute

	// boardWakeHeartbeatTick is the watchdog's check cadence.
	boardWakeHeartbeatTick = 60 * time.Second

	// boardWakeStallFactor: the poll loop is stalled when the last beat
	// is older than factor×poll (5 missed polls = 5 min at defaults).
	boardWakeStallFactor = 5

	// boardWakeReEmitGap throttles stall-event re-emission while a stall
	// persists — mirrors evalStallReEmitGap (SCHED-GAP-061 shape).
	boardWakeReEmitGap = 30 * time.Minute
)

// boardWakeTarget is one enabled project with an existing board file.
type boardWakeTarget struct {
	project   string
	workdir   string
	boardPath string
}

// BoardWakeWatcher watches enabled projects' board files and forces a
// re-evaluation shortly after a board write. Construct with
// NewBoardWakeWatcher, optionally tune with SetIntervals (tests), then
// Start. Stop is idempotent and waits for both goroutines.
type BoardWakeWatcher struct {
	// clk is this component's time seam (SCHED-GAP-169). The zero value
	// reads as the wall clock; NewLoop propagates its own clock here so a
	// test that installs a simulator clock drives the whole component tree,
	// not just evaluate().
	clk       clockSeam
	db        *sql.DB
	events    *EventLogger
	forceEval func()
	// onWake (SCHED-GAP-157) is invoked once per FIRED wake, before
	// forceEval: it stamps the board_wake nudge source on the owning loop
	// so the ticks this wake's evaluation admits record how they came to
	// exist. Wired from the package-level boardWakeNudgeSource hook (set by
	// NewLoop) because the production wiring site for the watcher itself
	// lives in cmd/schedulerd. Nil-safe (never set = nothing to stamp).
	onWake func()

	// Intervals — set before Start (the `go` statement publishes them;
	// never mutated afterwards).
	poll       time.Duration
	debounce   time.Duration
	heartbeat  time.Duration
	freshnessO FreshnessOptions // zero value = time.Now read clock (production)

	// listBoards is the enabled-projects board enumeration. A field so
	// fault-injection tests can replace it (AC2); production uses
	// listBoardsFromDB.
	listBoards func(context.Context) (map[string]boardWakeTarget, error)

	// lastTick reads the lane's last concluded tick for the SCHED-GAP-1764
	// coalesce predicate. A field so fault-injection tests can replace it
	// (same seam shape as listBoards); production is boardWakeLastTickFromDB.
	lastTick func(context.Context, *sql.DB, string) (boardWakeLastTick, error)

	// coalesce holds the per-lane wake-coalescing state (SCHED-GAP-1764):
	// a lane whose last concluded tick was dry_run/no_changes has its
	// board-wake-triggered re-ticks suppressed for a window. In-memory by
	// design — see board_wake_coalesce.go.
	coalesce boardWakeCoalescer

	mu           sync.Mutex
	baselined    bool                 // first successful enumeration recorded
	mtimes       map[string]time.Time // project → last-seen board mtime (zero = no board)
	pendingWake  map[string]time.Time // project → first-observed change instant (armed)
	lastBeat     time.Time            // poll-loop heartbeat (watchdog observable)
	lastStallEvt time.Time            // last stall-event emit (throttle)
	stopCh       chan struct{}
	wg           sync.WaitGroup
}

// NewBoardWakeWatcher creates the watcher. forceEvaluate is called once
// per fired wake (production wiring passes Loop.ForceEvaluate; the loop's
// own GAP-101 choke point makes it a no-op while the daemon is paused).
func NewBoardWakeWatcher(db *sql.DB, forceEvaluate func()) *BoardWakeWatcher {
	w := &BoardWakeWatcher{
		db:          db,
		events:      NewEventLogger(db),
		forceEval:   forceEvaluate,
		poll:        boardWakePollInterval,
		debounce:    boardWakeDebounce,
		heartbeat:   boardWakeHeartbeatTick,
		mtimes:      make(map[string]time.Time),
		pendingWake: make(map[string]time.Time),
	}
	w.listBoards = w.listBoardsFromDB
	w.lastTick = boardWakeLastTickFromDB
	// SCHED-GAP-157: consume the package-level nudge-source hook installed
	// by NewLoop — one fired wake stamps board_wake on the owning loop
	// before its forced evaluation runs.
	if fn, ok := boardWakeNudgeSource.Load().(func()); ok {
		w.onWake = fn
	}
	return w
}

// SetWakeListener wires the SCHED-GAP-157 nudge-source stamp applied once per
// FIRED wake. Production wiring comes from the package-level
// boardWakeNudgeSource hook (installed by NewLoop, same process-wide pattern
// as the gateway-health gate's client/events wiring); this setter remains for
// tests that need to override it per-watcher. Must be set before Start.
func (w *BoardWakeWatcher) SetWakeListener(onWake func()) {
	w.onWake = onWake
}

// SetIntervals overrides the poll/debounce/heartbeat cadences. Must be
// called before Start (test seam for fast, deterministic cycles).
func (w *BoardWakeWatcher) SetIntervals(poll, debounce, heartbeat time.Duration) {
	w.poll = poll
	w.debounce = debounce
	w.heartbeat = heartbeat
}

// listBoardsFromDB enumerates enabled projects that currently have a
// board file. Projects without boards are simply absent — absence is an
// ordinary condition, never an error (fail-open).
func (w *BoardWakeWatcher) listBoardsFromDB(ctx context.Context) (map[string]boardWakeTarget, error) {
	// SCHED-GAP-1695 WAKE LAW: board_wake is a TASK-MODE privilege. A
	// cooldown-mode lane — every role-suffix satellite, every parented
	// ownerless lane — is gated by its COOLDOWN ALONE and must never be a
	// board_wake target. The gate lives HERE, at target enumeration, so a
	// cooldown satellite can never be armed, woken, or stamped board_wake
	// (the earlier shape filtered too late and let 580 cooldown ticks through
	// in 7d). Resolved mode = project override → namespace default → cooldown.
	rows, err := w.db.QueryContext(ctx,
		`SELECT p.name, COALESCE(p.workdir, '')
		   FROM projects p
		   LEFT JOIN namespaces ns ON ns.id = p.namespace_id
		  WHERE p.enabled = 1
		    AND COALESCE(NULLIF(p.admission_mode, ''), ns.admission_mode, 'cooldown') = 'tasks'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	targets := make(map[string]boardWakeTarget)
	for rows.Next() {
		var name, workdir string
		if err := rows.Scan(&name, &workdir); err != nil {
			continue // malformed row — never fatal (fail-open)
		}
		if boardPath, ok := findBoardFile(workdir); ok {
			targets[name] = boardWakeTarget{project: name, workdir: workdir, boardPath: boardPath}
		}
	}
	return targets, rows.Err()
}

// Start launches the poll loop and the heartbeat watchdog. The initial
// baseline scan records current mtimes WITHOUT waking, so a watcher
// restart never fires a wake for pre-existing board state. Idempotent.
func (w *BoardWakeWatcher) Start() {
	w.mu.Lock()
	if w.stopCh != nil {
		w.mu.Unlock()
		return
	}
	w.stopCh = make(chan struct{})
	w.lastBeat = w.clock().Now()
	w.mu.Unlock()

	// Baseline: record what exists now; changes are only wakes from
	// here on. A baseline failure is logged and left un-baselined — the
	// FIRST successful poll then becomes the baseline (no wake), so a
	// transient DB hiccup at startup never fires a mass wake.
	if targets, err := w.listBoards(context.Background()); err != nil {
		log.Printf("BOARD-WAKE: baseline scan failed (fail-open, first successful poll re-baselines): %v", err)
	} else {
		w.recordMtimes(targets)
	}

	// Capture the channel for the goroutines: they must never re-read
	// the field (Stop nils it after they exit — a dynamic read could
	// select on nil and hang forever).
	stopCh := w.stopCh
	w.wg.Add(2)
	go w.run(stopCh)
	go w.runWatchdog(stopCh)
}

// recordMtimes stores the current mtime of every target's board without
// arming any wake (the baseline path).
func (w *BoardWakeWatcher) recordMtimes(targets map[string]boardWakeTarget) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for name, t := range targets {
		w.mtimes[name] = statMtime(t.boardPath)
	}
	w.baselined = true
}

// Stop terminates both goroutines and waits. Idempotent. The channel is
// closed once; the field is cleared only AFTER wg.Wait confirms both
// goroutines have exited, so no select can ever observe a nil channel.
func (w *BoardWakeWatcher) Stop() {
	w.mu.Lock()
	stopCh := w.stopCh
	if stopCh == nil {
		w.mu.Unlock()
		return
	}
	w.stopCh = nil
	close(stopCh)
	w.mu.Unlock()
	w.wg.Wait()
}

// run is the poll loop: every poll tick, scan board mtimes, arm wakes on
// changes, fire wakes whose debounce has elapsed, and beat the heartbeat.
func (w *BoardWakeWatcher) run(stopCh <-chan struct{}) {
	defer w.wg.Done()
	ticker := w.clock().NewTicker(w.poll)
	defer ticker.Stop()
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			w.pollOnce(w.clock().Now())
		}
	}
}

// pollOnce is one poll cycle at instant now (parameterized so tests drive
// the debounce arithmetic deterministically). Fail-open contract: a board
// enumeration failure logs and beats — it can never panic, block, or
// synthesize a wake.
func (w *BoardWakeWatcher) pollOnce(now time.Time) {
	targets, err := w.listBoards(context.Background())
	w.mu.Lock()
	if err != nil {
		// Fail-open (AC2): no wake, no crash, cadence unchanged. The
		// poll loop itself is alive — beat so the watchdog stays quiet.
		log.Printf("BOARD-WAKE: board enumeration failed (fail-open, no wake): %v", err)
		w.lastBeat = now
		w.mu.Unlock()
		return
	}
	if !w.baselined {
		// Startup baseline failed (fail-open) — THIS successful
		// enumeration is the baseline; changes are wakes from here on.
		for name, t := range targets {
			w.mtimes[name] = statMtime(t.boardPath)
		}
		w.baselined = true
		w.lastBeat = now
		w.mu.Unlock()
		return
	}
	for name, t := range targets {
		mtime := statMtime(t.boardPath)
		prev, had := w.mtimes[name]
		w.mtimes[name] = mtime
		if mtime.IsZero() {
			continue // board gone since last poll — a removal adds no work
		}
		if had && mtime.Equal(prev) {
			continue // unchanged
		}
		// !had: a board file that appeared since the baseline — a new
		// board is itself a write (freshly-filed work).
		if _, armed := w.pendingWake[name]; !armed {
			// SCHED-GAP-1727: a board write only wakes a parked
			// tasks-admission foreman when the board actually carries
			// open actionable work. A deferred-only board change (BT-076)
			// records its mtime but arms NOTHING — the row is visible
			// board state, not work. The predicate is the ONE shared
			// open-work scanner (builderBoardHasWork → boardOpenRows:
			// fixture + deferred exclusion) — no second parser. Fail-open:
			// an unreadable board keeps today's wake behavior (never hide
			// real work behind a read failure).
			if !builderBoardHasWork(t.workdir) {
				log.Printf("BOARD-WAKE: %s board changed but holds no actionable work (deferred/fixture-only) — no wake", name)
				continue
			}
			w.pendingWake[name] = now
			log.Printf("BOARD-WAKE: %s board changed — wake armed (debounce %v)", name, w.debounce)
		}
		// Already armed: a later write inside the window must NOT
		// extend the debounce (bounded wake law).
	}
	fire := make([]string, 0, len(w.pendingWake))
	for name, changedAt := range w.pendingWake {
		if now.Sub(changedAt) >= w.debounce {
			delete(w.pendingWake, name)
			fire = append(fire, name)
		}
	}
	w.lastBeat = now
	w.mu.Unlock()

	for _, name := range fire {
		if t, ok := targets[name]; ok {
			w.wake(t)
		}
	}
}

// wake handles one fired debounce: read the board through the R06
// git-verified freshness reader, emit the board_wake event (row id +
// freshness verdict per row — the AC3 contract), and force evaluation when
// workable rows exist. An unreadable board fails open and still evaluates;
// a readable board with no workable rows does not trigger evaluation.
func (w *BoardWakeWatcher) wake(t boardWakeTarget) {
	opts := w.freshnessO
	rep := ReadBoardFreshness(t.workdir, t.boardPath, opts)
	rows := make([]map[string]string, 0, len(rep.Rows))
	for _, v := range rep.Rows {
		rows = append(rows, map[string]string{"row_id": v.ID, "verdict": string(v.Status)})
	}
	w.events.Emit(context.Background(), SeverityInfo, "board_wake",
		fmt.Sprintf("board write on %s", t.project),
		map[string]any{
			"project":         t.project,
			"board":           t.boardPath,
			"work_to_spawn":   rep.WorkToSpawn,
			"verifiably_idle": rep.VerifiablyIdle,
			"can_verify":      rep.CanVerify,
			"total_rows":      rep.TotalRows,
			"malformed_lines": rep.MalformedLines,
			"rows":            rows,
		})
	workable, ok := boardWorkableRows(t.workdir)
	if ok && workable == 0 {
		log.Printf("BOARD-WAKE: %s no-op — board has no workable rows", t.project)
		return
	}
	// SCHED-GAP-1764 wake coalescing: a lane that just concluded it has
	// nothing to do (outcome=dry_run, error=no_changes) is not re-ticked by
	// a board write for its coalesce window (default 1x cooldown_s). This
	// drops the watcher's OWN trigger only — never a spawn: the clock
	// cadence and every admission gate are untouched, and the read is
	// fail-open. Manual/API triggers do not pass through here at all.
	if skip, suppressed := w.coalesceSkip(t.project); suppressed {
		line := skip.line(t.project)
		log.Print(line)
		w.events.Emit(context.Background(), SeverityInfo, boardWakeCoalesceComponent, line,
			map[string]any{
				"project":           t.project,
				"last_dry_run_tick": skip.LastTickID,
				"window_s":          skip.Window.Round(time.Second).Seconds(),
				"remaining_s":       skip.Remaining.Round(time.Second).Seconds(),
			})
		return
	}
	log.Printf("BOARD-WAKE: %s wake — forced re-evaluation (work_to_spawn=%t, rows=%d, can_verify=%t)",
		t.project, rep.WorkToSpawn, rep.TotalRows, rep.CanVerify)
	// SCHED-GAP-157: stamp the board_wake nudge source BEFORE forcing the
	// evaluation, so every tick this wake's pass admits records board_wake.
	// SCHED-GAP-1666 (b): the target lane rides the hook call, so the
	// wrapper can apply the ONE shared admission predicate to THIS lane —
	// the process-wide stamp alone is lane-agnostic.
	if w.onWake != nil {
		setBoardWakeFiredTarget(t.project)
		w.onWake()
		// SCHED-GAP-17007 M1: the fired target deliberately survives the
		// hook call. The wake's forced evaluation runs on the loop and its
		// admission gate consults the pending target to stand the cheap
		// skip down for THIS lane; the record therefore lives exactly as
		// long as the board_wake stamp it accompanies — consumed by
		// Loop.clearNudgeSource at the pool, cleared at boot, and
		// overwritten by the next fired wake.
	}
	if w.forceEval != nil {
		w.forceEval()
	}
}

// boardWakeNoReadyRowsReason is the wake-admission refusal reason string
// (SCHED-GAP-17039). It names the refusal in the wake_skipped event details so
// the audit trail answers "why did my 2am wake not run" with the board's
// dispatchability verdict, not a generic skip.
const boardWakeNoReadyRowsReason = "board has no ready rows"

// boardWakeRefusesEmptyBoard is the wake family's ready-row/dispatchability
// pre-check (SCHED-GAP-17039): it reports whether a wake aimed at workdir
// must be REFUSED before a spawn is spent on it. A wake is a promise to run a
// lane; against a board whose rows are all terminal, deferred, fixture,
// blocked, or dependency-unmet, the only possible discovery of that run is
// "there was nothing to dispatch" — a full session burned precisely when the
// gateway is saturated retrying spawns it cannot deliver (the 2026-11-22
// 17:00-18:59 GATEWAY RETRY window this row was filed from).
//
// "Ready row" is the ONE shared workability scanner (boardWorkableRows,
// board_workable.go): open by the fleet vocabulary, not blocked, every
// depends_on id resolved to a terminal row, fixture/perpetual and deferred
// rows excluded. No second parser exists after this row.
//
// Fail-open contract, identical to the watcher's own wake() check
// (board_wake.go wake(), SCHED-BOARDWAKE-001) and the pollOnce arm-time gate:
// a board that is absent, unreadable, or fails mid-scan refuses NOTHING —
// ok=false keeps today's wake behavior, because a read failure must never
// hide real work behind a pre-check. Only a READABLE board with a verified
// zero ready-row count refuses.
//
// Caller contract: the wake must be refused BEFORE the spawn is spent and
// BEFORE the occurrence is consumed (REV-004 semantics — the wake keeps its
// occurrence and retries; a consumed occurrence cannot be un-consumed).
// Wired from the wake-table admission (settleWake, wake_table.go); the
// board-wake watcher path already refuses zero-workable boards in wake()
// before its forced evaluation. Disabled lanes and cooldown/blackout refusals
// keep their own established semantics — this check runs after the disabled
// verdict and never bypasses a blackout.
func boardWakeRefusesEmptyBoard(workdir string) bool {
	ready, ok := boardWorkableRows(workdir)
	return ok && ready == 0
}

// boardWakeFiredTarget carries the lane a FIRED wake belongs to for the
// duration of its onWake hook call (SCHED-GAP-1666). The watcher sets it
// immediately before invoking the hook and clears it immediately after, so
// the hook can judge the RIGHT lane with the shared admission predicate. It
// reads as "" outside a hook call: a caller that invokes the hook directly
// (no watcher, e.g. the SCHED-GAP-157 stamp test) keeps the pre-1666
// fleet-wide behaviour rather than being judged against a stale lane.
var boardWakeFiredTarget atomic.Value // string

// setBoardWakeFiredTarget / boardWakeFiredTargetFor scope the FIRED wake's
// lane from the hook call until the stamp it accompanies is consumed (the
// slot pool's clearNudgeSource) or the process boots — SCHED-GAP-17007 M1
// reads it at admission to stand the cheap skip down for the target lane.
func setBoardWakeFiredTarget(project string) { boardWakeFiredTarget.Store(project) }

// boardWakeFiredTargetFor returns the lane of the most recently fired wake
// whose stamp has not been consumed yet ("" when none is pending).
func boardWakeFiredTargetFor() string {
	s, _ := boardWakeFiredTarget.Load().(string)
	return s
}

// boardWakeCooldownGate applies the ONE shared admission predicate
// (SCHED-GAP-1666) to the lane a board write just touched — deliverable (b).
// The board-wake entry claims exactly ONE bypass: the SCHED-GAP-1660
// park-flip of a tasks-admission lane parked on an empty board. The
// predicate grants it only when the lane really carries the park mark AND
// really resolves to tasks-admission, so no other effect of a board write can
// admit a lane ahead of its cooldown. ok=false means the lane's facts could
// not be read (fail-open; see schedgap1666.go).
func boardWakeCooldownGate(l *Loop, project string) (CooldownGateDecision, bool) {
	if l == nil || project == "" {
		return CooldownGateDecision{}, false
	}
	return l.effectiveCooldownGate(cooldownGateCall{
		Project:     project,
		Bypass:      CooldownBypassTasksParkedFlip,
		ParkedEmpty: isParkedEmpty(project),
	})
}

// runWatchdog is the watcher's own heartbeat watchdog (GAP-042 applied to
// this seam): an independent goroutine whose ticker always fires, so a
// dead or wedged poll loop surfaces even though the poll loop itself can
// never notice.
func (w *BoardWakeWatcher) runWatchdog(stopCh <-chan struct{}) {
	defer w.wg.Done()
	ticker := w.clock().NewTicker(w.heartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			w.checkWatchdog(w.clock().Now())
		}
	}
}

// checkWatchdog emits a HIGH board_wake stall event when the poll loop's
// last beat is older than boardWakeStallFactor×poll. GAP-061
// calibration: unlike the idle-fleet eval-stall cadence, a silent poll
// loop is always a genuine fault, so onset is HIGH (never demoted);
// persistence is throttled to one event per boardWakeReEmitGap. Recovery
// is implicit — a fresh beat drops the age below the threshold with no
// event, and the next stall after the gap is a fresh onset.
func (w *BoardWakeWatcher) checkWatchdog(now time.Time) {
	w.mu.Lock()
	last := w.lastBeat
	threshold := w.poll * boardWakeStallFactor
	if last.IsZero() || now.Sub(last) < threshold {
		w.mu.Unlock()
		return
	}
	emit := w.lastStallEvt.IsZero() || now.Sub(w.lastStallEvt) >= boardWakeReEmitGap
	if emit {
		w.lastStallEvt = now
	}
	w.mu.Unlock()
	if !emit {
		return
	}
	age := now.Sub(last)
	log.Printf("BOARD-WAKE-WATCHDOG: poll loop silent for %v (threshold %v) — board-driven wake dead, clock cadence unaffected",
		age.Round(time.Second), threshold)
	w.events.Emit(context.Background(), SeverityHigh, "board_wake",
		"board watcher stalled — board-driven wake dead, clock cadence unaffected",
		map[string]any{
			"last_beat":   last.UTC().Format(time.RFC3339),
			"age_seconds": age.Seconds(),
			"threshold_s": threshold.Seconds(),
			"poll_s":      w.poll.Seconds(),
			"debounce_s":  w.debounce.Seconds(),
		})
}

// HeartbeatAge returns how long ago the poll loop last beat (zero when
// never). Exposed for diagnostics and tests.
func (w *BoardWakeWatcher) HeartbeatAge() time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.lastBeat.IsZero() {
		return 0
	}
	return w.clock().Since(w.lastBeat)
}

// SetClock installs the clock this BoardWakeWatcher reads and waits on (SCHED-GAP-169).
// nil keeps the wall clock.
func (w *BoardWakeWatcher) SetClock(c clock.Clock) { w.clk.Set(c) }

// clock returns the component's clock, never nil.
func (w *BoardWakeWatcher) clock() clock.Clock { return w.clk.Get() }
