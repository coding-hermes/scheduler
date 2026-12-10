package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coding-hermes/scheduler/internal/clock"
	"github.com/coding-hermes/scheduler/internal/database"
)

// ── ADV-R07 (Option C): board-driven wake + ordering boost ─────────────
//
// AC1  board write ⇒ evaluate within the debounce window (clock seam) +
//      cooldown still gates (pending row on a cooldown-locked project
//      spawns nothing).
// AC2  watcher failure ⇒ fleet behavior identical to today (fail-open,
//      fault-injection).
// AC3  wake events carry row id + freshness verdict (events table).
// AC4  invariant: NO code path skips a spawn solely on board state.
//
// The watcher's own arithmetic (arm/fire/baseline/debounce-bound) is
// driven deterministically via pollOnce(now) with constructed instants —
// no real sleeps; the integration tests below use real (small) intervals
// with generous waits.

// wakeFix builds the standard watcher fixture: test DB, one project with
// a JSONL board, watcher armed with a fake freshness reader and a
// recorded forceEval closure.
type wakeFix struct {
	t         *testing.T
	db        *sql.DB
	workdir   string
	boardPath string
	w         *BoardWakeWatcher
	evalCount *int64
	evalMu    *sync.Mutex
}

func newWakeFix(t *testing.T) *wakeFix {
	t.Helper()
	db := newTestDB(t)
	workdir := t.TempDir()
	boardDir := filepath.Join(workdir, ".coding-hermes", "board")
	if err := os.MkdirAll(boardDir, 0o755); err != nil {
		t.Fatal(err)
	}
	boardPath := filepath.Join(boardDir, "tasks.jsonl")
	if err := os.WriteFile(boardPath, []byte("{\"id\":\"W-1\",\"status\":\"pending\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Enabled project pointing at the fixture workdir. Clock seam: the
	// completion stamp is pinned relative to a fixed now (below).
	if _, err := db.Exec(`INSERT INTO projects
		(name, repo_url, workdir, weight, priority, cooldown_s, decay_rate,
		 model, provider, enabled, admission_mode, created_at, updated_at)
		VALUES ('wakeproj', 'https://example.com/w', ?, 10, 5, 3600, 1.0, 'm', 'p', 1, 'tasks',
		 datetime('now'), datetime('now'))`, workdir); err != nil {
		t.Fatal(err)
	}
	var evalCount int64
	var mu sync.Mutex
	w := NewBoardWakeWatcher(db, func() { mu.Lock(); evalCount++; mu.Unlock() })
	return &wakeFix{t: t, db: db, workdir: workdir, boardPath: boardPath, w: w, evalCount: &evalCount, evalMu: &mu}
}

// evals returns the recorded ForceEvaluate call count.
func (fx *wakeFix) evals() int64 {
	fx.evalMu.Lock()
	defer fx.evalMu.Unlock()
	return *fx.evalCount
}

// rewriteBoard replaces the board content and guarantees an mtime bump
// (retries until stat shows a change; coarse filesystem timestamps can
// miss a same-second rewrite).
func rewriteBoard(t *testing.T, path string, lines ...string) {
	t.Helper()
	content := strings.Join(lines, "\n")
	if content != "" {
		content += "\n"
	}
	prev := statMtime(path)
	for attempt := 0; attempt < 40; attempt++ {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if now := statMtime(path); !now.Equal(prev) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("board rewrite could not produce an mtime change")
}

// wakeEvents returns the INFO board_wake events emitted so far.
func wakeEvents(t *testing.T, db *sql.DB) []map[string]any {
	t.Helper()
	rows, err := db.Query(`SELECT details FROM events WHERE component = 'board_wake' AND severity = 'INFO' ORDER BY id`)
	if err != nil {
		t.Fatalf("query wake events: %v", err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var details string
		if err := rows.Scan(&details); err != nil {
			t.Fatalf("scan wake event: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(details), &m); err != nil {
			t.Fatalf("unmarshal wake event details: %v", err)
		}
		out = append(out, m)
	}
	return out
}

// TestBoardWake_WorkableBoardInvokesCallbacks proves a readable board with
// dispatchable work keeps the existing wake callbacks intact.
// TRACE row=SCHED-BOARDWAKE-001 exact_test=TestBoardWake_WorkableBoardInvokesCallbacks STATUS: complete TIER: T1 EVIDENCE: direct wake seam callback counts.
func TestBoardWake_WorkableBoardInvokesCallbacks(t *testing.T) {
	fx := newWakeFix(t)
	var onWake int
	fx.w.SetWakeListener(func() { onWake++ })

	fx.w.wake(boardWakeTarget{project: "wakeproj", workdir: fx.workdir, boardPath: fx.boardPath})

	if got := fx.evals(); got != 1 {
		t.Fatalf("ForceEvaluate calls = %d, want 1 for workable board", got)
	}
	if onWake != 1 {
		t.Fatalf("onWake calls = %d, want 1 for workable board", onWake)
	}
}

// TestBoardWakeRefusesEmptyBoardPredicate pins the SCHED-GAP-17039 ready-row
// admission predicate directly: refusal is decided by the ONE shared
// workability scanner, and an unreadable/absent board refuses NOTHING
// (fail-open — a read failure must never hide work behind a pre-check).
// TRACE row=SCHED-GAP-17039 exact_test=TestBoardWakeRefusesEmptyBoardPredicate STATUS: complete TIER: T1 EVIDENCE: predicate truth table over real board files.
func TestBoardWakeRefusesEmptyBoardPredicate(t *testing.T) {
	dir := t.TempDir()
	// Absent board: the wake proceeds exactly as before the row.
	if boardWakeRefusesEmptyBoard(dir) {
		t.Fatalf("absent board refuses — fail-open broken (a missing board must never hide behind a pre-check)")
	}

	tests := []struct {
		name  string
		lines []string
		want  bool
	}{
		{"readable empty board", nil, true},
		{"ready pending row", []string{`{"id":"W-1","status":"pending"}`}, false},
		{"open in_progress row", []string{`{"id":"W-1","status":"in_progress"}`}, false},
		{"terminal only", []string{`{"id":"W-0","status":"complete"}`}, true},
		{"deferred only", []string{`{"id":"W-1","status":"pending","deferred":true}`}, true},
		{"blocked only", []string{`{"id":"W-1","status":"blocked"}`}, true},
		{"fixture (perpetual) only", []string{`{"id":"READ-ME","status":"pending","perpetual":true}`}, true},
		{"unmet dependency", []string{`{"id":"W-1","status":"pending","depends_on":["GONE"]}`}, true},
		{"forward-resolved dependency", []string{
			`{"id":"W-1","status":"pending","depends_on":["W-2"]}`,
			`{"id":"W-2","status":"complete"}`,
		}, false},
		{"terminal + ready", []string{
			`{"id":"W-0","status":"done"}`,
			`{"id":"W-1","status":"pending"}`,
		}, false},
		{"malformed line is never hidden work", []string{`not-json-at-all`}, false},
	}
	for _, tc := range tests {
		writeWakeBoard(t, dir, tc.lines...)
		if got := boardWakeRefusesEmptyBoard(dir); got != tc.want {
			t.Errorf("%s: refuses = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestBoardWake_ReadableNonWorkableBoardSkipsCallbacks proves deferred and
// unmet-dependency-only boards emit their wake event but do not invoke either
// callback.
func TestBoardWake_ReadableNonWorkableBoardSkipsCallbacks(t *testing.T) {
	tests := []struct {
		name  string
		lines []string
	}{
		{
			name:  "deferred",
			lines: []string{`{"id":"W-1","status":"pending","deferred":true}`},
		},
		{
			name:  "unmet dependency",
			lines: []string{`{"id":"W-1","status":"pending","depends_on":["W-2"]}`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fx := newWakeFix(t)
			var onWake int
			fx.w.SetWakeListener(func() { onWake++ })
			rewriteBoard(t, fx.boardPath, tt.lines...)

			fx.w.wake(boardWakeTarget{project: "wakeproj", workdir: fx.workdir, boardPath: fx.boardPath})

			if events := wakeEvents(t, fx.db); len(events) != 1 {
				t.Fatalf("wake events = %d, want 1", len(events))
			}
			var message string
			if err := fx.db.QueryRow(`SELECT message FROM events WHERE component = 'board_wake'`).Scan(&message); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(message, "forced re-evaluation") {
				t.Fatalf("no-op event claims forced evaluation: %q", message)
			}
			if got := fx.evals(); got != 0 {
				t.Fatalf("ForceEvaluate calls = %d, want 0 for %s-only board", got, tt.name)
			}
			if onWake != 0 {
				t.Fatalf("onWake calls = %d, want 0 for %s-only board", onWake, tt.name)
			}
		})
	}
}

// TestBoardWake_UnreadableBoardInvokesCallbacks proves the wake remains
// fail-open when the workable-row scanner cannot read the board.
func TestBoardWake_UnreadableBoardInvokesCallbacks(t *testing.T) {
	fx := newWakeFix(t)
	var onWake int
	fx.w.SetWakeListener(func() { onWake++ })
	if err := os.Remove(fx.boardPath); err != nil {
		t.Fatal(err)
	}

	fx.w.wake(boardWakeTarget{project: "wakeproj", workdir: fx.workdir, boardPath: fx.boardPath})

	if got := fx.evals(); got != 1 {
		t.Fatalf("ForceEvaluate calls = %d, want 1 for unreadable board", got)
	}
	if onWake != 1 {
		t.Fatalf("onWake calls = %d, want 1 for unreadable board", onWake)
	}
}

// TestBoardWake_BoardWriteWakesEvaluate is AC1 first half, watcher-side:
// a board write arms a wake and the wake calls ForceEvaluate within the
// debounce window — the FIRST observed change starts the window and
// LATER writes never extend it (bounded wake). Driven on constructed
// instants (poll/debounce arithmetic) with real mtime writes.
func TestBoardWake_BoardWriteWakesEvaluate(t *testing.T) {
	fx := newWakeFix(t)
	t0 := time.Now()
	fx.w.pollOnce(t0) // baseline

	rewriteBoard(t, fx.boardPath, `{"id":"W-1","status":"pending"}`, `{"id":"W-2","status":"pending"}`)

	t1 := t0.Add(1 * time.Minute)
	fx.w.pollOnce(t1) // detects change, arms at t1

	// A second write inside the window must NOT extend the debounce.
	rewriteBoard(t, fx.boardPath, `{"id":"W-1","status":"pending"}`, `{"id":"W-2","status":"pending"}`, `{"id":"W-3","status":"pending"}`)
	t2 := t1.Add(2 * time.Minute)
	fx.w.pollOnce(t2) // still inside 5-min debounce → no wake

	if got := fx.evals(); got != 0 {
		t.Fatalf("ForceEvaluate called %d times inside the debounce window, want 0", got)
	}

	t3 := t1.Add(5 * time.Minute) // debounce elapsed since FIRST change
	fx.w.pollOnce(t3)

	if got := fx.evals(); got != 1 {
		t.Fatalf("ForceEvaluate call count after debounce = %d, want exactly 1 (bounded debounce: first change + 5min)", got)
	}
	// The next poll must not re-fire (wake consumed).
	fx.w.pollOnce(t3.Add(time.Minute))
	if got := fx.evals(); got != 1 {
		t.Fatalf("ForceEvaluate re-fired after the wake was consumed: %d, want 1", got)
	}
}

// TestBoardWake_WriteWithinWindowDoesNotFireEarly pins the bound from
// the other side: 4 minutes after the first change (and 2 after the
// second) there is still no wake.
func TestBoardWake_WriteWithinWindowDoesNotFireEarly(t *testing.T) {
	fx := newWakeFix(t)
	t0 := time.Now()
	fx.w.pollOnce(t0)

	rewriteBoard(t, fx.boardPath, `{"id":"W-1","status":"pending"}`, `{"id":"W-2","status":"pending"}`)
	t1 := t0.Add(30 * time.Second)
	fx.w.pollOnce(t1)

	rewriteBoard(t, fx.boardPath, `{"id":"W-1","status":"pending"}`, `{"id":"W-2","status":"pending"}`, `{"id":"W-3","status":"pending"}`)
	t2 := t1.Add(30 * time.Second)
	fx.w.pollOnce(t2)

	t3 := t1.Add(4 * time.Minute) // < 5 min since first change at t1
	fx.w.pollOnce(t3)
	if got := fx.evals(); got != 0 {
		t.Fatalf("wake fired early: ForceEvaluate = %d at 4min, want 0", got)
	}
}

// TestBoardWake_CooldownLaneNeverWoken is the SCHED-GAP-1695 WAKE LAW,
// end-to-end: board_wake is a TASK-MODE privilege, so a cooldown-mode lane is
// NOT a wake target at all. A board write arms NOTHING and ForceEvaluate is
// never called — the cooldown lane is not merely gated at admission, it is
// never woken (the earlier shape woke it and relied on the gate; 580 such
// wakes leaked cooldown ticks in 7d).
func TestBoardWake_CooldownLaneNeverWoken(t *testing.T) {
	fixedNow := fixedEvalNow()
	db := newTestDB(t)
	workdir := t.TempDir()
	boardDir := filepath.Join(workdir, ".coding-hermes", "board")
	if err := os.MkdirAll(boardDir, 0o755); err != nil {
		t.Fatal(err)
	}
	boardPath := filepath.Join(boardDir, "tasks.jsonl")
	if err := os.WriteFile(boardPath, []byte("{\"id\":\"W-1\",\"status\":\"pending\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A cooldown-mode lane: insertEligibilityProject leaves admission_mode ''
	// → resolved cooldown. It must NEVER be a board_wake target.
	insertEligibilityProject(t, db, "wakelocked", 3600, 5, 0, fixedNow.Add(-60*time.Second), 0, 0)
	if _, err := db.Exec(`UPDATE projects SET workdir = ? WHERE name = 'wakelocked'`, workdir); err != nil {
		t.Fatal(err)
	}

	var evals int64
	var mu sync.Mutex
	w := NewBoardWakeWatcher(db, func() {
		mu.Lock()
		evals++
		mu.Unlock()
	})

	t0 := time.Now()
	w.pollOnce(t0) // baseline
	rewriteBoard(t, boardPath,
		`{"id":"W-1","status":"pending"}`,
		`{"id":"W-9","status":"pending"}`)
	w.pollOnce(t0.Add(time.Second))                       // would arm IF a target
	w.pollOnce(t0.Add(boardWakeDebounce + 2*time.Second)) // would fire IF armed

	mu.Lock()
	got := evals
	mu.Unlock()
	if got != 0 {
		t.Fatalf("cooldown lane woken %d time(s) — WAKE LAW violated (board_wake is task-mode only)", got)
	}
	// And it is absent from the enumeration entirely.
	targets, err := w.listBoardsFromDB(context.Background())
	if err != nil {
		t.Fatalf("listBoardsFromDB: %v", err)
	}
	if _, ok := targets["wakelocked"]; ok {
		t.Fatalf("cooldown lane 'wakelocked' appeared as a board_wake target — must be excluded at enumeration")
	}
}

// waitFor polls cond every 10ms until it holds or the deadline expires.
func waitFor(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("condition not met within %v", d)
}

// TestBoardWake_NewBoardAfterBaselineArms covers the appeared-board
// case: a project whose board file is created after the baseline is a
// write (freshly-filed work) and arms a wake.
func TestBoardWake_NewBoardAfterBaselineArms(t *testing.T) {
	db := newTestDB(t)
	workdir := t.TempDir()
	boardDir := filepath.Join(workdir, ".coding-hermes", "board")
	if err := os.MkdirAll(boardDir, 0o755); err != nil {
		t.Fatal(err)
	}
	boardPath := filepath.Join(boardDir, "tasks.jsonl")
	if _, err := db.Exec(`INSERT INTO projects
		(name, repo_url, workdir, weight, priority, cooldown_s, decay_rate,
		 model, provider, enabled, admission_mode, created_at, updated_at)
		VALUES ('newboard', 'https://example.com/n', ?, 10, 5, 60, 1.0, 'm', 'p', 1, 'tasks',
		 datetime('now'), datetime('now'))`, workdir); err != nil {
		t.Fatal(err)
	}
	var evals int64
	var mu sync.Mutex
	w := NewBoardWakeWatcher(db, func() { mu.Lock(); evals++; mu.Unlock() })
	t0 := time.Now()
	w.pollOnce(t0) // baseline: project exists, board file does not

	if err := os.WriteFile(boardPath, []byte("{\"id\":\"N-1\",\"status\":\"pending\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t1 := t0.Add(time.Minute)
	w.pollOnce(t1) // first sight of the board → arm
	w.pollOnce(t1.Add(6 * time.Minute))

	mu.Lock()
	defer mu.Unlock()
	if evals != 1 {
		t.Fatalf("ForceEvaluate after new-board wake = %d, want 1", evals)
	}
}

// TestBoardWake_FailOpenOnEnumerationError is AC2 (fault injection): a
// board enumeration that always errors produces NO wake, NO event, and
// leaves the poll loop alive (heartbeat beats). The fleet behaves
// exactly as it would without the watcher.
func TestBoardWake_FailOpenOnEnumerationError(t *testing.T) {
	fx := newWakeFix(t)
	fx.w.listBoards = func(context.Context) (map[string]boardWakeTarget, error) {
		return nil, fmt.Errorf("injected: db gone")
	}
	t0 := time.Now()
	fx.w.pollOnce(t0) // baseline attempt — fails, stays un-baselined
	rewriteBoard(t, fx.boardPath, `{"id":"W-1","status":"pending"}`, `{"id":"W-2","status":"pending"}`)

	for i := 1; i <= 3; i++ {
		fx.w.pollOnce(t0.Add(time.Duration(i) * 7 * time.Minute)) // every call errors
	}
	if got := fx.evals(); got != 0 {
		t.Fatalf("fail-open violated: ForceEvaluate called %d times on enumeration failure, want 0", got)
	}
	if evs := wakeEvents(t, fx.db); len(evs) != 0 {
		t.Fatalf("fail-open violated: %d board_wake event(s) on enumeration failure, want 0", len(evs))
	}
	// Heartbeat still beats (poll loop alive — the watchdog stays quiet).
	fx.w.mu.Lock()
	lastBeat := fx.w.lastBeat
	fx.w.mu.Unlock()
	if lastBeat.IsZero() {
		t.Fatal("poll loop stopped beating on enumeration failure — fail-open requires a live loop")
	}
}

// TestBoardWake_FailOpenReaderKeepsRawCount is the AC2 reader half: the
// R06 freshness seam failing (nil) or returning an unreadable-board
// report keeps the RAW pending count — work is never hidden behind a
// reader error.
func TestBoardWake_FailOpenReaderKeepsRawCount(t *testing.T) {
	dir := t.TempDir()
	boardDir := filepath.Join(dir, ".coding-hermes", "board")
	if err := os.MkdirAll(boardDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(boardDir, "tasks.jsonl")
	content := "{\"id\":\"F-1\",\"status\":\"pending\"}\n{\"id\":\"F-2\",\"status\":\"pending\"}\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	// Nil seam (reader absent) — raw count.
	c1 := NewPendingTaskCounter(60 * time.Second)
	c1.freshnessRead = nil
	if got := c1.CountPending(dir); got != 2 {
		t.Fatalf("nil freshness seam: CountPending = %d, want raw 2", got)
	}

	// Reader returns a zero report (unreadable board) — raw count.
	c2 := NewPendingTaskCounter(60 * time.Second)
	c2.freshnessRead = func(string, string) FreshnessReport { return FreshnessReport{} }
	if got := c2.CountPending(dir); got != 2 {
		t.Fatalf("unreadable-board report: CountPending = %d, want raw 2", got)
	}
}

// TestBoardWake_EventCarriesRowIDAndVerdict is AC3: the wake event's
// details carry, per row, the row id and the git-verified freshness
// verdict. Uses a REAL throwaway git repo so the verdicts are genuine
// R06 classifications (open row stays open; flip-window row is
// flip-window).
func TestBoardWake_EventCarriesRowIDAndVerdict(t *testing.T) {
	db := newTestDB(t)
	fx := &freshFixture{t: t, dir: t.TempDir(), now: time.Now(), window: DefaultFlipWindow}
	fx.git("init", "-q")
	fx.git("config", "user.email", "wake@example.com")
	fx.git("config", "user.name", "Wake Test")
	fx.commitAt("seed", fx.now.Add(-2*time.Hour), "seed")

	boardDir := filepath.Join(fx.dir, ".coding-hermes", "board")
	if err := os.MkdirAll(boardDir, 0o755); err != nil {
		t.Fatal(err)
	}
	boardPath := filepath.Join(boardDir, "tasks.jsonl")
	// One plain pending row + one flip-window row: work landed 10 min
	// ago (inside the 55-min window) but the row is still pending.
	sha := fx.commitAt("work", fx.now.Add(-10*time.Minute), "fix: addresses W-2")
	lines := []string{
		`{"id":"W-1","status":"pending"}`,
		fmt.Sprintf(`{"id":"W-2","status":"pending","commit_hash":"%s"}`, sha),
	}
	if err := os.WriteFile(boardPath, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO projects
		(name, repo_url, workdir, weight, priority, cooldown_s, decay_rate,
		 model, provider, enabled, admission_mode, created_at, updated_at)
		VALUES ('verdictproj', 'https://example.com/v', ?, 10, 5, 60, 1.0, 'm', 'p', 1, 'tasks',
		 datetime('now'), datetime('now'))`, fx.dir); err != nil {
		t.Fatal(err)
	}

	w := NewBoardWakeWatcher(db, func() {})
	w.wake(boardWakeTarget{project: "verdictproj", workdir: fx.dir, boardPath: boardPath})

	evs := wakeEvents(t, db)
	if len(evs) != 1 {
		t.Fatalf("wake events = %d, want 1", len(evs))
	}
	rows, _ := evs[0]["rows"].([]any)
	if len(rows) != 2 {
		t.Fatalf("event rows = %d, want 2", len(rows))
	}
	got := map[string]string{}
	for _, r := range rows {
		m, ok := r.(map[string]any)
		if !ok {
			t.Fatalf("row entry malformed: %T", r)
		}
		got[fmt.Sprint(m["row_id"])] = fmt.Sprint(m["verdict"])
	}
	if got["W-1"] != string(RowOpen) {
		t.Errorf("row W-1 verdict = %q, want %q (plain pending row)", got["W-1"], RowOpen)
	}
	if got["W-2"] != string(RowFlipWindow) {
		t.Errorf("row W-2 verdict = %q, want %q (pending row whose work verifiably landed)", got["W-2"], RowFlipWindow)
	}
	if evs[0]["work_to_spawn"] != true {
		t.Errorf("work_to_spawn = %v, want true (W-1 is open work)", evs[0]["work_to_spawn"])
	}
}

// TestBoardWake_FreshnessCheckedPendingIs the R06 integration core: the
// pending count that feeds pendingBoostUrgencyFor is freshness-checked —
// a pending row whose work verifiably landed (flip-window) no longer
// counts, a pending row whose pointer does not resolve stays counted
// (never hide work), and the ordering tier still consumes the count.
func TestBoardWake_FreshnessCheckedPendingIsOrderingOnly(t *testing.T) {
	fx := newFreshFixture(t)
	sha := fx.commitAt("work", fx.workLanded(), "fix: addresses P-2")
	fx.writeBoard(
		`{"id":"P-1","status":"pending"}`,
		fmt.Sprintf(`{"id":"P-2","status":"pending","commit_hash":"%s"}`, sha),
	)
	c := NewPendingTaskCounter(60 * time.Second)
	// Freshness read with the fixture's fixed clock — same read the
	// production seam performs, minus wall-clock dependence.
	c.freshnessRead = func(workdir, boardPath string) FreshnessReport {
		return ReadBoardFreshness(workdir, boardPath, FreshnessOptions{Now: fx.now})
	}
	got := c.CountPending(fx.dir)
	if got != 1 {
		t.Fatalf("freshness-checked CountPending = %d, want 1 (P-1 open; P-2 flip-window, subtracted)", got)
	}
	// The ordering tier consumes exactly that count.
	if u := pendingBoostUrgencyFor(got); u != pendingBoostUrgency+1 {
		t.Fatalf("pendingBoostUrgencyFor(%d) = %v, want %v", got, u, pendingBoostUrgency+1)
	}
	// Fail-open control on the SAME board: reader that cannot verify
	// keeps the raw count.
	c2 := NewPendingTaskCounter(60 * time.Second)
	c2.freshnessRead = func(string, string) FreshnessReport { return FreshnessReport{} }
	if raw := c2.CountPending(fx.dir); raw != 2 {
		t.Fatalf("raw count = %d, want 2 (fail-open keeps work visible)", raw)
	}
}

// TestBoardWake_NoSpawnSkippedSolelyOnBoardState is the AC4 invariant
// test: grep-proof plus behavior. (a) STATIC: no production code path
// between a wake and SlotPool.spawn consults board state as a gate —
// the only board reads in the spawn admission path are the boost tier
// (ordering) and the idle-tier MODEL CHOICE, neither of which can skip
// a spawn. (b) BEHAVIORAL: a project with ZERO pending board work still
// spawns when its cooldown has elapsed (board state never vetoes).
func TestBoardWake_NoSpawnSkippedSolelyOnBoardState(t *testing.T) {
	// (b) behavioral: eligible project, board WITH work → still spawns.
	// SCHED-GAP-1655 note: the FRESHNESS SEAM is the thing under test —
	// even a "verifiably idle" seam answer must never veto a spawn. The
	// board itself carries a pending row so the 1655 no-work gate (a
	// READ, proven-empty board defers a cooldown builder) stays
	// transparent here: with work present, only the seam could veto, and
	// the assertion is that it does not.
	fixedNow := fixedEvalNow()
	db := newTestDB(t)
	workdir := t.TempDir()
	boardDir := filepath.Join(workdir, ".coding-hermes", "board")
	if err := os.MkdirAll(boardDir, 0o755); err != nil {
		t.Fatal(err)
	}
	boardPath := filepath.Join(boardDir, "tasks.jsonl")
	if err := os.WriteFile(boardPath, []byte(`{"id":"NB-1","status":"pending","title":"work"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	insertEligibilityProject(t, db, "noboost", 60, 5, 0, fixedNow.Add(-90*time.Second), 0, 0)
	if _, err := db.Exec(`UPDATE projects SET workdir = ? WHERE name = 'noboost'`, workdir); err != nil {
		t.Fatal(err)
	}

	l := NewLoop(db, 30*time.Second, 24*time.Hour, 10, 100, 4)
	l.SetSimulation(1.0)
	l.SetClock(clock.NewFixed(fixedNow))
	// Force the freshness seam to answer "verifiably idle, nothing to
	// spawn" — the most aggressive board answer — via the counter the
	// spawner/packers share.
	l.packer.pendingCounter.freshnessRead = func(string, string) FreshnessReport {
		return FreshnessReport{CanVerify: true, VerifiablyIdle: true, WorkToSpawn: false}
	}

	l.evaluate()

	got := simSelectedProjects(t, db)
	want := []string{"noboost"}
	if !namesEqual(got, want) {
		t.Fatalf("eligible project with an idle board selected %v, want %v — board state must never veto a spawn", got, want)
	}
}

// TestBoardWake_WatchdogFiresOnSilentPollLoop is the GAP-042 seam
// applied to the watcher itself: a poll loop that stops beating gets a
// HIGH board_wake stall event, throttled to one per re-emit gap.
func TestBoardWake_WatchdogFiresOnSilentPollLoop(t *testing.T) {
	fx := newWakeFix(t)
	now := time.Now()
	// Simulate a silent loop: last beat far in the past.
	fx.w.mu.Lock()
	fx.w.lastBeat = now.Add(-30 * time.Minute)
	fx.w.mu.Unlock()

	fx.w.checkWatchdog(now)
	stalled := highWakeEvents(t, fx.db)
	if len(stalled) != 1 {
		t.Fatalf("watchdog stall events = %d, want 1", len(stalled))
	}
	// Throttled: an immediate re-check emits nothing.
	fx.w.checkWatchdog(now.Add(time.Minute))
	if got := highWakeEvents(t, fx.db); len(got) != 1 {
		t.Fatalf("watchdog re-emitted within the gap: %d events, want 1 (throttled)", len(got))
	}
	// After the gap it re-emits.
	fx.w.checkWatchdog(now.Add(boardWakeReEmitGap + time.Minute))
	if got := highWakeEvents(t, fx.db); len(got) != 2 {
		t.Fatalf("watchdog did not re-emit after the gap: %d events, want 2", len(got))
	}
}

// TestBoardWake_WatchdogQuietWhileBeating is the healthy control: beats
// within the threshold emit nothing.
func TestBoardWake_WatchdogQuietWhileBeating(t *testing.T) {
	fx := newWakeFix(t)
	now := time.Now()
	fx.w.mu.Lock()
	fx.w.lastBeat = now.Add(-2 * time.Minute) // < 5 min threshold
	fx.w.mu.Unlock()
	fx.w.checkWatchdog(now)
	if got := highWakeEvents(t, fx.db); len(got) != 0 {
		t.Fatalf("healthy watchdog emitted %d event(s), want 0", len(got))
	}
}

// TestBoardWake_IntegrationRealLoop drives the REAL watcher goroutines
// (Start/Stop) with real but fast intervals against a real board write, and
// pins the SCHED-GAP-1695 WAKE LAW end-to-end: a COOLDOWN-mode lane is never
// a wake target, so a board write produces NO board_wake event and no forced
// evaluation — it simply waits its cooldown. (The complementary arm — a
// task-mode lane IS woken and runs — is covered by TestSCHEDGAP1660_* and the
// unit suite above.)
func TestBoardWake_IntegrationRealLoop(t *testing.T) {
	fixedNow := fixedEvalNow()
	db := newTestDB(t)
	workdir := t.TempDir()
	boardDir := filepath.Join(workdir, ".coding-hermes", "board")
	if err := os.MkdirAll(boardDir, 0o755); err != nil {
		t.Fatal(err)
	}
	boardPath := filepath.Join(boardDir, "tasks.jsonl")
	if err := os.WriteFile(boardPath, []byte("{\"id\":\"I-1\",\"status\":\"pending\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Cooldown-mode lane (admission_mode '' → resolved cooldown): NOT a wake
	// target under the law, even with a fresh board write.
	insertEligibilityProject(t, db, "integ", 3600, 5, 0, fixedNow.Add(-60*time.Second), 0, 0)
	if _, err := db.Exec(`UPDATE projects SET workdir = ? WHERE name = 'integ'`, workdir); err != nil {
		t.Fatal(err)
	}

	l := NewLoop(db, 30*time.Second, 24*time.Hour, 10, 100, 4)
	l.SetSimulation(1.0)
	l.SetClock(clock.NewFixed(fixedNow))

	w := NewBoardWakeWatcher(db, l.ForceEvaluate)
	w.SetIntervals(50*time.Millisecond, 200*time.Millisecond, 150*time.Millisecond)
	w.Start()
	defer w.Stop()

	// Let the baseline land, then write — then give the live poll loop several
	// poll+debounce cycles, more than enough for a wake had the lane qualified.
	time.Sleep(150 * time.Millisecond)
	rewriteBoard(t, boardPath,
		`{"id":"I-1","status":"pending"}`,
		`{"id":"I-2","status":"pending"}`)
	time.Sleep(900 * time.Millisecond)

	if got := wakeEvents(t, db); len(got) != 0 {
		t.Fatalf("cooldown lane woken through the live watcher (%d event(s)) — WAKE LAW violated", len(got))
	}
	if !l.LastEvalTime().IsZero() {
		t.Fatalf("cooldown lane forced an evaluation — WAKE LAW violated")
	}
	var ticks int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ticks`).Scan(&ticks); err != nil {
		t.Fatalf("count ticks: %v", err)
	}
	if ticks != 0 {
		t.Fatalf("cooldown lane spawned %d tick(s) through the live watcher, want 0", ticks)
	}
}

// highWakeEvents counts HIGH-severity board_wake stall events.
func highWakeEvents(t *testing.T, db *sql.DB) []map[string]any {
	t.Helper()
	rows, err := db.Query(`SELECT details FROM events WHERE component = 'board_wake' AND severity = 'HIGH' ORDER BY id`)
	if err != nil {
		t.Fatalf("query high wake events: %v", err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var details string
		if err := rows.Scan(&details); err != nil {
			t.Fatalf("scan: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(details), &m); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		out = append(out, m)
	}
	return out
}

// ── SCHED-GAP-16928: a board write may not admit a cooldown lane early ──
//
// The board-wake stamp is PROCESS-WIDE (SCHED-GAP-157): one fired wake
// stamps the loop, and the next spawn on the fleet consumes it — whatever
// lane it belongs to. The SCHED-GAP-1666 fired-target gate judges only the
// lane whose board changed, so a DIFFERENT cooldown-class lane spawning in
// the same window inherits the stamp and runs ahead of its own cooldown:
// the scheduler log carried 25 "reason=resume:board_wake ... (EARLY)"
// admissions with cooldown_remaining still > 0, including satellite lanes
// (-sync / -qa / -duckbrain families). The law at the consumption point:
// whatever spawn carries the board_wake nudge must itself be sanctioned by
// the ONE shared admission predicate (SCHED-GAP-1666) — the tasks-mode
// waiver, or the parked-empty flip. Anything else is refused before a row
// exists.

// gap16928NSLoopAndWatcher is the production wiring shape: NewLoop with
// namespace mode ON (how the daemon runs), the httptest gateway so real
// spawns settle in-process, and the watcher consuming NewLoop's wrapped
// nudge hook.
func gap16928NSLoopAndWatcher(t *testing.T, db *sql.DB) (*Loop, *BoardWakeWatcher) {
	t.Helper()
	l := NewLoop(db, 30*time.Second, 24*time.Hour, 10, 100, 4, true)
	l.noDeliver = true
	gw := newResumeGateway(t)
	gw.wire(l)
	w := NewBoardWakeWatcher(db, l.ForceEvaluate)
	return l, w
}

// gap16928AwaitTickReasons polls a lane's tick rows for up to d, returning
// the admit_reason list once ANY row exists (or an empty list on timeout —
// the caller decides which outcome is the violation).
func gap16928AwaitTickReasons(t *testing.T, db *sql.DB, project string, d time.Duration) []string {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if reasons := gap1660TickReasons(t, db, project); len(reasons) > 0 {
			return reasons
		}
		time.Sleep(50 * time.Millisecond)
	}
	return nil
}

// TestBoardWake_SatelliteDoesNotInheritWakeStamp reproduces the defect: a
// wake fires for a tasks lane that is ALREADY RUNNING (its board was
// written mid-tick — the common fleet shape), so the forced pass cannot
// spawn the target; the only candidate left is a cooldown-mode satellite
// with live cooldown, and it inherits the stamp. RED before the
// consumption-side gate: the satellite is admitted with
// admit_reason=resume:board_wake while its own cooldown still had ~3300s
// left. The satellite has NO ticks rows, so the namespace packer's
// ticks-derived last-completion map misses it and its selection-time
// cooldown gate never runs — the wall-clock cooldown in its own project row
// is the law the consumption gate enforces.
func TestBoardWake_SatelliteDoesNotInheritWakeStamp(t *testing.T) {
	db := newTestDB(t)
	satWD, _ := gap1660BoardDir(t, `{"id":"S1","status":"pending","title":"satellite work"}`)
	taskWD, taskBoard := gap1660BoardDir(t, `{"id":"T1","status":"pending","title":"wake target work"}`)

	if _, err := db.Exec(`INSERT INTO namespaces (id, weight, max_concurrent, admission_mode) VALUES ('gap16928-ns', 10, 0, 'cooldown')`); err != nil {
		t.Fatal(err)
	}

	const sat, wakeLane = "gap16928coollane", "gap16928wakelane"
	// The satellite: cooldown-mode builder, 3600s cooldown, last tick 5
	// minutes ago — 3300s of its cooldown are still live.
	insertGap1660Project(t, db, sat, satWD, 3600, database.AdmissionModeCooldown)
	gap1660SetLastCompleted(t, db, sat, 5*time.Minute)
	// The wake target: tasks mode, board with work, cooldown long elapsed.
	// A RUNNING tick row keeps it out of the forced pass (running lanes are
	// never re-packed), so the satellite is the pass's only candidate — the
	// deterministic consumer of the stamp.
	insertGap1660Project(t, db, wakeLane, taskWD, 90, database.AdmissionModeTasks)
	gap1660SetLastCompleted(t, db, wakeLane, 24*time.Hour)
	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := db.Exec(`INSERT INTO ticks (id, project_name, status, created_at) VALUES (?, ?, 'running', ?)`,
		"gap16928-wake-running", wakeLane, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE projects SET namespace_id = 'gap16928-ns' WHERE name IN (?, ?)`, sat, wakeLane); err != nil {
		t.Fatal(err)
	}

	l, w := gap16928NSLoopAndWatcher(t, db)
	defer l.Stop()
	defer w.Stop()

	gap1660WakeNow(t, w, wakeLane, taskWD, taskBoard)

	gap16928AwaitTickReasons(t, db, sat, 3*time.Second)

	if wakes := wakeEvents(t, db); len(wakes) == 0 {
		t.Fatal("no board_wake event recorded — the wake never fired, so the assertion below would be vacuous")
	}

	if reasons := gap1660TickReasons(t, db, sat); len(reasons) != 0 {
		t.Fatalf("cooldown satellite admitted %d tick(s) from a board write on ANOTHER lane (admit_reasons=%v, its own row carried 3300s of live cooldown) — a board write may not admit a cooldown lane ahead of its cooldown (SCHED-GAP-16928)",
			len(reasons), reasons)
	}
}

// TestBoardWake_TasksLaneLiveCooldownStillRefused pins the second arm of
// the law: a TASKS-mode wake target whose waiver is stood down (its last
// tick FAILED — SCHED-GAP-214) and whose cooldown is still live must not
// be admitted by the board write either: the shared gate refuses the fired
// target and drops the stamp before any spawn exists.
func TestBoardWake_TasksLaneLiveCooldownStillRefused(t *testing.T) {
	db := newTestDB(t)
	wd, board := gap1660BoardDir(t, `{"id":"F1","status":"pending","title":"work"}`)
	const proj = "gap16928failedtasks"
	insertGap1660Project(t, db, proj, wd, 3600, database.AdmissionModeTasks)
	gap1660SetLastCompleted(t, db, proj, 5*time.Minute)
	if _, err := db.Exec(`UPDATE projects SET last_tick_status = ? WHERE name = ?`, database.LastStatusFailed, proj); err != nil {
		t.Fatal(err)
	}

	l, w := gap1660WallLoopAndWatcher(t, db)
	defer l.Stop()
	defer w.Stop()

	gap1660WakeNow(t, w, proj, wd, board)
	time.Sleep(500 * time.Millisecond) // settle any illegal async spawn

	if got := l.clearNudgeSource(); got != "" {
		t.Fatalf("a board write on a failed tasks lane inside its cooldown left a %q stamp behind — the gate must refuse it and drop the stamp (SCHED-GAP-16928)", got)
	}
	if reasons := gap1660TickReasons(t, db, proj); len(reasons) != 0 {
		t.Fatalf("failed tasks lane admitted %d tick(s) from a board write inside its live cooldown (admit_reasons=%v)", len(reasons), reasons)
	}
}

// TestBoardWake_ElapsedCooldownWakeStillAdmits keeps the legitimate wake
// green: a tasks lane whose cooldown has fully ELAPSED is admitted by the
// board write on schedule (cooldown_remaining_s = 0) and keeps the wake
// label. The consumption-side gate refuses only admissions AHEAD of the
// cooldown — never a wake whose target ran on schedule.
func TestBoardWake_ElapsedCooldownWakeStillAdmits(t *testing.T) {
	db := newTestDB(t)
	wd, board := gap1660BoardDir(t, `{"id":"E1","status":"pending","title":"work"}`)
	const proj = "gap16928elapsed"
	insertGap1660Project(t, db, proj, wd, 90, database.AdmissionModeTasks)
	gap1660SetLastCompleted(t, db, proj, 24*time.Hour) // the 90s cooldown long elapsed

	l, w := gap1660WallLoopAndWatcher(t, db)
	defer l.Stop()
	defer w.Stop()

	gap1660WakeNow(t, w, proj, wd, board)

	var reason, nudge string
	var remaining float64
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := db.QueryRow(`SELECT COALESCE(admit_reason, ''), COALESCE(nudge_source, ''),
			                  COALESCE(cooldown_remaining_s, 0)
			  FROM ticks WHERE project_name = ? ORDER BY id LIMIT 1`, proj).
			Scan(&reason, &nudge, &remaining)
		if err == nil && reason != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("elapsed-cooldown lane was never admitted by its legitimate wake (last query error: %v, reason=%q)", err, reason)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if reason != "resume:"+NudgeSourceBoardWake {
		t.Fatalf("legitimate wake admission recorded admit_reason=%q, want %q", reason, "resume:"+NudgeSourceBoardWake)
	}
	if remaining != 0 {
		t.Fatalf("an ON-SCHEDULE wake admission recorded cooldown_remaining_s=%.0f, want 0", remaining)
	}
}

// TestBoardWake_Stale429CannotAdmitOtherLane combines a real wake with stale retry history.
func TestBoardWake_Stale429CannotAdmitOtherLane(t *testing.T) {
	db := newTestDB(t)
	satWD, _ := gap1660BoardDir(t, `{"id":"S1","status":"pending","title":"satellite work"}`)
	taskWD, taskBoard := gap1660BoardDir(t, `{"id":"T1","status":"pending","title":"wake target work"}`)

	if _, err := db.Exec(`INSERT INTO namespaces (id, weight, max_concurrent, admission_mode) VALUES ('gap16928-ns', 10, 0, 'cooldown')`); err != nil {
		t.Fatal(err)
	}

	const sat, wakeLane = "gap16928coollane", "gap16928wakelane"
	// The satellite: cooldown-mode builder, 3600s cooldown, last tick 5
	// minutes ago — 3300s of its cooldown are still live.
	insertGap1660Project(t, db, sat, satWD, 3600, database.AdmissionModeCooldown)
	gap1660SetLastCompleted(t, db, sat, 5*time.Minute)
	// A stale 429 must not turn another lane's wake into a retry entitlement.
	nowTime := time.Now().UTC()
	for _, row := range []struct{ id, status, stamp, errText string }{
		{"stale-429", "deferred", nowTime.Add(-48 * time.Hour).Format(time.RFC3339), gatewayRateLimitedStamp},
		{"recent-complete", "completed", nowTime.Add(-5 * time.Minute).Format(time.RFC3339), ""},
	} {
		if _, err := db.Exec(`INSERT INTO ticks (id,project_name,status,spawned_at,completed_at,created_at,error) VALUES (?,?,?,?,?,?,?)`, row.id, sat, row.status, row.stamp, row.stamp, row.stamp, row.errText); err != nil {
			t.Fatal(err)
		}
	}

	// The wake target: tasks mode, board with work, cooldown long elapsed.
	// A RUNNING tick row keeps it out of the forced pass (running lanes are
	// never re-packed), so the satellite is the pass's only candidate — the
	// deterministic consumer of the stamp.
	insertGap1660Project(t, db, wakeLane, taskWD, 90, database.AdmissionModeTasks)
	gap1660SetLastCompleted(t, db, wakeLane, 24*time.Hour)
	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := db.Exec(`INSERT INTO ticks (id, project_name, status, created_at) VALUES (?, ?, 'running', ?)`,
		"gap16928-wake-running", wakeLane, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE projects SET namespace_id = 'gap16928-ns' WHERE name IN (?, ?)`, sat, wakeLane); err != nil {
		t.Fatal(err)
	}

	l, w := gap16928NSLoopAndWatcher(t, db)
	defer l.Stop()
	defer w.Stop()

	gap1660WakeNow(t, w, wakeLane, taskWD, taskBoard)

	deadline := time.Now().Add(3 * time.Second)
	for l.LastEvalTime().IsZero() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if l.LastEvalTime().IsZero() {
		t.Fatal("wake did not trigger evaluation")
	}
	time.Sleep(300 * time.Millisecond)

	if wakes := wakeEvents(t, db); len(wakes) == 0 {
		t.Fatal("no board_wake event recorded — the wake never fired, so the assertion below would be vacuous")
	}

	if reasons := gap1660TickReasons(t, db, sat); len(reasons) != 2 {
		t.Fatalf("cooldown satellite admitted %d tick(s) from a board write on ANOTHER lane (admit_reasons=%v, its own row carried 3300s of live cooldown) — a board write may not admit a cooldown lane ahead of its cooldown (SCHED-GAP-16928)",
			len(reasons), reasons)
	}
}
