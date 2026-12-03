package scheduler

// SCHED-GAP-17037: tick probes and verification arms must aim at the repo the
// tick's SESSION actually worked in, not the lane's registered workdir.
//
// A lane workdir is frequently a deliberately NON-git stand-in directory (the
// fleet creates those by design), while the gateway session runs in — and
// commits to — a checkout it reports back through the agent state database
// (sessions.git_repo_root, with sessions.cwd as the secondary signal). A probe
// that runs `git -C <registered workdir>` therefore reads the wrong tree or
// fails outright, and a verification arm can book "no changes" against a
// repository the tick never touched.
//
// resolveTickRepo is the ONE resolution seam for those sites:
//
//  1. the session-reported git root for the tick (sessions.session_key = the
//     tick id the gateway session was created with);
//  2. the project's registered workdir, but ONLY when it is itself a git
//     checkout (.git present — a directory OR a worktree's .git file);
//  3. the local: checkout named by repo_url (the SCHED-GAP-17044/-17045
//     fallback, retained so those lanes keep measuring/pushing where they did);
//  4. otherwise a clear "no repo" result. Callers that need a git target MUST
//     treat that as unmeasurable/not-probed and never shell out into the
//     registered non-git directory.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/coding-hermes/scheduler/internal/database"
)

const (
	// repoSourceSession is the tick's session-reported git root. This is the
	// authoritative answer: it is where the agent's edits and commits lived.
	repoSourceSession = "session"
	// repoSourceWorkdir is the registered projects.workdir, used only when it
	// is a real git checkout.
	repoSourceWorkdir = "workdir"
	// repoSourceRepoURL is repo_url's local: checkout — the SCHED-GAP-17044
	// fallback for stand-in lanes without a session repo.
	repoSourceRepoURL = "repo_url"
)

// repoResolution is the outcome of resolveTickRepo. Dir == "" means NO repo
// was resolvable; Detail says which signals were absent so a caller can log
// the refusal instead of pretending it measured something.
type repoResolution struct {
	Dir     string
	Source  string
	Detail  string
	Workdir string // the registered workdir the resolution considered
}

// ok reports whether a git target was resolved.
func (r repoResolution) ok() bool { return r.Dir != "" }

// resolveTickRepo resolves the git target for one tick. registeredWorkdir is
// the caller's already-loaded projects.workdir (empty when the caller only
// has the project name); the projects row wins when it exists, so every arm
// resolves identically for the same tick.
func resolveTickRepo(db *sql.DB, project, tickID, registeredWorkdir string) repoResolution {
	res := repoResolution{Workdir: strings.TrimSpace(registeredWorkdir)}

	if dir, detail := sessionReportedRepo(db, tickID); dir != "" {
		return repoResolution{Dir: dir, Source: repoSourceSession, Workdir: res.Workdir}
	} else if detail != "" {
		res.Detail = detail
	}

	if isGitWorkdir(res.Workdir) {
		return repoResolution{Dir: res.Workdir, Source: repoSourceWorkdir, Workdir: res.Workdir}
	}

	if db != nil && strings.TrimSpace(project) != "" {
		var workdir, repoURL string
		if err := db.QueryRow(
			`SELECT COALESCE(workdir, ''), COALESCE(repo_url, '') FROM projects WHERE name = ?`,
			project,
		).Scan(&workdir, &repoURL); err == nil {
			if strings.TrimSpace(workdir) != "" && res.Workdir == "" {
				res.Workdir = strings.TrimSpace(workdir)
			}
			if isGitWorkdir(res.Workdir) {
				return repoResolution{Dir: res.Workdir, Source: repoSourceWorkdir, Workdir: res.Workdir}
			}
			if path, ok := localRepoURLPath(repoURL); ok && isGitWorkdir(path) {
				return repoResolution{Dir: path, Source: repoSourceRepoURL, Workdir: res.Workdir}
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			log.Printf("REPO-RESOLVE: %s tick=%s project row read failed: %v", project, tickID, err)
		}
	}

	if res.Detail == "" {
		res.Detail = "no session-reported repo"
	}
	res.Detail = fmt.Sprintf("%s; workdir %q is not a git checkout and no local: repo_url checkout resolved",
		res.Detail, res.Workdir)
	return res
}

// sessionReportedRepo reads the git root the tick's gateway session reported.
// The scheduler's own schema has no session-repo column: the session lives in
// the agent state database. The gateway trace's session_id is the sessions.id
// for current Hermes builds (the ticks.session_id column is the gateway
// response id, not the row id), and older builds stored the tick id in
// sessions.session_key. Try both, git_repo_root first and cwd second.
//
// Every failure is a soft miss: a missing/locked state database, an old
// schema without the column, or a session that reported no git root simply
// yields no session repo so the caller can use its fallback. Nothing here ever
// writes to the live state database — it is opened mode=ro through the same
// helper the other read-only probes use.
func sessionReportedRepo(db *sql.DB, tickID string) (string, string) {
	tickID = strings.TrimSpace(tickID)
	if tickID == "" {
		return "", "no tick id for session lookup"
	}
	sdb, err := database.OpenHermesStateReadOnly(hermesStateDBPath())
	if err != nil {
		return "", "agent state database unavailable: " + err.Error()
	}
	defer sdb.Close()

	var lookups []struct {
		where string
		arg   string
		label string
	}
	if sid := sessionIDForTick(db, tickID); sid != "" {
		lookups = append(lookups, struct {
			where string
			arg   string
			label string
		}{"id = ?", sid, "session.id " + sid})
	}
	lookups = append(lookups, struct {
		where string
		arg   string
		label string
	}{"session_key = ?", tickID, "session_key " + tickID})

	detail := "session row not found for tick " + tickID
	for _, lk := range lookups {
		root, cwd, err := readSessionRepo(sdb, lk.where, lk.arg)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			detail = "session repo lookup failed (" + lk.label + "): " + err.Error()
			continue
		}
		for _, cand := range []struct {
			dir    string
			source string
		}{
			{strings.TrimSpace(root), "session.git_repo_root"},
			{strings.TrimSpace(cwd), "session.cwd"},
		} {
			if cand.dir == "" {
				continue
			}
			if isGitWorkdir(cand.dir) {
				return cand.dir, cand.source
			}
		}
		return "", "session reported no git checkout (git_repo_root/cwd are empty or not git roots)"
	}
	return "", detail
}

// readSessionRepo loads the two repo signals from one sessions row.
func readSessionRepo(sdb *sql.DB, where, arg string) (root, cwd string, err error) {
	err = sdb.QueryRow(
		`SELECT COALESCE(git_repo_root, ''), COALESCE(cwd, '')
		   FROM sessions
		  WHERE `+where+`
		  ORDER BY started_at DESC
		  LIMIT 1`,
		arg,
	).Scan(&root, &cwd)
	return root, cwd, err
}

// sessionIDForTick returns the Hermes sessions.id recorded in the tick's
// gateway trace. Current gateway builds report the durable session id there
// even though ticks.session_id carries the per-request response id.
func sessionIDForTick(db *sql.DB, tickID string) string {
	if db == nil {
		return ""
	}
	var trace string
	if err := db.QueryRow(`SELECT COALESCE(gateway_trace, '') FROM ticks WHERE id = ?`, tickID).Scan(&trace); err != nil {
		return ""
	}
	var meta struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal([]byte(trace), &meta); err != nil {
		return ""
	}
	return strings.TrimSpace(meta.SessionID)
}

// latestTickForProject is the fallback tick key for the compatibility
// probeProjectRecovery(ctx, db, project) form: callers that know the exact
// tick pass it, but the older three-argument form still needs a session key.
// A missing/ambiguous lookup yields "" and resolution then skips the session
// signal.
func latestTickForProject(db *sql.DB, project string) string {
	if db == nil || strings.TrimSpace(project) == "" {
		return ""
	}
	var id string
	if err := db.QueryRow(
		`SELECT id FROM ticks WHERE project_name = ? ORDER BY spawned_at DESC LIMIT 1`,
		project,
	).Scan(&id); err != nil {
		return ""
	}
	return id
}
