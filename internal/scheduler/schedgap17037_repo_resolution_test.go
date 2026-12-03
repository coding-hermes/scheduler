package scheduler

// SCHED-GAP-17037 resolver-contract tests. These drive resolveTickRepo
// directly and therefore cannot exist at the parent commit (the helper is
// new); the behavioural red proof lives in schedgap17037_probe_repo_test.go,
// which is written against the pre-existing probeProjectRecovery form.

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestSCHEDGAP17037_ResolveTickRepoFallbackOrder pins the helper's API
// contract: session repo first, git workdir second, local: repo_url third,
// and an explicit no-repo result otherwise.
func TestSCHEDGAP17037_ResolveTickRepoFallbackOrder(t *testing.T) {
	db := newTestDB(t)

	t.Run("session wins", func(t *testing.T) {
		standin := t.TempDir()
		const project = "gap17037-order-session"
		const tickID = "gap17037-order-session-tick"
		sched16936Project(t, db, project, standin)
		sessionRepo := sched16936GitRepo(t)
		t.Setenv(hermesStateDBPathEnv, sched17037StateDB(t, tickID, sessionRepo, ""))
		res := resolveTickRepo(db, project, tickID, standin)
		if !res.ok() || res.Dir != sessionRepo || res.Source != repoSourceSession {
			t.Fatalf("resolution = %+v, want session repo %q source=%q", res, sessionRepo, repoSourceSession)
		}
	})

	t.Run("git workdir fallback", func(t *testing.T) {
		workdir := sched16936GitRepo(t)
		const project = "gap17037-order-workdir"
		const tickID = "gap17037-order-workdir-tick"
		sched16936Project(t, db, project, workdir)
		t.Setenv(hermesStateDBPathEnv, filepath.Join(t.TempDir(), "missing.db"))
		res := resolveTickRepo(db, project, tickID, workdir)
		if !res.ok() || res.Dir != workdir || res.Source != repoSourceWorkdir {
			t.Fatalf("resolution = %+v, want workdir %q source=%q", res, workdir, repoSourceWorkdir)
		}
	})

	t.Run("local repo_url fallback", func(t *testing.T) {
		repo := sched16936GitRepo(t)
		const project = "gap17037-order-local"
		const tickID = "gap17037-order-local-tick"
		if _, err := db.Exec(
			`INSERT INTO projects (name, repo_url, workdir, enabled, cooldown_s, created_at, updated_at)
			 VALUES (?, ?, ?, 1, 900, datetime('now'), datetime('now'))`,
			project, "local:"+repo, t.TempDir(),
		); err != nil {
			t.Fatalf("create local-repo project: %v", err)
		}
		t.Setenv(hermesStateDBPathEnv, filepath.Join(t.TempDir(), "missing.db"))
		res := resolveTickRepo(db, project, tickID, "")
		if !res.ok() || res.Dir != repo || res.Source != repoSourceRepoURL {
			t.Fatalf("resolution = %+v, want repo_url checkout %q source=%q", res, repo, repoSourceRepoURL)
		}
	})

	t.Run("no repo refuses", func(t *testing.T) {
		const project = "gap17037-order-none"
		const tickID = "gap17037-order-none-tick"
		sched16936Project(t, db, project, t.TempDir())
		t.Setenv(hermesStateDBPathEnv, filepath.Join(t.TempDir(), "missing.db"))
		res := resolveTickRepo(db, project, tickID, "")
		if res.ok() || res.Dir != "" {
			t.Fatalf("resolution = %+v, want an explicit no-repo result", res)
		}
		if !strings.Contains(res.Detail, "not a git checkout") {
			t.Errorf("detail = %q, want it to name the non-git workdir refusal", res.Detail)
		}
	})
}

// TestSCHEDGAP17037_SessionReportedRepoReadsCwdFallback pins the secondary
// signal: when sessions.git_repo_root is empty but cwd is a git root (old rows
// before the metadata backfill), the resolver still finds the repo.
func TestSCHEDGAP17037_SessionReportedRepoReadsCwdFallback(t *testing.T) {
	repo := sched16936GitRepo(t)
	t.Setenv(hermesStateDBPathEnv, sched17037StateDB(t, "tick-cwd-fallback", "", repo))
	dir, detail := sessionReportedRepo(nil, "tick-cwd-fallback")
	if dir != repo {
		t.Fatalf("sessionReportedRepo = %q (%s), want %q from sessions.cwd", dir, detail, repo)
	}
}
