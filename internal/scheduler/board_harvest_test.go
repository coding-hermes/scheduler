package scheduler_test

import (
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coding-hermes/scheduler/internal/database"
	"github.com/coding-hermes/scheduler/internal/scheduler"
)

// SCHED-GAP-17041 regression: a lane tick that appends board rows and then
// FAILS must not leave them only in the working tree. The 2026-11-24
// counter-example: the review lane's tick appended two rows, exited failed
// (gateway 502), and the committed tree read 962 rows against 964 on disk for
// 32 minutes until a separate steward pass committed them.
//
// These tests run the real lifecycle finalization (lifecycle.Complete) against
// a real throwaway git repo with a local bare remote — no live services, no
// credentials.

// gitOut runs a git command in dir and returns combined output; it fails the
// test when the command itself errors (exit status carried in errOut callers
// that need it).
func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return string(out)
}

// gitOutAllowFail runs a git command whose failure is part of the assertion.
func gitOutAllowFail(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// newBoardRepo creates a throwaway git repo with one committed board row and
// a local bare `origin` it is pushed to, so the committed-tree read
// (`git show origin/main:<board>`) can be asserted without any network.
func newBoardRepo(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	origin := filepath.Join(base, "origin.git")
	gitOut(t, base, "init", "--bare", "-q", "-b", "main", filepath.Base(origin))
	gitOut(t, base, "clone", "-q", filepath.Base(origin), filepath.Base(repo))
	runGitTest := func(dir string, args ...string) { gitOut(t, dir, args...) }
	runGitTest(repo, "config", "user.email", "test@example.com")
	runGitTest(repo, "config", "user.name", "Test")
	writeBoardRows(t, repo, "row-1")
	runGitTest(repo, "add", ".coding-hermes/board/tasks.jsonl")
	runGitTest(repo, "commit", "-q", "-m", "initial board")
	runGitTest(repo, "push", "-q", "-u", "origin", "main")
	return repo
}

func writeBoardRows(t *testing.T, repo string, rows ...string) {
	t.Helper()
	boardDir := filepath.Join(repo, ".coding-hermes", "board")
	if err := os.MkdirAll(boardDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, r := range rows {
		b.WriteString(`{"id": "` + r + `", "status": "pending"}` + "\n")
	}
	if err := os.WriteFile(filepath.Join(boardDir, "tasks.jsonl"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

// appendBoardRow appends one row to the on-disk board WITHOUT committing —
// the stranded shape the counter-example tick left behind.
func appendBoardRow(t *testing.T, repo, row string) {
	t.Helper()
	p := filepath.Join(repo, ".coding-hermes", "board", "tasks.jsonl")
	existing, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, append(existing, []byte(`{"id": "`+row+`", "status": "pending"}`+"\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
}

// boardStatusOutput is the AC's gate arm read 1.
func boardStatusOutput(t *testing.T, repo string) string {
	t.Helper()
	out, err := gitOutAllowFail(t, repo, "status", "--porcelain", "--", ".coding-hermes/board/")
	if err != nil {
		t.Fatalf("git status board probe failed: %v\n%s", err, out)
	}
	return strings.TrimSpace(out)
}

// boardRowCountFrom is the AC's gate arm read 2, parameterized over the ref:
// it counts committed rows in <ref>:<board file> and separately the on-disk
// count, returning both so callers assert equality.
func boardRowCountFrom(t *testing.T, repo, ref string) (committed, onDisk int) {
	t.Helper()
	out, err := gitOutAllowFail(t, repo, "show", ref+":.coding-hermes/board/tasks.jsonl")
	if err != nil {
		t.Fatalf("git show %s board failed: %v\n%s", ref, err, out)
	}
	committed = strings.Count(out, "\n")
	if !strings.HasSuffix(out, "\n") {
		committed++
	}
	data, err := os.ReadFile(filepath.Join(repo, ".coding-hermes", "board", "tasks.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	onDisk = strings.Count(string(data), "\n")
	return committed, onDisk
}

func mustCreateBoardProject(t *testing.T, db *sql.DB, name, workdir string) {
	t.Helper()
	p := &database.Project{
		Name:      name,
		RepoURL:   "local:" + workdir,
		Workdir:   workdir,
		Weight:    10,
		Priority:  5,
		CooldownS: 0,
		DecayRate: 1.0,
		Model:     "test-model",
		Provider:  "test-provider",
		Enabled:   true,
	}
	if err := database.CreateProject(context.Background(), db, p); err != nil {
		t.Fatalf("CreateProject %s: %v", name, err)
	}
}

func completeTestTick(t *testing.T, lt *scheduler.LifecycleTracker, project, tickID string, status scheduler.TickStatus) {
	t.Helper()
	now := time.Now().UTC()
	err := lt.Complete(scheduler.TickOutcome{
		TickID:   tickID,
		Project:  project,
		Started:  now.Add(-time.Minute),
		Finished: now,
		Status:   status,
		ExitCode: -1,
		Error:    "gateway HTTP 502",
	})
	if err != nil {
		t.Fatalf("Complete(%s): %v", status, err)
	}
}

// TestComplete_FailedTickHarvestsStrandedBoardRows is the counter-example
// shape: a lane appends rows, the tick fails, and the rows must be committed
// AND pushed by finalization — committed-tree count equals on-disk count.
func TestComplete_FailedTickHarvestsStrandedBoardRows(t *testing.T) {
	repo := newBoardRepo(t)
	db := newTestDB(t)
	mustCreateBoardProject(t, db, "boardharv", repo)
	lt := scheduler.NewLifecycleTracker(db)

	tickID := "boardharv-2026-11-24-15-44-00"
	if err := lt.Enqueue("boardharv", tickID); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if err := lt.StartRunning(tickID); err != nil {
		t.Fatalf("StartRunning: %v", err)
	}

	// The lane appends two rows, then the tick dies (gateway 502).
	appendBoardRow(t, repo, "row-2")
	appendBoardRow(t, repo, "row-3")

	completeTestTick(t, lt, "boardharv", tickID, scheduler.TickFailed)

	// Gate arm 1: the board dir is clean in the working tree.
	if out := boardStatusOutput(t, repo); out != "" {
		t.Errorf("board dir dirty after failed tick finalization:\n%s", out)
	}
	// Gate arm 2: committed rows (HEAD and origin/main) equal on-disk rows.
	for _, ref := range []string{"HEAD", "origin/main"} {
		committed, onDisk := boardRowCountFrom(t, repo, ref)
		if committed != onDisk {
			t.Errorf("ref %s: committed rows %d != on-disk rows %d (SCHED-GAP-17041 strand)", ref, committed, onDisk)
		}
		if committed != 3 {
			t.Errorf("ref %s: committed rows = %d, want 3 (1 initial + 2 appended)", ref, committed)
		}
	}
	// The finalization still booked the failure.
	if got := getTickStatus(t, db, tickID); got != database.StatusFailed {
		t.Errorf("after Complete status = %q, want failed (harvest must never mask the verdict)", got)
	}
}

// TestComplete_CompletedTickHarvestsStrandedBoardRows: the same strand shape
// on the completed path — a dry-but-row-appending tick leaves the board clean.
func TestComplete_CompletedTickHarvestsStrandedBoardRows(t *testing.T) {
	repo := newBoardRepo(t)
	db := newTestDB(t)
	mustCreateBoardProject(t, db, "boardharv2", repo)
	lt := scheduler.NewLifecycleTracker(db)

	tickID := "boardharv2-2026-11-24-15-44-00"
	if err := lt.Enqueue("boardharv2", tickID); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if err := lt.StartRunning(tickID); err != nil {
		t.Fatalf("StartRunning: %v", err)
	}
	appendBoardRow(t, repo, "row-2")

	completeTestTick(t, lt, "boardharv2", tickID, scheduler.TickCompleted)

	if out := boardStatusOutput(t, repo); out != "" {
		t.Errorf("board dir dirty after completed tick finalization:\n%s", out)
	}
	committed, onDisk := boardRowCountFrom(t, repo, "origin/main")
	if committed != onDisk || committed != 2 {
		t.Errorf("origin/main rows = %d, on-disk = %d, want 2 committed", committed, onDisk)
	}
}

// TestComplete_CleanBoardHarvestIsANoOp: a tick that appended nothing mints no
// empty harvest commit and no push.
func TestComplete_CleanBoardHarvestIsANoOp(t *testing.T) {
	repo := newBoardRepo(t)
	db := newTestDB(t)
	mustCreateBoardProject(t, db, "boardharv3", repo)
	lt := scheduler.NewLifecycleTracker(db)

	before := strings.TrimSpace(gitOut(t, repo, "rev-list", "--count", "HEAD"))
	tickID := "boardharv3-2026-11-24-15-44-00"
	if err := lt.Enqueue("boardharv3", tickID); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if err := lt.StartRunning(tickID); err != nil {
		t.Fatalf("StartRunning: %v", err)
	}
	completeTestTick(t, lt, "boardharv3", tickID, scheduler.TickFailed)

	after := strings.TrimSpace(gitOut(t, repo, "rev-list", "--count", "HEAD"))
	if before != after {
		t.Errorf("clean-board finalization minted a commit: HEAD count %s -> %s", before, after)
	}
}

// TestComplete_HarvestDoesNotSweepStagedCodeFiles: the harvest is pathspec-
// limited to .coding-hermes/board/ — a sibling's staged CODE file must stay
// staged and uncommitted, and the harvest commit must carry only board paths.
func TestComplete_HarvestDoesNotSweepStagedCodeFiles(t *testing.T) {
	repo := newBoardRepo(t)
	codeFile := filepath.Join(repo, "main.go")
	if err := os.WriteFile(codeFile, []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOut(t, repo, "add", "main.go")

	db := newTestDB(t)
	mustCreateBoardProject(t, db, "boardharv4", repo)
	lt := scheduler.NewLifecycleTracker(db)

	tickID := "boardharv4-2026-11-24-15-44-00"
	if err := lt.Enqueue("boardharv4", tickID); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if err := lt.StartRunning(tickID); err != nil {
		t.Fatalf("StartRunning: %v", err)
	}
	appendBoardRow(t, repo, "row-2")

	completeTestTick(t, lt, "boardharv4", tickID, scheduler.TickFailed)

	names := strings.TrimSpace(gitOut(t, repo, "show", "--name-only", "--format=", "HEAD"))
	if names != ".coding-hermes/board/tasks.jsonl" {
		t.Errorf("harvest commit touched files outside the board dir:\n%s", names)
	}
	// The sibling's staged code file is still staged, still uncommitted.
	staged := strings.TrimSpace(gitOut(t, repo, "diff", "--cached", "--name-only"))
	if staged != "main.go" {
		t.Errorf("staged code file swept or lost; staged set now:\n%s", staged)
	}
	if out := boardStatusOutput(t, repo); out != "" {
		t.Errorf("board dir dirty after harvest:\n%s", out)
	}
}

// TestComplete_DeferredTickDoesNotHarvest: deferred is not a termination the
// lane saw — the sweep deliberately leaves those rows alone.
func TestComplete_DeferredTickDoesNotHarvest(t *testing.T) {
	repo := newBoardRepo(t)
	db := newTestDB(t)
	mustCreateBoardProject(t, db, "boardharv5", repo)
	lt := scheduler.NewLifecycleTracker(db)

	tickID := "boardharv5-2026-11-24-15-44-00"
	if err := lt.Enqueue("boardharv5", tickID); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if err := lt.StartRunning(tickID); err != nil {
		t.Fatalf("StartRunning: %v", err)
	}
	appendBoardRow(t, repo, "row-2")

	completeTestTick(t, lt, "boardharv5", tickID, scheduler.TickDeferred)

	if out := boardStatusOutput(t, repo); out == "" {
		t.Error("deferred tick finalization harvested the board; want rows left untouched")
	}
}
