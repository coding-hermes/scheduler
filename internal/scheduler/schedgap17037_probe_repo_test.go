package scheduler

// SCHED-GAP-17037 red/green acceptance: a lane whose registered workdir is a
// NON-git stand-in directory must have its recovery probe read the git repo the
// tick's session reported, not the stand-in.
//
// The red proof at the parent commit (66a9dbec) is behavioural, not a compile
// error: this file is written against the EXISTING three-argument
// probeProjectRecovery form, so it builds there and fails because the old
// implementation probes projectWorkdirColumn (the stand-in) and books
// not_probed. After the fix the same test passes because the probe resolves
// the session row in the fixture agent state database.

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// sched17037StateDB builds a minimal read-only agent state database holding one
// gateway session row for tickID. It is the fixture the scheduler's
// session-reported-repo lookup reads; no test touches the developer's real
// ~/.hermes/state.db because the path is redirected via hermesStateDBPathEnv.
func sched17037StateDB(t *testing.T, tickID, gitRepoRoot, cwd string) string {
	t.Helper()
	return sched17037StateDBSession(t, "session-"+tickID, tickID, gitRepoRoot, cwd)
}

// sched17037StateDBSession seeds one sessions row with explicit id/session_key:
// current Hermes builds index the row by the gateway trace's session id and
// keep the tick id out of session_key, so both lookup paths need coverage.
func sched17037StateDBSession(t *testing.T, sessionID, sessionKey, gitRepoRoot, cwd string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open fixture state db: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE sessions (
		id TEXT PRIMARY KEY,
		source TEXT NOT NULL,
		session_key TEXT,
		started_at REAL NOT NULL,
		git_repo_root TEXT,
		cwd TEXT
	)`); err != nil {
		db.Close()
		t.Fatalf("create fixture sessions: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO sessions (id, source, session_key, started_at, git_repo_root, cwd)
		 VALUES (?, 'cli', ?, ?, ?, ?)`,
		sessionID, sessionKey, float64(time.Now().UnixNano())/1e9, gitRepoRoot, cwd,
	); err != nil {
		db.Close()
		t.Fatalf("seed fixture session: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close fixture state db: %v", err)
	}
	return path
}

// sched17037Tick inserts the tick row the three-argument probe form uses to
// find the tick id (and hence the gateway session_key).
func sched17037Tick(t *testing.T, db *sql.DB, project, tickID string, spawned time.Time) {
	t.Helper()
	sched17037TickWithTrace(t, db, project, tickID, spawned, "")
}

// sched17037TickWithTrace also stores the gateway trace that carries the
// durable Hermes sessions.id current builds report.
func sched17037TickWithTrace(t *testing.T, db *sql.DB, project, tickID string, spawned time.Time, trace string) {
	t.Helper()
	if _, err := db.Exec(
		`INSERT INTO ticks (id, project_name, status, pid, spawned_at, created_at, gateway_trace)
		 VALUES (?, ?, 'completed', 0, ?, ?, ?)`,
		tickID, project, spawned.Format(time.RFC3339), spawned.Format(time.RFC3339), trace,
	); err != nil {
		t.Fatalf("seed tick %s: %v", tickID, err)
	}
}

// TestSCHEDGAP17037_ProbeReadsSessionReportedRepo is the acceptance test. The
// lane's registered workdir is a plain directory; the tick session reports a
// real git repo holding an untracked file. The probe must report
// recovery_available against the session repo. At the parent commit it probes
// the non-git workdir and reports not_probed, so this test is RED there.
func TestSCHEDGAP17037_ProbeReadsSessionReportedRepo(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	standin := t.TempDir() // deliberately NOT a git root: the fleet's stand-in shape
	const project = "gap17037-standin"
	const tickID = "gap17037-standin-2026-12-03-00-00-00"
	sched16936Project(t, db, project, standin)
	sched17037Tick(t, db, project, tickID, time.Now().Add(-time.Minute))

	sessionRepo := sched16936GitRepo(t)
	leftover := filepath.Join(sessionRepo, "leftover.go")
	if err := os.WriteFile(leftover, []byte("package leftover\n"), 0o644); err != nil {
		t.Fatalf("write untracked fixture in session repo: %v", err)
	}

	stateDB := sched17037StateDB(t, tickID, sessionRepo, sessionRepo)
	t.Setenv(hermesStateDBPathEnv, stateDB)

	probe := probeProjectRecovery(ctx, db, project)
	if probe.State != RecoveryStateAvailable {
		t.Fatalf("probe state = %q, want %q — the probe read the registered stand-in %q instead of the session-reported repo %q (%s)",
			probe.State, RecoveryStateAvailable, standin, sessionRepo, probe.Detail)
	}
	if probe.Untracked == 0 {
		t.Errorf("untracked count = 0, want >0 from the session repo")
	}
	if !strings.Contains(probe.Detail, "leftover.go") {
		t.Errorf("probe detail = %q, want the session repo path named", probe.Detail)
	}

	// Premise guard: the registered workdir really is not a git target, so the
	// green result above cannot have come from it.
	if isGitWorkdir(standin) {
		t.Fatalf("fixture premise broken: registered stand-in %q is a git workdir", standin)
	}
}

// TestSCHEDGAP17037_ProbePrefersSessionOverGitWorkdir proves the session signal
// is a PREFERENCE, not merely a fallback used when the workdir is non-git: a
// clean git workdir plus a dirty session repo must probe the session repo.
func TestSCHEDGAP17037_ProbePrefersSessionOverGitWorkdir(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	workdir := sched16936GitRepo(t) // clean, real git checkout
	const project = "gap17037-prefer"
	const tickID = "gap17037-prefer-2026-12-03-00-00-01"
	sched16936Project(t, db, project, workdir)
	sched17037Tick(t, db, project, tickID, time.Now().Add(-time.Minute))

	sessionRepo := sched16936GitRepo(t)
	if err := os.WriteFile(filepath.Join(sessionRepo, "session-only.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatalf("write untracked fixture in session repo: %v", err)
	}
	t.Setenv(hermesStateDBPathEnv, sched17037StateDB(t, tickID, sessionRepo, sessionRepo))

	probe := probeProjectRecovery(ctx, db, project)
	if probe.State != RecoveryStateAvailable {
		t.Fatalf("probe state = %q, want %q — a clean workdir must not mask the session repo's content (%s)",
			probe.State, RecoveryStateAvailable, probe.Detail)
	}
	if !strings.Contains(probe.Detail, "session-only.txt") {
		t.Errorf("probe detail = %q, want it to name session-only.txt", probe.Detail)
	}
}

// TestSCHEDGAP17037_ResolvesSessionIDFromGatewayTrace pins the current-build
// linkage: ticks.session_id is a gateway response id, the durable Hermes
// sessions.id lives in gateway_trace.session_id, and session_key does not
// contain the tick id. The probe must find the row by trace id.
func TestSCHEDGAP17037_ResolvesSessionIDFromGatewayTrace(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	standin := t.TempDir()
	const project = "gap17037-trace"
	const tickID = "gap17037-trace-2026-12-03-00-00-03"
	const sessionID = "8b2fc450-8039-498e-85f7-29aa7d61f34a"
	sched16936Project(t, db, project, standin)
	sched17037TickWithTrace(t, db, project, tickID, time.Now().Add(-time.Minute),
		`{"tick_id":"`+tickID+`","session_id":"`+sessionID+`","classification":"completed"}`)

	sessionRepo := sched16936GitRepo(t)
	if err := os.WriteFile(filepath.Join(sessionRepo, "trace-only.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatalf("write untracked fixture in session repo: %v", err)
	}
	t.Setenv(hermesStateDBPathEnv,
		sched17037StateDBSession(t, sessionID, "agent:main:api_server:dm:"+sessionID, sessionRepo, ""))

	probe := probeProjectRecovery(ctx, db, project)
	if probe.State != RecoveryStateAvailable {
		t.Fatalf("probe state = %q, want %q — trace session id %q must resolve the session repo %q (%s)",
			probe.State, RecoveryStateAvailable, sessionID, sessionRepo, probe.Detail)
	}
	if !strings.Contains(probe.Detail, "trace-only.txt") {
		t.Errorf("probe detail = %q, want it to name trace-only.txt", probe.Detail)
	}
}

// TestSCHEDGAP17037_NoRepoIsNotProbed pins the fail-closed arm: with no
// session row and a non-git workdir, recovery is not_probed; the resolver never
// shells git into the stand-in directory and never calls it clean.
func TestSCHEDGAP17037_NoRepoIsNotProbed(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)
	standin := t.TempDir()
	const project = "gap17037-norepo"
	const tickID = "gap17037-norepo-2026-12-03-00-00-02"
	sched16936Project(t, db, project, standin)
	sched17037Tick(t, db, project, tickID, time.Now().Add(-time.Minute))
	t.Setenv(hermesStateDBPathEnv, filepath.Join(t.TempDir(), "does-not-exist.db"))

	probe := probeProjectRecovery(ctx, db, project)
	if probe.State != RecoveryStateNotProbed {
		t.Fatalf("probe state = %q, want %q (no repo must never read clean) — detail %q",
			probe.State, RecoveryStateNotProbed, probe.Detail)
	}
	if !strings.Contains(probe.Detail, "no repo") {
		t.Errorf("detail = %q, want it to say no repo resolved", probe.Detail)
	}
}
