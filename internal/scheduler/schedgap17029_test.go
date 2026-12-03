package scheduler

import (
	"errors"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// SCHED-GAP-17029: the spawn path's completion measurement (deferral,
// tick-deadline, poll-loop guard, session-silence, builder-guard and stall
// bookings) measured project.Workdir blind. For the fleet's stand-in lanes —
// a non-git workspace whose product commits land in the repo_url local:
// checkout — that measurement is (0,0), and a pre-counted (0,0) is what
// lifecycle.Complete TRUSTS (it only re-measures an outcome that carries no
// count at all, and deferred rows are never re-measured). Real commit-and-push
// turns were therefore booked as no work.
//
// The seam under test is Spawner.measureProjectWindow, which resolves
// workdir-if-git else the repo_url checkout (resolveWorkdirOrDefault →
// resolveMeasureWorkdir) exactly like the completed path
// (measureGatewayWindow, SCHED-GAP-17044) and the failed/timeout settlement
// path (measureTerminalWindowForTick).

// measureWindowFixture sets up a real checkout holding one in-window commit
// and returns (repo, standin, start, end).
func measureWindowFixture(t *testing.T) (repo, standin string, start, end time.Time) {
	t.Helper()
	repo = makeTempGitRepo(t)
	standin = t.TempDir() // non-git: the stand-in lane workspace shape
	base := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	// Root commit BEFORE the window: git diff-tree prints nothing for a root
	// commit, so a fixture whose only commit is the in-window one reports
	// commits=1 but files=0.
	gitCommitAt(t, repo, "setup.go", "package setup", base)
	start = base.Add(time.Second)
	end = base.Add(2 * time.Second)
	gitCommitAt(t, repo, "work.go", "package work", start)
	return repo, standin, start, end
}

// TestSCHEDGAP17029_StandinMeasuresRepoURL is the primary arm: a stand-in
// workdir plus a resolvable local: repo_url measures the checkout, and the
// pre-fix shape (blind project.Workdir) is asserted side by side so the test
// fails against a regression back to the blind call.
func TestSCHEDGAP17029_StandinMeasuresRepoURL(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo, standin, start, end := measureWindowFixture(t)

	if c, f := countGitChanges(repo, start, end); c != 1 || f != 1 {
		t.Fatalf("fixture premise: checkout window = (%d,%d), want (1,1)", c, f)
	}

	db := newTestDB(t)
	mustCreateProject17044(t, db, "gap17029-standin", standin, "local:"+repo)
	s := &Spawner{db: db}

	project := PackedProject{Name: "gap17029-standin", Workdir: standin}

	// Pre-fix shape: the registered stand-in measured blind.
	oc, of := countGitChanges(project.Workdir, start, end)
	if oc != 0 || of != 0 {
		t.Errorf("pre-fix shape (blind stand-in measurement) = (%d,%d), want (0,0)", oc, of)
	}
	// The pre-fix shape is exactly the misclassification this row fixes: a
	// completed tick carrying it books dry_run even though the checkout holds
	// the commit.
	if got := terminalOutcome(TickOutcome{Status: TickCompleted, Commits: oc, FilesChanged: of}); got != "dry_run" {
		t.Errorf("pre-fix outcome = %q, want dry_run (the defect's verdict)", got)
	}

	// Post-fix shape: the spawn path's resolved measurement.
	c, f := s.measureProjectWindow(project, start, end)
	if c != 1 || f != 1 {
		t.Fatalf("measureProjectWindow = (%d,%d), want (1,1) measured from the repo_url checkout", c, f)
	}
	if got := terminalOutcome(TickOutcome{Status: TickCompleted, Commits: c, FilesChanged: f}); got != "committed" {
		t.Errorf("post-fix outcome = %q, want committed", got)
	}
}

// TestSCHEDGAP17029_GitWorkdirUnchanged is the no-regression arm: when the
// workdir IS a git checkout it wins over repo_url, and the numbers are
// identical to the pre-fix countGitChanges(workdir) call. The repo_url here
// points at a DIFFERENT checkout holding an in-window commit, so an
// accidental precedence flip (repo_url first) fails this test.
func TestSCHEDGAP17029_GitWorkdirUnchanged(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	workdir, _, start, end := measureWindowFixture(t)
	other, _, otherStart, otherEnd := measureWindowFixture(t)
	_ = other

	db := newTestDB(t)
	mustCreateProject17044(t, db, "gap17029-gitwd", workdir, "local:"+other)
	s := &Spawner{db: db}
	project := PackedProject{Name: "gap17029-gitwd", Workdir: workdir}

	wantC, wantF := countGitChanges(workdir, start, end)
	if wantC != 1 || wantF != 1 {
		t.Fatalf("fixture premise: workdir window = (%d,%d), want (1,1)", wantC, wantF)
	}
	gotC, gotF := s.measureProjectWindow(project, start, end)
	if gotC != wantC || gotF != wantF {
		t.Errorf("measureProjectWindow on a git workdir = (%d,%d), want (%d,%d) — the workdir must win over repo_url",
			gotC, gotF, wantC, wantF)
	}

	// Sanity: the repo_url checkout measures its own window, i.e. the two
	// shapes are genuinely different fixtures (not both empty).
	if c, f := countGitChanges(other, otherStart, otherEnd); c != 1 || f != 1 {
		t.Errorf("repo_url fixture window = (%d,%d), want (1,1)", c, f)
	}
}

// TestSCHEDGAP17029_UnresolvableStaysZero is the no-false-commit arm: with no
// measurable git repo anywhere, the seam keeps countGitChanges' documented
// (0,0) and the tick stays dry_run rather than borrowing commits from a
// neighbour. Each shape is a real fleet shape: a remote-scheme repo_url, a
// local: path that does not exist, a local: path that is not a git repo, and
// an unregistered project name.
func TestSCHEDGAP17029_UnresolvableStaysZero(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	db := newTestDB(t)
	s := &Spawner{db: db}

	notGit := t.TempDir()
	missing := filepath.Join(t.TempDir(), "does-not-exist")

	cases := []struct {
		name    string
		project string
		repoURL string
		skipRow bool
	}{
		{name: "remote-scheme-repo-url", project: "gap17029-remote", repoURL: "https://example.com/owner/repo.git"},
		{name: "missing-local-repo-url", project: "gap17029-missing", repoURL: "local:" + missing},
		{name: "non-git-local-repo-url", project: "gap17029-notgit", repoURL: "local:" + notGit},
		{name: "unregistered-project", project: "gap17029-absent", skipRow: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// A distinct workdir per case: the projects table refuses two
			// ENABLED rows sharing one workdir.
			workdir := t.TempDir()
			if !tc.skipRow {
				mustCreateProject17044(t, db, tc.project, workdir, tc.repoURL)
			}
			start := time.Now().Add(-time.Minute)
			end := time.Now()
			c, f := s.measureProjectWindow(PackedProject{Name: tc.project, Workdir: workdir}, start, end)
			if c != 0 || f != 0 {
				t.Fatalf("measureProjectWindow = (%d,%d), want (0,0) — nothing measurable must never fabricate a commit", c, f)
			}
			if got := terminalOutcome(TickOutcome{Status: TickCompleted, Commits: c, FilesChanged: f}); got != "dry_run" {
				t.Errorf("outcome = %q, want dry_run (no false committed)", got)
			}
		})
	}
}

// TestSCHEDGAP17029_DeferralCarriesResolvedCount pins the actual call site the
// row names: bookGatewayTransportDeferral (the SCHED-GAP-203 deferral booking,
// which lifecycle never re-measures) must carry the commits its stand-in lane
// landed in the repo_url checkout, not the blind (0,0).
func TestSCHEDGAP17029_DeferralCarriesResolvedCount(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	// A fixture whose commits straddle NOW: bookGatewayTransportDeferral
	// closes the window on the spawner's clock, so the in-window commit must
	// be dated relative to the wall clock, not to a fixed base date.
	repo := makeTempGitRepo(t)
	standin := t.TempDir()
	now := time.Now()
	gitCommitAt(t, repo, "setup.go", "package setup", now.Add(-2*time.Minute))
	gitCommitAt(t, repo, "work.go", "package work", now.Add(-time.Second))

	db := newTestDB(t)
	mustCreateProject17044(t, db, "gap17029-deferral", standin, "local:"+repo)
	s := &Spawner{db: db}

	// The window opens well before the fixture's in-window commit and closes
	// after it: the turn committed mid-stream, then the SSE stream died.
	project := PackedProject{Name: "gap17029-deferral", Workdir: standin}
	reqStart := now.Add(-5 * time.Second)
	booked := s.bookGatewayTransportDeferral(project, "gap17029-deferral-tick",
		errors.New("sse stream ended without a terminal event"), reqStart, "test-model", "test-provider", routerRate{})

	if booked == nil {
		t.Fatal("bookGatewayTransportDeferral returned nil")
	}
	if !booked.gwFailCounted {
		t.Error("gwFailCounted = false, want true (the deferral carries a pre-count)")
	}
	if booked.gwFailCommits < 1 || booked.gwFailFiles < 1 {
		t.Errorf("deferral pre-count = (%d commits, %d files), want >= 1 — the workload must be booked on the repo_url checkout",
			booked.gwFailCommits, booked.gwFailFiles)
	}
	if booked.workdir != standin {
		t.Errorf("booked.workdir = %q, want the registered stand-in %q (measurement resolution must not move the spawn target)",
			booked.workdir, standin)
	}
}
