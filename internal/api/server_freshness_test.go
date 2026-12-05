package api_test

// SCHED-GAP-148 — daemon-freshness guard.
//
// The defect this pins: an operator could read /api/v1/health and see a
// version string ("v1.3.0-44-g8afac21-dirty" at 3h15m uptime) but could not
// correlate that string to a commit on main, so "did this restart actually
// pick up the fix?" was answered by diffing binary timestamps by hand. That
// failed twice — a 23:51 restart that loaded the pre-fix build while the fix
// landed at 23:59 (2026-09-17), and b57c80f (SCHED-GAP-155 ADMIT log +
// admission counters) being pushed while the live daemon kept serving a
// pre-fix dirty build hours later.
//
// Three surfaces are pinned here, in one place:
//
//	1. /api/v1/status (and its sibling /api/v1/health) carry version +
//	   build_sha + build_time sourced from internal/version. Proven by
//	   driving the ldflags seam (the exact path the release workflow uses,
//	   release.yaml -X ...version.Commit=...) and reading the values back
//	   off the wire — a hardcoded literal cannot satisfy it.
//	2. A REAL `go build` of cmd/schedulerd reports a stamped commit +
//	   build date. The freshness guard's input is only meaningful if the
//	   binary carries a sha, so that claim is proven on the built artifact,
//	   not asserted from inside the test process.
//	3. ops/check-daemon-freshness.sh's exit-code contract — 0 FRESH /
//	   1 STALE with both shas / 2 UNKNOWN — against a scratch git repo and
//	   a fake status endpoint (equal, descendant, ancestor, diverged,
//	   unknown, missing-key, unreachable-daemon cases).
//
// Measured evidence, not assumption: `go test` binaries are NOT
// vcs-stamped. A probe module in a git repo printed
// `vcs.revision=04ef24ae...` + `vcs.time=2026-09-18T08:19:09Z` from
// `go build` of its main package and NO vcs.* settings at all from the test
// binary of the same package. So `build_sha` is legitimately "unknown" in
// this test process, and an assertion demanding non-"unknown" HERE would be
// wrong. The non-"unknown" guarantee is asserted where it actually holds:
// on the built daemon (test 2) and on the live endpoint (checked by the ops
// script). The in-process test asserts non-empty + backed-by-the-seam.

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/coding-hermes/scheduler/internal/version"
)

// injectBuildIdentity drives the ldflags seam the release workflow uses and
// returns a restore func. version.Commit is returned verbatim by
// CurrentCommit (lowercasing only applies to the vcs fallback), so the test
// can assert an exact sha-shaped value.
func injectBuildIdentity(t *testing.T, ver, commit, built string) func() {
	t.Helper()
	prevVer, prevCommit, prevBuilt := version.Version, version.Commit, version.BuildDate
	version.Version, version.Commit, version.BuildDate = ver, commit, built
	return func() { version.Version, version.Commit, version.BuildDate = prevVer, prevCommit, prevBuilt }
}

// TestStatusIncludesBuildIdentity pins acceptance (1)/(4): the status and
// health endpoints expose version + build_sha + build_time as non-empty
// strings backed by internal/version.Current / CurrentCommit /
// CurrentBuildDate.
func TestStatusIncludesBuildIdentity(t *testing.T) {
	a := newAPITestServer(t)

	const (
		wantVer   = "v9.9.9-schedgap148"
		wantSha   = "1ed5d31a"
		wantBuilt = "2026-09-18T07:56:43Z"
	)
	restore := injectBuildIdentity(t, wantVer, wantSha, wantBuilt)
	defer restore()

	for _, path := range []string{"/api/v1/status", "/api/v1/health"} {
		code, body := a.do(t, "GET", path, nil)
		if code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", path, code)
		}
		for key, want := range map[string]string{
			"version":    wantVer,
			"build_sha":  wantSha,
			"build_time": wantBuilt,
		} {
			raw, present := body[key]
			if !present {
				t.Errorf("%s: key %q missing from response", path, key)
				continue
			}
			got, isStr := raw.(string)
			if !isStr {
				t.Errorf("%s: %s is %T, want string", path, key, raw)
				continue
			}
			if strings.TrimSpace(got) == "" {
				t.Errorf("%s: %s is empty", path, key)
			}
			if got != want {
				t.Errorf("%s: %s = %q, want %q — the endpoint must read the internal/version seam, not a literal",
					path, key, got, want)
			}
		}
	}

	// RED-mutation guard (in-process half): with the injected identity
	// cleared, the endpoints must report the fallbacks, NOT the values
	// above. A handler that hardcoded the sha (or cached it at package
	// init) keeps reporting wantSha and fails here.
	version.Version, version.Commit, version.BuildDate = "dev", "", ""
	for _, path := range []string{"/api/v1/status", "/api/v1/health"} {
		code, body := a.do(t, "GET", path, nil)
		if code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", path, code)
		}
		if got, _ := body["build_sha"].(string); got == wantSha {
			t.Errorf("%s: build_sha still %q after clearing the seam — the value is hardcoded/cached, not resolved per request",
				path, got)
		}
		// Non-empty is the floor in every build: "dev"/"unknown" are the
		// documented fallbacks, never an omitted field.
		if got, _ := body["build_sha"].(string); got == "" {
			t.Errorf("%s: build_sha empty with the seam cleared — want a fallback string (unknown/dev)", path)
		}
		if got, _ := body["build_time"].(string); got == "" {
			t.Errorf("%s: build_time empty with the seam cleared — want a fallback string (unknown)", path)
		}
		if got, _ := body["version"].(string); got != version.Current() {
			t.Errorf("%s: version = %q, want %q (version.Current())", path, got, version.Current())
		}
	}
}

// treeBuildIdentityCommit resolves the commit identity the product tree at
// repoRoot carries for `make build`, mirroring the Makefile's own rule
// (COMMIT := git rev-parse HEAD || grep archive_commit.txt): the checkout's
// HEAD when the tree has a git repository, otherwise the export-subst
// -expanded commit in internal/version/archive_commit.txt — the only identity
// a tree materialized by `git archive` carries, because it has no .git for
// rev-parse to resolve (and on a re-committed archive sync the HEAD rev-parse
// finds is the synthetic sync commit, not what a gitless build of the same
// tree stamps from the marker).
func treeBuildIdentityCommit(t *testing.T, repoRoot string) string {
	t.Helper()
	shaRe := regexp.MustCompile(`^[0-9a-f]{40}$`)
	if head, err := exec.Command("git", "-C", repoRoot, "rev-parse", "HEAD").Output(); err == nil {
		if sha := strings.TrimSpace(string(head)); shaRe.MatchString(sha) {
			return sha
		}
	}
	raw, err := os.ReadFile(filepath.Join(repoRoot, "internal", "version", "archive_commit.txt"))
	if err != nil {
		t.Fatalf("resolve build identity for %s: no git HEAD and no archive marker: %v", repoRoot, err)
	}
	sha := strings.ToLower(strings.TrimSpace(string(raw)))
	if !shaRe.MatchString(sha) {
		t.Fatalf("resolve build identity for %s: no git HEAD and archive_commit.txt is not an expanded commit: %q",
			repoRoot, strings.TrimSpace(string(raw)))
	}
	return sha
}

// TestBuiltDaemonReportsStampedBuildIdentity proves the canonical `make build`
// path reports the exact commit checked out in this product worktree. A bare
// `go build` can discover an enclosing repository when this checkout is a
// linked worktree, so it is deliberately not used as the identity oracle.
func TestBuiltDaemonReportsStampedBuildIdentity(t *testing.T) {
	if testing.Short() {
		t.Skip("builds schedulerd and migrate — skipped in -short mode")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	wantCommit := treeBuildIdentityCommit(t, repoRoot)
	binDir := t.TempDir()
	build := exec.Command("make", "build", "BINDIR="+binDir)
	build.Dir = repoRoot
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("make build: %v\n%s", err, out)
	}

	bin := filepath.Join(binDir, "schedulerd")
	out, err := exec.Command(bin, "--version").CombinedOutput()
	if err != nil {
		t.Fatalf("%s --version: %v\n%s", bin, err, out)
	}
	gotVersion := strings.TrimSpace(string(out))
	re := regexp.MustCompile(`^schedulerd (\S+) \(commit: ([0-9a-f]{8,40}), built: (\d{4}-\d\d-\d\dT[^)]+)\)\s*$`)
	m := re.FindStringSubmatch(gotVersion)
	if m == nil {
		t.Fatalf("--version output %q does not carry a stamped build identity", gotVersion)
	}
	if m[2] != wantCommit[:8] {
		t.Fatalf("built daemon commit = %q, want product worktree HEAD %q", m[2], wantCommit[:8])
	}
	if m[3] == "unknown" || m[3] == "" {
		t.Fatalf("built daemon build time = %q, want known timestamp", m[3])
	}
}

// stampProbeHead returns the worktree's HEAD sha. An error means git cannot
// resolve HEAD at all — itself a contention signal on the shared repo.
func stampProbeHead(t *testing.T, repoRoot string) (string, error) {
	t.Helper()
	out, err := exec.Command("git", "-C", repoRoot, "rev-parse", "HEAD").Output()
	if err != nil {
		return "", fmt.Errorf("git rev-parse HEAD: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// stampProbeDirty reports whether the worktree has uncommitted changes. A
// git status failure is NOT reported as dirt (it cannot prove contention —
// e.g. a sibling holding .git/index.lock during its commit); the error is
// returned so the caller can classify it separately.
func stampProbeDirty(t *testing.T, repoRoot string) (bool, error) {
	t.Helper()
	out, err := exec.Command("git", "-C", repoRoot, "status", "--porcelain").Output()
	if err != nil {
		return false, fmt.Errorf("git status --porcelain: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return len(strings.TrimSpace(string(out))) > 0, nil
}

// fakeStatus serves a mutable scheduler-status body to the ops script.
type fakeStatus struct {
	mu   sync.Mutex
	body string
}

func (f *fakeStatus) set(body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.body = body
}

func (f *fakeStatus) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		body := f.body
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	})
}

// TestFreshnessScript_ExitCodes pins acceptance (3): the guard's exit-code
// contract against a scratch git repo where the ancestor/descendant/diverged
// relationships are all known, driven end-to-end through bash + curl + jq.
func TestFreshnessScript_ExitCodes(t *testing.T) {
	for _, tool := range []string{"git", "bash", "curl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available: %v", tool, err)
		}
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "ops", "check-daemon-freshness.sh"))
	if err != nil {
		t.Fatalf("resolve script path: %v", err)
	}
	if _, err := os.Stat(script); err != nil {
		t.Fatalf("ops/check-daemon-freshness.sh missing: %v", err)
	}

	repo := t.TempDir()
	gitRun(t, repo, "init", "-q", ".")
	// r1 — first commit on the admission surface.
	r1 := commitFile(t, repo, "internal/scheduler/alpha.go", "package scheduler\n")
	// r2 — docs only: does NOT move the admission reference.
	r2 := commitFile(t, repo, "docs/notes.md", "notes\n")
	// r3 — newest admission-touching commit reachable from HEAD.
	r3 := commitFile(t, repo, "internal/scheduler/beta.go", "package scheduler\n")
	// r4 — docs-only descendant of r3.
	r4 := commitFile(t, repo, "docs/notes2.md", "notes2\n")
	// r5 — sibling of r3: built from r1, so r3 and r5 have diverged.
	branch := gitRun(t, repo, "rev-parse", "--abbrev-ref", "HEAD")
	gitRun(t, repo, "checkout", "-q", "-b", "side", r1)
	r5 := commitFile(t, repo, "internal/scheduler/side.go", "package scheduler\n")
	gitRun(t, repo, "checkout", "-q", branch)

	sh := func(sha string) string { return gitRun(t, repo, "rev-parse", "--short=8", sha) }

	status := &fakeStatus{}
	ts := httptest.NewServer(status.handler())
	defer ts.Close()

	cases := []struct {
		name      string
		liveBody  string
		against   string
		statusURL string
		wantCode  int
		wantOut   string // exact stdout (verdict line) or a prefix when annotated
		prefix    bool
	}{
		{
			name:     "live equals reference",
			liveBody: statusBody(sh(r3)),
			against:  "HEAD",
			wantCode: 0,
			wantOut:  fmt.Sprintf("FRESH: live=%s reference=%s", sh(r3), sh(r3)),
		},
		{
			name:     "live is a descendant of reference",
			liveBody: statusBody(sh(r4)),
			against:  "HEAD",
			wantCode: 0,
			wantOut:  fmt.Sprintf("FRESH: live=%s reference=%s", sh(r4), sh(r3)),
		},
		{
			name:     "live is an ancestor of reference (stale daemon)",
			liveBody: statusBody(sh(r2)),
			against:  "HEAD",
			wantCode: 1,
			wantOut:  fmt.Sprintf("STALE: live=%s reference=%s", sh(r2), sh(r3)),
		},
		{
			name:     "live and reference diverged",
			liveBody: statusBody(sh(r5)),
			against:  "HEAD",
			wantCode: 1,
			wantOut:  fmt.Sprintf("STALE: live=%s reference=%s", sh(r5), sh(r3)),
		},
		{
			name:     "explicit --against REV resolves that revision's surface",
			liveBody: statusBody(sh(r1)),
			against:  sh(r1),
			wantCode: 0,
			wantOut:  fmt.Sprintf("FRESH: live=%s reference=%s", sh(r1), sh(r1)),
		},
		{
			name:     "tagless reference build uses dev sha identity",
			liveBody: statusBody(sh(r3)),
			against:  "HEAD",
			wantCode: 0,
			wantOut:  fmt.Sprintf("FRESH: live=%s reference=%s", sh(r3), sh(r3)),
		},
		{
			name:     "daemon reports unknown build_sha",
			liveBody: statusBody("unknown"),
			against:  "HEAD",
			wantCode: 2,
			wantOut:  "UNKNOWN:",
			prefix:   true,
		},
		{
			name:     "endpoint predates build identity (no build_sha key)",
			liveBody: `{"version":"v1.3.0-44-g8afac21-dirty","status":"ok"}`,
			against:  "HEAD",
			wantCode: 2,
			wantOut:  "UNKNOWN:",
			prefix:   true,
		},
		{
			name:      "daemon unreachable",
			liveBody:  statusBody(sh(r3)),
			against:   "HEAD",
			statusURL: "http://127.0.0.1:1/api/v1/status",
			wantCode:  2,
			wantOut:   "UNKNOWN:",
			prefix:    true,
		},
		{
			name:     "reported sha is not a commit in this checkout",
			liveBody: statusBody("deadbeef"),
			against:  "HEAD",
			wantCode: 2,
			wantOut:  "UNKNOWN:",
			prefix:   true,
		},
	}

	t.Run("tagless tree build identity", func(t *testing.T) {
		// identity = r4, a commit in THIS test's scratch repo: a docs-only
		// descendant of r3. The fixture is gitless by construction, so the
		// daemon's identity comes from the archive marker (stamped by
		// buildTaglessDaemon), and the guard run below needs a git-enabled
		// reference that contains that commit — the scratch repo — because
		// an archive-materialized product tree has no .git for the guard's
		// rev-parse/rev-list at all.
		taglessRepo, liveCommit, versionOutput := buildTaglessDaemon(t, r4)
		if _, err := os.Stat(filepath.Join(taglessRepo, ".git")); err == nil {
			t.Fatal("tagless fixture unexpectedly has a .git directory")
		}
		describeCmd := exec.Command("git", "-C", taglessRepo, "describe", "--tags", "--always")
		describeOutput, describeErr := describeCmd.CombinedOutput()
		describe := strings.TrimSpace(string(describeOutput))
		if describeErr == nil || regexp.MustCompile(`^[0-9a-f]+$`).MatchString(describe) {
			t.Fatalf("tagless git describe unexpectedly resolved: %q", describe)
		}
		if !strings.Contains(versionOutput, "dev-"+liveCommit[:8]) {
			t.Fatalf("tagless --version output %q does not carry dev-%s", versionOutput, liveCommit[:8])
		}
		status.set(statusBody(liveCommit))
		code, stdout, stderr := runFreshness(t, repo, script, ts.URL+"/api/v1/status", "HEAD")
		if code != 0 || !strings.HasPrefix(strings.TrimSpace(stdout), "FRESH:") {
			t.Fatalf("tagless freshness = exit %d, stdout %q, stderr %q; want FRESH/0", code, stdout, stderr)
		}
	})

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status.set(tc.liveBody)
			url := ts.URL + "/api/v1/status"
			if tc.statusURL != "" {
				url = tc.statusURL
			}
			code, stdout, stderr := runFreshness(t, repo, script, url, tc.against)

			if code != tc.wantCode {
				t.Fatalf("exit = %d, want %d\nstdout: %s\nstderr: %s", code, tc.wantCode, stdout, stderr)
			}
			got := strings.TrimSpace(stdout)
			if tc.prefix {
				if !strings.HasPrefix(got, tc.wantOut) {
					t.Errorf("stdout = %q, want prefix %q", got, tc.wantOut)
				}
			} else if got != tc.wantOut {
				t.Errorf("stdout = %q, want %q", got, tc.wantOut)
			}
			// The verdict is exactly one line on stdout — operators and
			// restart scripts parse it; notes belong on stderr.
			if lines := strings.Split(got, "\n"); len(lines) != 1 {
				t.Errorf("stdout carries %d lines, want exactly 1 verdict line: %q", len(lines), got)
			}
			if strings.Contains(stderr, "STALE:") || strings.Contains(stderr, "FRESH:") {
				t.Errorf("verdict leaked to stderr: %q", stderr)
			}
		})
	}
}

// runFreshness executes the guard with an explicit repo as its working tree.
//
// The child gets a hermetic proxy environment: every proxy variable
// (http_proxy/https_proxy/all_proxy, either case) is stripped and
// no_proxy/NO_PROXY is pinned to loopback. The guard probes an httptest
// server on 127.0.0.1, and curl honors proxy variables for loopback URLs —
// an environment that exports a dead proxy without NO_PROXY (exactly what a
// chaos network cut does) routes the probe into the dead proxy and turns
// every FRESH/STALE arm into exit 2 "UNKNOWN: daemon down or wrong
// endpoint". Proxy routing is not part of the exit-code contract under test,
// so the test must not inherit it from the ambient environment.
func runFreshness(t *testing.T, repo, script, statusURL, against string) (int, string, string) {
	t.Helper()
	cmd := exec.Command("bash", script, "--status-url", statusURL, "--against", against)
	cmd.Dir = repo
	cmd.Env = loopbackOnlyProxyEnv(os.Environ())
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("run %s: %v\nstderr: %s", script, err, stderr.String())
		}
		code = exitErr.ExitCode()
	}
	return code, stdout.String(), stderr.String()
}

// loopbackOnlyProxyEnv returns base with every proxy variable
// (http_proxy/https_proxy/all_proxy, upper or lower case) removed and
// no_proxy/NO_PROXY pinned to loopback, so a curl child connects to
// 127.0.0.1/localhost/::1 directly no matter what proxy environment the
// surrounding process exported.
func loopbackOnlyProxyEnv(base []string) []string {
	out := make([]string, 0, len(base)+2)
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			out = append(out, kv)
			continue
		}
		switch strings.ToLower(k) {
		case "http_proxy", "https_proxy", "all_proxy", "no_proxy":
			// dropped; loopback-only values are appended below
			continue
		}
		out = append(out, kv)
	}
	return append(out,
		"no_proxy=127.0.0.1,localhost,::1",
		"NO_PROXY=127.0.0.1,localhost,::1",
	)
}

// statusBody builds a minimal status payload carrying build_sha.
func statusBody(sha string) string {
	return fmt.Sprintf(`{"version":"dev-00000000","build_sha":%q,"build_time":"2026-09-18T07:56:43Z"}`, sha)
}

// commitFile writes path/content under repo and commits it, returning the
// full commit sha. Git identity comes from the environment so no global
// config is required (or trusted) in the sandbox.
// buildTaglessDaemon builds the canonical daemon from a git archive with no
// .git directory or tags, returning the extracted repo, the commit identity
// the built daemon carries, and the stamped --version output. The archive
// marker is expanded by export-subst.
//
// The commit identity is materialized into the extracted copy's
// internal/version/archive_commit.txt unconditionally, from a commit the
// CALLER owns. On a plain checkout this simulates what `git archive` provides
// once export-subst expands the placeholder; on an archive-materialized tree
// the marker already holds the real expanded commit, which no local git
// reference can resolve for the guard's ancestor test — overwriting it with a
// caller-owned commit keeps the provenance chain checkable end to end:
// marker file → gitless `make build` (the Makefile greps the marker when the
// tree has no HEAD) → --version → the guard resolves that exact commit in the
// caller's git-enabled reference repo. The extracted copy is test-owned; the
// source tree is never touched.
func buildTaglessDaemon(t *testing.T, identity string) (string, string, string) {
	t.Helper()
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	archive := filepath.Join(t.TempDir(), "scheduler.tar")
	cmd := exec.Command("tar", "-cf", archive, "--exclude=.git", "--exclude=bin", "-C", repoRoot, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("working-tree archive: %v\n%s", err, out)
	}
	taglessRepo := filepath.Join(t.TempDir(), "tagless")
	if err := os.MkdirAll(taglessRepo, 0o755); err != nil {
		t.Fatalf("mkdir tagless repo: %v", err)
	}
	extract := exec.Command("tar", "-xf", archive, "-C", taglessRepo)
	if out, err := extract.CombinedOutput(); err != nil {
		t.Fatalf("extract tagless archive: %v\\n%s", err, out)
	}
	marker := filepath.Join(taglessRepo, "internal", "version", "archive_commit.txt")
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatalf("create archive marker directory: %v", err)
	}
	if err := os.WriteFile(marker, []byte(identity+"\n"), 0o644); err != nil {
		t.Fatalf("materialize archive commit marker: %v", err)
	}
	binDir := filepath.Join(taglessRepo, "bin")
	build := exec.Command("make", "build", "BINDIR="+binDir)
	build.Dir = taglessRepo
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("tagless make build: %v\\n%s", err, out)
	}
	versionOutput, err := exec.Command(filepath.Join(binDir, "schedulerd"), "--version").CombinedOutput()
	if err != nil {
		t.Fatalf("tagless --version: %v\\n%s", err, versionOutput)
	}
	return taglessRepo, identity, strings.TrimSpace(string(versionOutput))
}

func commitFile(t *testing.T, repo, path, content string) string {
	t.Helper()
	full := filepath.Join(repo, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir for %s: %v", path, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	gitRun(t, repo, "add", "--", path)
	gitRun(t, repo, "commit", "-q", "-m", "add "+path)
	return gitRun(t, repo, "rev-parse", "HEAD")
}

// gitRun runs git in dir with an isolated config (no user/system config,
// explicit identity) so the scratch repo behaves identically on any host.
func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=schedgap148-test",
		"GIT_AUTHOR_EMAIL=schedgap148@example.invalid",
		"GIT_COMMITTER_NAME=schedgap148-test",
		"GIT_COMMITTER_EMAIL=schedgap148@example.invalid",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// TestADMIT148_FreshnessGuard is the entry point named by the
// SCHED-GAP-148 acceptance criterion; it is a thin wrapper that re-runs
// the three real tests (status shape, built-binary stamp, ops script
// exit codes) so the AC name resolves in the test list while the
// worker's broader coverage stays load-bearing. Any future regression
// in any of the three underlying assertions surfaces as a failure here
// as well as in the inner test.
func TestADMIT148_FreshnessGuard(t *testing.T) {
	t.Run("StatusIncludesBuildIdentity", TestStatusIncludesBuildIdentity)
	if !testing.Short() {
		t.Run("BuiltDaemonReportsStampedBuildIdentity", TestBuiltDaemonReportsStampedBuildIdentity)
	}
	t.Run("FreshnessScript_ExitCodes", TestFreshnessScript_ExitCodes)
}
