package scheduler

// SCHED-GAP-17034 ARM1: the exec completion path's git-work observer measured
// st.cmd.Dir blind (the pre-fix gitWorkDelta(st.cmd.Dir, ...) call in Wait).
// When the lane's registered workdir is a stand-in scratch dir the observer
// read scratch while the tick's real commits landed in the TARGET repo the
// lane actually commits to — the repo_url local: checkout, or the
// session-reported root. SpecLang-docs ticks closed dry_run with commits=0
// while six commits landed in /home/kara/speclang inside the same window
// (2026-11-20 evidence).
//
// The fix routes the measurement through SpawnedTick.measureExecGitDelta →
// resolveWorkdirForTickOrDefault (the SCHED-GAP-17045 push site's seam) and
// these tests pin it. Every fixture builds real temp git repos with t.TempDir
// and pinned committer dates — no external host state is consulted: the
// agent-state DB path is pointed at a per-test fixture (the SCHED-GAP-17037
// pattern) or at a file that does not exist.

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// gap17034WindowFixture builds a real git repo holding one PRE-window setup
// commit (a root commit diff-trees to zero files, so the in-window arm is the
// only file the window can report) and one IN-window commit. Returns the repo
// path, both full SHAs, and the window [start, end].
func gap17034WindowFixture(t *testing.T) (repo, setupSHA, workSHA string, start, end time.Time) {
	t.Helper()
	repo = makeTempGitRepo(t)
	base := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	gitCommitAt(t, repo, "setup.go", "package setup", base)
	setupSHA = gap17034Head(t, repo)
	start = base.Add(time.Second)
	gitCommitAt(t, repo, "work.go", "package work", start)
	workSHA = gap17034Head(t, repo)
	end = base.Add(2 * time.Second)
	return repo, setupSHA, workSHA, start, end
}

// gap17034Head returns HEAD's full sha in repo.
func gap17034Head(t *testing.T, repo string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", repo, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatalf("rev-parse HEAD in %s: %v", repo, err)
	}
	return strings.TrimSpace(string(out))
}

// gap17034WindowSHAs lists the full shas repo's all-refs [start, end] window
// holds — the same query shape the measurement (gitAllRefsCommitCountSince /
// gitCommitCountInWindow) counts with, so the assertions compare the
// measurement against the TARGET repo's own bookkeeping instead of trusting a
// bare count.
func gap17034WindowSHAs(t *testing.T, repo string, start, end time.Time) []string {
	t.Helper()
	out, err := exec.Command("git", "-C", repo, "rev-list", "--all",
		"--since="+start.UTC().Format(time.RFC3339),
		"--until="+end.UTC().Format(time.RFC3339)).Output()
	if err != nil {
		t.Fatalf("rev-list window in %s: %v", repo, err)
	}
	var shas []string
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			shas = append(shas, line)
		}
	}
	return shas
}

// gap17034AssertWindowCommit asserts the measured count equals the number of
// shas the target's window holds and that wantSHA is one of them: the counted
// commits provably come from the TARGET repo, not from scratch.
func gap17034AssertWindowCommit(t *testing.T, target, wantSHA string, start, end time.Time, measured int) {
	t.Helper()
	shas := gap17034WindowSHAs(t, target, start, end)
	if len(shas) != measured {
		t.Fatalf("target %s window holds %d commits (%v), measurement reported %d",
			target, len(shas), shas, measured)
	}
	for _, sha := range shas {
		if sha == wantSHA {
			return
		}
	}
	t.Fatalf("target window %v does not contain the in-window commit %s", shas, wantSHA)
}

// TestSCHEDGAP17034_StandinScratchMeasuresTargetRepoURL is the row's primary
// shape: the registered workdir is a non-committing stand-in scratch dir
// (deliberately NOT a git repo — nothing in it can commit), and repo_url names
// the real target repo that received a commit inside the tick window. The
// spawn-time baseline for such a lane is the -1 "no baseline" sentinel (the
// pre-fix observer stamped -1/-1 there and lifecycle read that as dry_run);
// post-fix the measurement must resolve the seam to the repo_url checkout and
// report the TARGET's commit count/SHAs.
func TestSCHEDGAP17034_StandinScratchMeasuresTargetRepoURL(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	// No external host state: no session can resolve, so the seam must reach
	// the target through the repo_url arm.
	t.Setenv(hermesStateDBPathEnv, filepath.Join(t.TempDir(), "absent-state.db"))

	target, _, workSHA, start, end := gap17034WindowFixture(t)
	scratch := t.TempDir() // the stand-in: not a git repo, cannot commit

	db := newTestDB(t)
	mustCreateProject17044(t, db, "gap17034-standin", scratch, "local:"+target)
	const (
		project = "gap17034-standin"
		tickID  = "gap17034-standin-2026-12-02-09-00-00"
	)

	// Premise guards: the scratch is non-git and the seam resolves it to the
	// repo_url target.
	if isGitWorkdir(scratch) {
		t.Fatalf("fixture premise broken: stand-in scratch %q is a git workdir", scratch)
	}
	if got := resolveWorkdirForTickOrDefault(db, project, tickID, scratch); got != target {
		t.Fatalf("seam resolved %q, want the repo_url target %q", got, target)
	}

	// The exec tick's real spawn-time shape for a non-git workdir:
	// gitBaseline(scratch) failed, so preHead is empty and preCommits is -1.
	st := &SpawnedTick{
		TickID:     tickID,
		Project:    project,
		Started:    start,
		cmd:        &exec.Cmd{Dir: scratch},
		preHead:    "",
		preCommits: -1,
		spawner:    &Spawner{db: db},
	}

	c, f, err := st.measureExecGitDelta(end)
	if err != nil {
		t.Fatalf("measureExecGitDelta = err %v, want the TARGET repo's window", err)
	}
	if c != 1 || f != 1 {
		t.Fatalf("measureExecGitDelta = (%d,%d), want (1,1) measured from the repo_url target", c, f)
	}
	// SHA provenance: the window the measurement counted holds exactly the
	// TARGET repo's in-window commit — the scratch holds none.
	gap17034AssertWindowCommit(t, target, workSHA, start, end, c)

	// The defect's verdict, side by side: a stand-in lane measured blind is
	// unmeasurable (-1/-1), which terminalOutcome reads as dry_run — exactly
	// how the SpecLang-docs ticks closed while the target held the commits.
	if got := terminalOutcome(TickOutcome{Status: TickCompleted, Commits: -1, FilesChanged: -1}); got != "dry_run" {
		t.Errorf("pre-fix outcome = %q, want dry_run (the defect's verdict)", got)
	}
	if got := terminalOutcome(TickOutcome{Status: TickCompleted, Commits: c, FilesChanged: f}); got != "committed" {
		t.Errorf("post-fix outcome = %q, want committed", got)
	}
}

// TestSCHEDGAP17034_GitScratchBaselineMeasuresSessionTarget is the scratch-git
// shape: the lane workdir is a NON-committing scratch GIT repo — it carries a
// usable spawn baseline (so the pre-fix observer booked a clean (0,0)
// dry_run from it) but receives no commits — while the tick's session reports
// the TARGET repo that received the in-window commits. The seam must prefer
// the session repo over the git scratch (resolveTickRepo arm 1) and the
// measurement must come from the TARGET.
func TestSCHEDGAP17034_GitScratchBaselineMeasuresSessionTarget(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	target, _, workSHA, start, end := gap17034WindowFixture(t)
	scratch := makeTempGitRepo(t)
	gitCommitAt(t, scratch, "scratch.txt", "scratch", start.Add(-time.Second)) // baseline only; no in-window commits
	scratchHead, scratchTotal := gitBaseline(scratch)
	if scratchHead == "" || scratchTotal != 1 {
		t.Fatalf("fixture premise: scratch baseline = (%q, %d), want a usable 1-commit baseline", scratchHead, scratchTotal)
	}

	db := newTestDB(t)
	mustCreateProject17044(t, db, "gap17034-gitscratch", scratch, "local:"+target)
	const (
		project = "gap17034-gitscratch"
		tickID  = "gap17034-gitscratch-2026-12-02-09-00-01"
	)
	// The tick's session ran in the TARGET repo and reported it (per-test
	// state DB fixture — no external host state).
	t.Setenv(hermesStateDBPathEnv, sched17037StateDB(t, tickID, target, target))

	// Premise: the seam prefers the session-reported repo over the git scratch.
	if got := resolveWorkdirForTickOrDefault(db, project, tickID, scratch); got != target {
		t.Fatalf("seam resolved %q, want the session-reported target %q over the git scratch", got, target)
	}

	// The defect's exact pre-fix verdict: the scratch delta books a clean
	// (0,0) with no error — commits=0 dry_run — while the target holds the
	// commit.
	pc, pf, perr := gitWorkDelta(scratch, scratchHead, scratchTotal, start)
	if perr != nil || pc != 0 || pf != 0 {
		t.Fatalf("pre-fix scratch delta = (%d,%d,%v), want the honest-looking (0,0) nil", pc, pf, perr)
	}
	if got := terminalOutcome(TickOutcome{Status: TickCompleted, Commits: pc, FilesChanged: pf}); got != "dry_run" {
		t.Errorf("pre-fix outcome = %q, want dry_run (commits=0 — the defect's verdict)", got)
	}

	// Spawn-time state the git scratch produces: usable baseline, window
	// anchored (gitWindowStart is set whenever preCommits >= 0).
	st := &SpawnedTick{
		TickID:         tickID,
		Project:        project,
		Started:        start,
		cmd:            &exec.Cmd{Dir: scratch},
		preHead:        scratchHead,
		preCommits:     scratchTotal,
		gitWindowStart: start,
		spawner:        &Spawner{db: db},
	}

	c, f, err := st.measureExecGitDelta(end)
	if err != nil {
		t.Fatalf("measureExecGitDelta = err %v, want the TARGET repo's window", err)
	}
	if c != 1 || f != 1 {
		t.Fatalf("measureExecGitDelta = (%d,%d), want (1,1) from the session-reported target", c, f)
	}
	gap17034AssertWindowCommit(t, target, workSHA, start, end, c)
	if got := terminalOutcome(TickOutcome{Status: TickCompleted, Commits: c, FilesChanged: f}); got != "committed" {
		t.Errorf("post-fix outcome = %q, want committed", got)
	}
}

// TestSCHEDGAP17034_GitWorkdirLegacyDeltaUnchanged is the no-regression arm:
// when the registered workdir IS the git checkout the tick ran in, resolution
// must keep it (workdir wins over repo_url — the SCHED-GAP-17029 pinned
// precedence) and the measurement must equal the legacy gitWorkDelta numbers
// byte for byte.
func TestSCHEDGAP17034_GitWorkdirLegacyDeltaUnchanged(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	t.Setenv(hermesStateDBPathEnv, filepath.Join(t.TempDir(), "absent-state.db"))

	workdir, setupSHA, _, start, end := gap17034WindowFixture(t)
	decoy, _, _, decoyStart, _ := gap17034WindowFixture(t)
	// Two in-window commits in the decoy, so a resolution flip to repo_url
	// would report (2,·) and fail the (1,·) assertion below.
	gitCommitAt(t, decoy, "decoy2.go", "package decoy2", decoyStart.Add(time.Second))

	db := newTestDB(t)
	mustCreateProject17044(t, db, "gap17034-gitwd", workdir, "local:"+decoy)
	const (
		project = "gap17034-gitwd"
		tickID  = "gap17034-gitwd-2026-12-02-09-00-02"
	)
	if got := resolveWorkdirForTickOrDefault(db, project, tickID, workdir); got != workdir {
		t.Fatalf("seam resolved %q, want the git workdir itself %q (workdir must win over repo_url)", got, workdir)
	}

	st := &SpawnedTick{
		TickID:         tickID,
		Project:        project,
		Started:        start,
		cmd:            &exec.Cmd{Dir: workdir},
		preHead:        setupSHA,
		preCommits:     1,
		gitWindowStart: start,
		spawner:        &Spawner{db: db},
	}

	wantC, wantF, wantErr := gitWorkDelta(workdir, setupSHA, 1, start)
	gotC, gotF, gotErr := st.measureExecGitDelta(end)
	if (wantErr != nil) != (gotErr != nil) || gotC != wantC || gotF != wantF {
		t.Errorf("measureExecGitDelta = (%d,%d,%v), want the legacy gitWorkDelta numbers (%d,%d,%v)",
			gotC, gotF, gotErr, wantC, wantF, wantErr)
	}
	if gotC != 1 || gotF != 1 {
		t.Errorf("legacy delta = (%d,%d), want (1,1) from the tick's own workdir", gotC, gotF)
	}
}

// TestSCHEDGAP17034_UnresolvableStaysUnmeasured is the no-false-commit arm:
// when nothing is resolvable (a remote-scheme repo_url, or a local: repo_url
// that is not a git repo) the seam keeps the registered workdir, the missing
// baseline surfaces as an error, and the caller stamps the -1/-1 unmeasured
// sentinel — never a fabricated count.
func TestSCHEDGAP17034_UnresolvableStaysUnmeasured(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	t.Setenv(hermesStateDBPathEnv, filepath.Join(t.TempDir(), "absent-state.db"))
	db := newTestDB(t)
	s := &Spawner{db: db}

	notGit := t.TempDir()
	cases := []struct {
		name    string
		project string
		repoURL string
	}{
		{name: "remote-scheme-repo-url", project: "gap17034-remote", repoURL: "https://example.com/owner/repo.git"},
		{name: "non-git-local-repo-url", project: "gap17034-notgit", repoURL: "local:" + notGit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// A distinct workdir per case: the projects table refuses two
			// ENABLED rows sharing one workdir.
			workdir := t.TempDir()
			mustCreateProject17044(t, db, tc.project, workdir, tc.repoURL)
			st := &SpawnedTick{
				TickID:     tc.project + "-2026-12-02-09-00-03",
				Project:    tc.project,
				Started:    time.Now().Add(-time.Minute),
				cmd:        &exec.Cmd{Dir: workdir},
				preHead:    "",
				preCommits: -1,
				spawner:    s,
			}
			c, f, err := st.measureExecGitDelta(time.Now())
			if err == nil {
				t.Fatalf("measureExecGitDelta = (%d,%d,nil), want an error the caller stamps -1/-1 from", c, f)
			}
			// Stamped outcome: dry_run with the -1 unknown, never a
			// fabricated committed/dry zero.
			if got := terminalOutcome(TickOutcome{Status: TickCompleted, Commits: -1, FilesChanged: -1}); got != "dry_run" {
				t.Errorf("stamped outcome = %q, want dry_run (honest unknown)", got)
			}
		})
	}
}
