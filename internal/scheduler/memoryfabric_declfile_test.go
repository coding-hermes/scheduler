package scheduler

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// laneDeclarationTTL mirrors the memory-fabric plugin's declaration-file
// freshness contract (memory_fabric.tag_arrival.PENDING_TTL_SECONDS = 300;
// pairs MFH-013): a file the consumer sees older than 300s grades the session
// UNSCOPED — it is never consumed. The producer honors the TTL by always
// REFRESHING the file at spawn (mtime = write time, fresh nonce), which is
// also what makes the write idempotent per tick.
const laneDeclarationTTL = 300 * time.Second

// nearestUpLaneDeclarationTags mirrors the plugin's layer-C lookup
// (tag_arrival.read_declaration_file_ex): the nearest .memory-fabric.tags
// walking UP from startDir wins, lines are KEY=VALUE (blank lines and #
// comments ignored), a malformed non-comment line refuses the WHOLE file, and
// a file older than laneDeclarationTTL yields NOTHING (unscoped — no
// fallthrough, no partial declaration).
func nearestUpLaneDeclarationTags(t *testing.T, startDir string) map[string]string {
	t.Helper()
	cur, err := filepath.Abs(startDir)
	if err != nil {
		t.Fatalf("abs %s: %v", startDir, err)
	}
	for {
		candidate := filepath.Join(cur, laneDeclarationFilename)
		if info, statErr := os.Stat(candidate); statErr == nil && info.Mode().IsRegular() {
			// TTL contract: an expired file yields no tag at all (grades
			// unscoped), never a partial or drifted declaration.
			if time.Since(info.ModTime()) > laneDeclarationTTL {
				return nil
			}
			data, readErr := os.ReadFile(candidate)
			if readErr != nil {
				return nil
			}
			tags := map[string]string{}
			for line := range strings.Lines(string(data)) {
				line = strings.TrimSpace(strings.TrimSuffix(line, "\n"))
				if line == "" || strings.HasPrefix(line, "#") {
					continue
				}
				key, value, found := strings.Cut(line, "=")
				if !found || strings.TrimSpace(key) == "" {
					// Malformed non-comment line refuses the WHOLE file.
					return nil
				}
				tags[strings.TrimSpace(key)] = strings.TrimSpace(value)
			}
			if len(tags) == 0 {
				return nil
			}
			return tags
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return nil
		}
		cur = parent
	}
}

func TestLaneDeclarationContent(t *testing.T) {
	want := "project=tag-lane\nmode=lane\ngrade=declared\nnonce=tag-lane-2026-12-07-01-02-03\n"
	if got := laneDeclarationContent("tag-lane", "tag-lane-2026-12-07-01-02-03"); got != want {
		t.Fatalf("laneDeclarationContent = %q, want %q", got, want)
	}
}

func TestWriteLaneDeclarationFileSkipsFailClosed(t *testing.T) {
	t.Setenv("SCHEDTAG_ALLOW_LIVE_FABRIC", "1")
	for _, tc := range []struct {
		name    string
		workdir string
		project string
		tickID  string
	}{
		{name: "missing workdir", workdir: "", project: "p", tickID: "valid-tick"},
		{name: "empty project", workdir: t.TempDir(), project: "", tickID: "valid-tick"},
		{name: "project with newline (line injection)", workdir: t.TempDir(), project: "p\nmode=x", tickID: "valid-tick"},
		{name: "tick id pattern mismatch", workdir: t.TempDir(), project: "p", tickID: "bad/tick"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if WriteLaneDeclarationFile(tc.workdir, tc.project, tc.tickID) {
				t.Fatal("WriteLaneDeclarationFile returned true, want fail-closed false")
			}
			if tc.workdir != "" {
				if _, err := os.Stat(filepath.Join(tc.workdir, laneDeclarationFilename)); err == nil {
					t.Fatalf("declaration file exists in %s after a fail-closed skip", tc.workdir)
				}
			}
		})
	}
}

func TestWriteLaneDeclarationFileIdempotentPerTick(t *testing.T) {
	t.Setenv("SCHEDTAG_ALLOW_LIVE_FABRIC", "1")
	workdir := t.TempDir()
	const (
		project = "idempotent-lane"
		tickID  = "idempotent-lane-2026-12-07-04-05-06"
	)
	if !WriteLaneDeclarationFile(workdir, project, tickID) {
		t.Fatal("first WriteLaneDeclarationFile returned false, want true")
	}
	first, err := os.ReadFile(filepath.Join(workdir, laneDeclarationFilename))
	if err != nil {
		t.Fatalf("read declaration: %v", err)
	}
	if !WriteLaneDeclarationFile(workdir, project, tickID) {
		t.Fatal("second WriteLaneDeclarationFile (same tick) returned false, want true")
	}
	second, err := os.ReadFile(filepath.Join(workdir, laneDeclarationFilename))
	if err != nil {
		t.Fatalf("read declaration after rewrite: %v", err)
	}
	if string(first) != string(second) {
		t.Fatalf("rewrite per tick changed the file: %q -> %q", first, second)
	}
}

func TestWriteLaneDeclarationFileRefreshesStaleFile(t *testing.T) {
	// AC2, producer side of the TTL contract: a stale leftover from an
	// unconsumed earlier tick must never stay in place — the write replaces
	// it with the current tick's fresh declaration. The expired-file arm
	// (before the refresh call) is the consumer-contract direction: an
	// expired file yields NO tag, i.e. the session grades unscoped.
	t.Setenv("SCHEDTAG_ALLOW_LIVE_FABRIC", "1")
	workdir := t.TempDir()
	path := filepath.Join(workdir, laneDeclarationFilename)
	stale := "project=old-lane\nmode=lane\ngrade=declared\nnonce=old-lane-2026-12-07-00-00-00\n"
	if err := os.WriteFile(path, []byte(stale), 0o600); err != nil {
		t.Fatalf("seed stale file: %v", err)
	}
	expired := time.Now().Add(-2 * laneDeclarationTTL)
	if err := os.Chtimes(path, expired, expired); err != nil {
		t.Fatalf("age the stale file: %v", err)
	}
	if tags := nearestUpLaneDeclarationTags(t, workdir); tags != nil {
		t.Fatalf("expired file yielded tags %v, want none (grades unscoped)", tags)
	}
	if !WriteLaneDeclarationFile(workdir, "fresh-lane", "fresh-lane-2026-12-07-05-05-05") {
		t.Fatal("WriteLaneDeclarationFile over a stale file returned false, want true")
	}
	tags := nearestUpLaneDeclarationTags(t, workdir)
	want := map[string]string{
		"project": "fresh-lane",
		"mode":    "lane",
		"grade":   "declared",
		"nonce":   "fresh-lane-2026-12-07-05-05-05",
	}
	if tags["project"] != want["project"] || tags["nonce"] != want["nonce"] ||
		tags["mode"] != want["mode"] || tags["grade"] != want["grade"] {
		t.Fatalf("refreshed declaration tags = %v, want %v", tags, want)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat refreshed file: %v", err)
	}
	if time.Since(info.ModTime()) > laneDeclarationTTL {
		t.Fatalf("refreshed file mtime %s not fresh", info.ModTime())
	}
}

func TestNearestUpWalkDoesNotLeakBetweenSiblingWorkdirs(t *testing.T) {
	// AC1, isolation arm: lane A's declaration sits at A's workdir root; the
	// nearest-up walk from lane B's workdir (same parent dir, sibling lanes)
	// must never resolve A's project, and a cwd above both lanes resolves
	// nothing at all (unscoped — the first-class answer).
	t.Setenv("SCHEDTAG_ALLOW_LIVE_FABRIC", "1")
	parent := t.TempDir()
	laneA := filepath.Join(parent, "lane-a")
	laneB := filepath.Join(parent, "lane-b")
	for _, d := range []string{laneA, laneB} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if !WriteLaneDeclarationFile(laneA, "lane-a", "lane-a-2026-12-07-06-06-06") {
		t.Fatal("WriteLaneDeclarationFile(laneA) returned false, want true")
	}
	if !WriteLaneDeclarationFile(laneB, "lane-b", "lane-b-2026-12-07-07-07-07") {
		t.Fatal("WriteLaneDeclarationFile(laneB) returned false, want true")
	}
	if tags := nearestUpLaneDeclarationTags(t, laneB); tags["project"] != "lane-b" {
		t.Fatalf("walk from lane B = %v, want lane B's own declaration", tags)
	}
	if tags := nearestUpLaneDeclarationTags(t, filepath.Join(laneB, "sub")); tags["project"] != "lane-b" {
		t.Fatalf("walk from a lane B subdirectory = %v, want lane B's declaration", tags)
	}
	if tags := nearestUpLaneDeclarationTags(t, parent); tags != nil {
		t.Fatalf("walk from the common parent = %v, want no tag (unscoped above both lanes)", tags)
	}
}

func TestWriteLaneDeclarationFileRefusesTrackedPath(t *testing.T) {
	// AC1, tracked-path arm: if the repo containing the lane workdir TRACKS
	// the declaration filename, the write must refuse it — writing would
	// overwrite committed content, and the walk would grade sessions from a
	// repo-owned file. The refusal is fail-closed: the spawn still proceeds.
	t.Setenv("SCHEDTAG_ALLOW_LIVE_FABRIC", "1")
	workdir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", workdir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	tracked := "project=committed-lane\nmode=lane\ngrade=declared\nnonce=committed-2026-12-07\n"
	if err := os.WriteFile(filepath.Join(workdir, laneDeclarationFilename), []byte(tracked), 0o600); err != nil {
		t.Fatalf("seed tracked file: %v", err)
	}
	git("init", "-q")
	git("add", laneDeclarationFilename)
	git("commit", "-q", "-m", "track the declaration filename")
	if !laneDeclarationTracked(workdir) {
		t.Fatal("laneDeclarationTracked = false after tracking the file, want true (probe premise)")
	}

	var capturedAuth string
	db := newTestDB(t)
	srv := httptest.NewServer(gatewaySpawnOKHandler(&capturedAuth))
	defer srv.Close()
	spawner := NewSpawner(db, 1)
	spawner.SetGatewayClient(NewGatewayClient(srv.URL, "test-gateway-key", 5*time.Second))
	spawner.SetNoExecFallback(true)
	tick, err := spawner.Spawn(PackedProject{
		Name:    "tracked-path-lane",
		Workdir: workdir,
	}, "tracked-path-lane-2026-12-07-08-09-10")
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if outcome := tick.Wait(); outcome.Status != TickCompleted {
		t.Fatalf("tick outcome = %s, want %s (the refusal is best-effort, never blocking)", outcome.Status, TickCompleted)
	}
	data, err := os.ReadFile(filepath.Join(workdir, laneDeclarationFilename))
	if err != nil {
		t.Fatalf("read tracked declaration: %v", err)
	}
	if string(data) != tracked {
		t.Fatalf("tracked declaration file was overwritten: %q, want %q", data, tracked)
	}
}

func TestSpawnGatewayLaneWritesDeclarationFileBeforePost(t *testing.T) {
	// AC1/AC2 happy path through the real Spawn() gateway branch: the layer-C
	// declaration file must exist and hold the lane born tag + nonce at the
	// moment the POST fires (BEFORE the spawn POST), in the lane workdir the
	// plugin's nearest-up walk starts from. The test-binary hermeticity gate
	// is opted in per arm (SCHED-TAG-001); the workdir is a t.TempDir(), so
	// the "live" write touches test-owned disk only.
	t.Setenv("SCHEDTAG_ALLOW_LIVE_FABRIC", "1")
	unsetMemoryFabricEnvForTest(t)
	workdir := t.TempDir()
	const (
		project = "gateway-tag-lane"
		tickID  = "gateway-tag-lane-2026-12-07-09-10-11"
	)
	path := filepath.Join(workdir, laneDeclarationFilename)

	var (
		mu            sync.Mutex
		fileAtPost    bool
		contentAtPost string
	)
	db := newTestDB(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if data, err := os.ReadFile(path); err == nil {
			fileAtPost = true
			contentAtPost = string(data)
		}
		mu.Unlock()
		var capturedAuth string
		gatewaySpawnOKHandler(&capturedAuth)(w, r)
	}))
	defer srv.Close()
	spawner := NewSpawner(db, 1)
	spawner.SetGatewayClient(NewGatewayClient(srv.URL, "test-gateway-key", 5*time.Second))
	spawner.SetNoExecFallback(true)
	projectRow := PackedProject{Name: project, Workdir: workdir}

	tick, err := spawner.Spawn(projectRow, tickID)
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if outcome := tick.Wait(); outcome.Status != TickCompleted {
		t.Fatalf("tick outcome = %s, want %s", outcome.Status, TickCompleted)
	}
	httpCount, execCount := spawner.SpawnMethodCounts()
	if httpCount != 1 || execCount != 0 {
		t.Fatalf("SpawnMethodCounts = (%d, %d), want (1, 0) — the gateway branch, not exec", httpCount, execCount)
	}
	mu.Lock()
	defer mu.Unlock()
	if !fileAtPost {
		t.Fatal("declaration file did not exist when the POST fired — the write must happen BEFORE the spawn POST")
	}
	tags := nearestUpLaneDeclarationTags(t, workdir)
	want := map[string]string{
		"project": project,
		"mode":    "lane",
		"grade":   "declared",
		"nonce":   tickID,
	}
	for k, v := range want {
		if tags[k] != v {
			t.Fatalf("declaration tag %q = %q, want %q (file seen at POST: %q)", k, tags[k], v, contentAtPost)
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat declaration: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("declaration file mode = %#o, want 600", perm)
	}
}
