package scheduler

// SCHED-GAP-17121 tests: a sync-family tick's verified DuckBrain key writes
// are the lane's artifact, so a successful sync is not booked dry_run — while
// a foreman lane keeps git-artifact-only semantics, and a sync tick that wrote
// nothing still reads dry_run.
//
// The three live ticks this row names (all outcome=dry_run, commits=0, keys
// written and verified in their own transcripts):
//
//	consensus-sync-2026-12-01-08-41-41  7 keys
//	lore-sync-2026-12-01-08-10-10       6 keys (+ preflight)
//	dagger-v2-sync-2026-12-01-07-28-46  7 keys (incl /sync/axiom/last-success)
//
// Every fixture here redirects BOTH measurement seams — SCHEDULER_HERMES_STATE_DB
// (the agent state store) and SCHEDULER_DUCKBRAIN_ROOT (the memory mirror) — so
// no test reads the developer's live ~/.hermes/state.db or ~/duckbrain.

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/coding-hermes/scheduler/internal/database"
)

// syncTickClock is a fixed tick window (2026-12) so mirror fixtures can place
// rows in the partition the probe derives from the tick's own timestamps.
var syncTickClock = time.Date(2026, 12, 1, 8, 41, 41, 0, time.UTC)

// emptyStateDB points the transcript seam at a file that does not exist, so
// the mirror leg is what the test measures (and no live store is read).
func emptyStateDB(t *testing.T) {
	t.Helper()
	t.Setenv(hermesStateDBPathEnv, filepath.Join(t.TempDir(), "absent-state.db"))
}

// mirrorFixture writes <root>/namespaces/<ns>/<domain>/<YYYY-MM>/current.jsonl
// with one row per (key, dispatchToken) pair, then redirects the mirror root.
func mirrorFixture(t *testing.T, rows []struct{ ns, domain, key, dispatchToken string }) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "duckbrain")
	for _, r := range rows {
		dir := filepath.Join(root, "namespaces", r.ns, r.domain, syncTickClock.Format("2006-01"))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir mirror partition: %v", err)
		}
		line := `{"id":"uuid","key":"` + r.key + `","domain":"` + r.domain +
			`","timestamp":"` + syncTickClock.Format(time.RFC3339) +
			`","attributes":{"dispatch_token":"` + r.dispatchToken + `"}}` + "\n"
		f, err := os.OpenFile(filepath.Join(dir, "current.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatalf("open mirror file: %v", err)
		}
		if _, err := f.WriteString(line); err != nil {
			f.Close()
			t.Fatalf("write mirror row: %v", err)
		}
		f.Close()
	}
	t.Setenv(duckbrainMirrorRootEnv, root)
	return root
}

// TestSCHEDGAP17121_SyncLaneMirrorCreditsWrites is the row's primary leg: a
// sync-family tick whose key rows are persisted in DuckBrain is NOT dry_run,
// and only rows carrying ITS dispatch token are counted.
func TestSCHEDGAP17121_SyncLaneMirrorCreditsWrites(t *testing.T) {
	tickID := "consensus-sync-2026-12-01-08-41-41"
	emptyStateDB(t)
	mirrorFixture(t, []struct{ ns, domain, key, dispatchToken string }{
		{"consensus", "config", "/sync/write-test-2026-12-01", tickID},
		{"consensus", "event", "/project/consensus/repo", tickID},
		{"consensus", "event", "/sync/consensus/last-success", tickID},
		// A row written by a DIFFERENT tick of the same lane must never be
		// credited to this one — attribution is exact, not time-windowed.
		{"consensus", "config", "/sync/consensus/last-success", "consensus-sync-2026-12-01-15-16-00"},
	})

	got := countTickMemoryKeys(tickID, "consensus-sync", syncTickClock, syncTickClock.Add(15*time.Minute))
	if got != 3 {
		t.Fatalf("countTickMemoryKeys = %d, want 3 (only rows stamped with this tick id)", got)
	}

	ev := syncFamilyWriteEvidence(tickID, syncTickClock, syncTickClock.Add(15*time.Minute))
	if ev.Source != "duckbrain-mirror" {
		t.Fatalf("evidence source = %q, want duckbrain-mirror", ev.Source)
	}
	if ev.Marker != "/sync/consensus/last-success" {
		t.Fatalf("marker = %q, want /sync/consensus/last-success", ev.Marker)
	}

	// And the verdict: keys outrank commits=0 — not dry_run, no no_changes.
	if out := terminalOutcome(TickOutcome{Status: TickCompleted, Commits: 0, FilesChanged: 0, MemoryKeys: got}); out != "committed" {
		t.Fatalf("terminalOutcome = %q, want committed", out)
	}
}

// TestSCHEDGAP17121_LifecycleRecordsSyncKeyArtifact drives the real completion
// write for the row's dagger-v2 shape (no session transcript at all, 7 key rows
// including the namespace marker): outcome=committed, error empty, memory_keys
// recorded on the row.
func TestSCHEDGAP17121_LifecycleRecordsSyncKeyArtifact(t *testing.T) {
	db := newTestDB(t)
	lt := NewLifecycleTracker(db)
	ctx := context.Background()

	if err := database.CreateProject(ctx, db, &database.Project{
		Name: "dagger-v2-sync", RepoURL: "https://example.com/dagger-v2", Workdir: t.TempDir(),
		Weight: 10, Priority: 5,
	}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	emptyStateDB(t)
	tickID := "dagger-v2-sync-2026-12-01-07-28-46"
	keyPaths := []string{
		"/sync/write-test-2026-12-01-0730Z",
		"/project/axiom/repo",
		"/project/axiom/status/2026-12-01-0730Z",
		"/project/axiom/scheduler-state-2026-12-01-0730Z",
		"/sync/axiom/last-success",
		"/sync/last-run",
		"/project/axiom/insights/2026-12-01-0734Z-gateway-unreachable-and-session-storage-busy",
	}
	rows := make([]struct{ ns, domain, key, dispatchToken string }, 0, len(keyPaths))
	for _, key := range keyPaths {
		rows = append(rows, struct{ ns, domain, key, dispatchToken string }{"axiom", "config", key, tickID})
	}
	mirrorFixture(t, rows)

	now := time.Now().UTC()
	if _, err := db.Exec(`INSERT INTO ticks (id, project_name, status, spawned_at, created_at)
		VALUES (?, 'dagger-v2-sync', 'running', ?, ?)`,
		tickID, now.Format(time.RFC3339), now.Format(time.RFC3339)); err != nil {
		t.Fatalf("seed tick: %v", err)
	}
	got := countTickMemoryKeys(tickID, "dagger-v2-sync", syncTickClock, syncTickClock.Add(10*time.Minute))
	if got != 7 {
		t.Fatalf("countTickMemoryKeys = %d, want 7 (the tick's persisted key rows)", got)
	}
	if err := lt.Complete(TickOutcome{
		SessionID:  "resp_d9d639676c7548b3961b6af396cf",
		TickID:     tickID,
		Project:    "dagger-v2-sync",
		Status:     TickCompleted,
		Started:    now.Add(-time.Minute),
		Finished:   now,
		Commits:    0,
		MemoryKeys: got,
	}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	var outcome, reason string
	var recorded int
	if err := db.QueryRow(`SELECT COALESCE(outcome,''), COALESCE(error,''), COALESCE(memory_keys,0)
		FROM ticks WHERE id = ?`, tickID).Scan(&outcome, &reason, &recorded); err != nil {
		t.Fatalf("read tick row: %v", err)
	}
	if outcome != "committed" {
		t.Fatalf("outcome = %q, want committed — 7 verified keys with 0 commits is not a no-op", outcome)
	}
	if reason != "" {
		t.Fatalf("error = %q, want empty — an artifact-bearing sync carries no no-artifact reason", reason)
	}
	if recorded != 7 {
		t.Fatalf("memory_keys = %d, want 7", recorded)
	}
}

// TestSCHEDGAP17121_NonSyncLaneUnchanged is leg 5: the SAME artifact signal on
// a foreman lane changes nothing. Foremen classify by git artifacts only.
func TestSCHEDGAP17121_NonSyncLaneUnchanged(t *testing.T) {
	db := newTestDB(t)
	lt := NewLifecycleTracker(db)
	ctx := context.Background()

	if err := database.CreateProject(ctx, db, &database.Project{
		Name: "consensus-foreman", RepoURL: "https://example.com/consensus", Workdir: t.TempDir(),
		Weight: 10, Priority: 5,
	}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	emptyStateDB(t)
	tickID := "consensus-foreman-2026-12-01-08-41-41"
	mirrorFixture(t, []struct{ ns, domain, key, dispatchToken string }{
		{"consensus", "config", "/sync/consensus/last-success", tickID},
		{"consensus", "event", "/project/consensus/repo", tickID},
	})

	if got := countTickMemoryKeys(tickID, "consensus-foreman", syncTickClock, syncTickClock.Add(15*time.Minute)); got != 0 {
		t.Fatalf("countTickMemoryKeys(foreman lane) = %d, want 0 — the sync-family legs must not reach a foreman", got)
	}

	now := time.Now().UTC()
	if _, err := db.Exec(`INSERT INTO ticks (id, project_name, status, spawned_at, created_at)
		VALUES (?, 'consensus-foreman', 'running', ?, ?)`,
		tickID, now.Format(time.RFC3339), now.Format(time.RFC3339)); err != nil {
		t.Fatalf("seed tick: %v", err)
	}
	if err := lt.Complete(TickOutcome{
		SessionID: "session-foreman", TickID: tickID, Project: "consensus-foreman",
		Status: TickCompleted, Started: now.Add(-time.Minute), Finished: now,
		Commits: 0, MemoryKeys: 0,
	}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	var outcome, reason string
	if err := db.QueryRow(`SELECT COALESCE(outcome,''), COALESCE(error,'') FROM ticks WHERE id = ?`, tickID).
		Scan(&outcome, &reason); err != nil {
		t.Fatalf("read tick row: %v", err)
	}
	if outcome != "dry_run" || reason != "no_changes" {
		t.Fatalf("foreman outcome = %q/%q, want dry_run/no_changes — git artifacts only", outcome, reason)
	}
}

// TestSCHEDGAP17121_NoChangeSyncStaysDryRun: the row's other binding
// condition. A sync tick that wrote no keys reads 0 from both legs and keeps
// the honest dry_run/no_changes verdict — the signal can only ADD artifacts.
func TestSCHEDGAP17121_NoChangeSyncStaysDryRun(t *testing.T) {
	db := newTestDB(t)
	lt := NewLifecycleTracker(db)
	ctx := context.Background()

	if err := database.CreateProject(ctx, db, &database.Project{
		Name: "lore-sync", RepoURL: "https://example.com/lore", Workdir: t.TempDir(),
		Weight: 10, Priority: 5,
	}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	emptyStateDB(t)
	root := filepath.Join(t.TempDir(), "empty-duckbrain")
	if err := os.MkdirAll(filepath.Join(root, "namespaces"), 0o755); err != nil {
		t.Fatalf("mkdir empty mirror: %v", err)
	}
	t.Setenv(duckbrainMirrorRootEnv, root)

	tickID := "lore-sync-2026-12-01-08-10-10"
	if got := countTickMemoryKeys(tickID, "lore-sync", syncTickClock, syncTickClock.Add(15*time.Minute)); got != 0 {
		t.Fatalf("countTickMemoryKeys = %d, want 0 — no rows, no transcript", got)
	}
	now := time.Now().UTC()
	if _, err := db.Exec(`INSERT INTO ticks (id, project_name, status, spawned_at, created_at)
		VALUES (?, 'lore-sync', 'running', ?, ?)`,
		tickID, now.Format(time.RFC3339), now.Format(time.RFC3339)); err != nil {
		t.Fatalf("seed tick: %v", err)
	}
	if err := lt.Complete(TickOutcome{
		SessionID: "session-nochange", TickID: tickID, Project: "lore-sync",
		Status: TickCompleted, Started: now.Add(-time.Minute), Finished: now,
		Commits: 0, MemoryKeys: 0,
	}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	var outcome, reason string
	if err := db.QueryRow(`SELECT COALESCE(outcome,''), COALESCE(error,'') FROM ticks WHERE id = ?`, tickID).
		Scan(&outcome, &reason); err != nil {
		t.Fatalf("read tick row: %v", err)
	}
	if outcome != "dry_run" || reason != "no_changes" {
		t.Fatalf("no-change sync outcome = %q/%q, want dry_run/no_changes", outcome, reason)
	}
}

// TestSCHEDGAP17121_ResolvesSessionByTitle pins the root-cause fix: the tick id
// lives in the session TITLE for api_server spawns (session_key is
// agent:main:api_server:dm:<uuid>), so the title route must resolve it — and
// the helper-script writes the family actually makes must be counted, while
// the legacy counter (no script rule, session_key only) still reads 0.
func TestSCHEDGAP17121_ResolvesSessionByTitle(t *testing.T) {
	tickID := "consensus-sync-2026-12-01-08-41-41"
	stateDB := filepath.Join(t.TempDir(), "state.db")
	sdb, err := sql.Open("sqlite", stateDB)
	if err != nil {
		t.Fatalf("open fixture state db: %v", err)
	}
	if _, err := sdb.Exec(`CREATE TABLE sessions (
		id TEXT PRIMARY KEY, source TEXT NOT NULL, session_key TEXT, title TEXT,
		display_name TEXT, started_at REAL NOT NULL, ended_at REAL,
		message_count INTEGER DEFAULT 0, tool_call_count INTEGER DEFAULT 0)`); err != nil {
		sdb.Close()
		t.Fatalf("create fixture sessions: %v", err)
	}
	if _, err := sdb.Exec(`CREATE TABLE messages (
		id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL,
		role TEXT NOT NULL, content TEXT, tool_calls TEXT, tool_name TEXT,
		timestamp REAL NOT NULL)`); err != nil {
		sdb.Close()
		t.Fatalf("create fixture messages: %v", err)
	}
	start := float64(syncTickClock.Unix())
	// The api_server shape: the key is NOT the tick id, the title is.
	if _, err := sdb.Exec(`INSERT INTO sessions
		(id, source, session_key, title, started_at, message_count, tool_call_count)
		VALUES ('sess-1', 'api_server', 'agent:main:api_server:dm:1b747ffc', ?, ?, 3, 3)`,
		"DuckBrain sync tick for "+tickID, start+3); err != nil {
		sdb.Close()
		t.Fatalf("seed session: %v", err)
	}
	// Two helper-script writes + one curl POST + one read-side probe.
	calls := []string{
		`[{"function":{"name":"terminal","arguments":"{\"command\":\"python3 http-post-memory.py consensus /sync/consensus/last-success event body.txt resp.json attrs.json\"}"}}]`,
		`[{"function":{"name":"terminal","arguments":"{\"command\":\"python3 duckbrain-verified-batch-writer.py consensus facts-plan.json facts-results.json\"}"}}]`,
		`[{"function":{"name":"terminal","arguments":"{\"command\":\"curl -sS -X POST http://localhost:3000/api/memories?namespace=consensus -d @row.json\"}"}}]`,
		`[{"function":{"name":"terminal","arguments":"{\"command\":\"python3 db-get-key.py consensus /sync/consensus/last-success out.json\"}"}}]`,
	}
	for i, raw := range calls {
		if _, err := sdb.Exec(`INSERT INTO messages (session_id, role, tool_calls, timestamp)
			VALUES ('sess-1', 'assistant', ?, ?)`, raw, start+float64(i)); err != nil {
			sdb.Close()
			t.Fatalf("seed assistant message: %v", err)
		}
	}
	sdb.Close()

	t.Setenv(hermesStateDBPathEnv, stateDB)
	// No mirror: the transcript leg is the one under test.
	t.Setenv(duckbrainMirrorRootEnv, filepath.Join(t.TempDir(), "absent"))

	// The legacy counter cannot see it — that is the measured 0 this row fixes.
	if got := countMemoryKeysInSession(tickID); got != 0 {
		t.Fatalf("legacy countMemoryKeysInSession = %d, want 0 (session_key is not the tick id)", got)
	}
	got := countTickMemoryKeys(tickID, "consensus-sync", syncTickClock, syncTickClock.Add(15*time.Minute))
	if got != 3 {
		t.Fatalf("countTickMemoryKeys = %d, want 3 (2 script writes + 1 curl POST; the read probe is not a write)", got)
	}
	ev := syncFamilyWriteEvidence(tickID, syncTickClock, syncTickClock.Add(15*time.Minute))
	if ev.Source != "session-transcript" {
		t.Fatalf("evidence source = %q, want session-transcript", ev.Source)
	}
	// Outside the sync family the same transcript yields nothing.
	if got := countTickMemoryKeys(tickID, "consensus-foreman", syncTickClock, syncTickClock.Add(15*time.Minute)); got != 0 {
		t.Fatalf("foreman count = %d, want 0", got)
	}
}

// TestSCHEDGAP17121_FamilyGateAndScriptRule pins the two classifiers the legs
// rest on.
func TestSCHEDGAP17121_FamilyGateAndScriptRule(t *testing.T) {
	for _, name := range []string{"consensus-sync", "lore-sync", "dagger-v2-sync", "code-factory-duckbrain-sync", "Consensus-Sync"} {
		if !isSyncFamilyLane(name) {
			t.Errorf("isSyncFamilyLane(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"", "sync", "consensus-foreman", "consensus-sync-qa", "consensus", "consensus-pm"} {
		if isSyncFamilyLane(name) {
			t.Errorf("isSyncFamilyLane(%q) = true, want false", name)
		}
	}

	writes := map[string]int{
		`{"command":"python3 http-post-memory.py consensus /sync/x config c.txt r.json a.json"}`:               1,
		`{"command":"python3 duckbrain-http.py post consensus /sync/x config c.txt"}`:                          1,
		`{"command":"python3 db-post-key.py consensus /project/x repo body.txt"}`:                              1,
		`{"command":"python3 duckbrain-verified-batch-writer.py lore run/facts-plan.json run/f-results.json"}`: 1,
	}
	for args, want := range writes {
		if got := countScriptMemoryWritesInArgs(args); got != want {
			t.Errorf("countScriptMemoryWritesInArgs(%q) = %d, want %d", args, got, want)
		}
	}
	notWrites := []string{
		`{"command":"python3 db-get-key.py consensus /sync/x out.json"}`,
		`{"command":"python3 duckbrain-http.py get consensus /sync/x 5"}`,
		`{"command":"python3 focused-sync-key-probe.py lore --read /sync/lore/last-success"}`,
		`{"command":"git status --short"}`,
	}
	for _, args := range notWrites {
		if got := countScriptMemoryWritesInArgs(args); got != 0 {
			t.Errorf("countScriptMemoryWritesInArgs(%q) = %d, want 0 (read-side / unrelated)", args, got)
		}
	}
}
