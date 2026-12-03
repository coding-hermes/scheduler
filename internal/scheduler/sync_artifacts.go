package scheduler

// SCHED-GAP-17121 — the sync family's artifact is a DuckBrain key, and the
// 1680/1651 counters could not see it. Three verified sync ticks were booked
// dry_run/no_changes with commits=0 while their own final message listed the
// keys they wrote:
//
//	consensus-sync-2026-12-01-08-41-41  7 keys (incl /sync/consensus/last-success)
//	lore-sync-2026-12-01-08-10-10       6 keys (incl /sync/lore/last-success) + preflight
//	dagger-v2-sync-2026-12-01-07-28-46  7 keys (incl /sync/axiom/last-success), commits=0
//
// ROOT CAUSE (proved on the live state store, not inferred): the counter's
// measurement seam assumes the gateway session is keyed by the tick id
// (`session_key == tickID`). That was true of the legacy spawn transport; it
// stopped being true around 2026-10-30. The api_server transport keys sessions
// as `agent:main:api_server:dm:<uuid>` and carries the tick id in the session
// TITLE ("DuckBrain sync tick for consensus-sync-…"). So
// countMemoryKeysInSession's exact session_key lookup matched ZERO rows and
// returned 0 — an unresolvable session, not an observed absence of writes.
// Two of the three ticks ARE resolvable that way; dagger-v2-sync has no session
// row at all (its transcript was never persisted), so resolution alone cannot
// cover the family.
//
// Second, independent gap: even with the session resolved, the write RULES
// miss the sync family's actual write surface. The lanes do not use an MCP
// memory tool (the 1680 name rule) and do not hand-roll `curl -X POST
// /api/memories` (the 1651 curl rule) — they run stdlib helper scripts
// (`http-post-memory.py`, `duckbrain-verified-batch-writer.py`, …). Measured
// on the consensus transcript: 9 `http-post-memory.py` invocations, 0 curl
// POSTs, 0 memory-tool calls.
//
// THE SIGNAL THIS FILE ADDS, for SYNC-FAMILY lanes only (lane name ends in
// `-sync`, so foreman lanes never enter this code and keep git-artifact
// semantics):
//
//  1. DUCK BRAIN MIRROR (exact, preferred): the storage-of-record keeps one
//     JSONL row per key at <duckbrain>/namespaces/<ns>/<domain>/<YYYY-MM>/
//     current.jsonl, and every sync-lane write stamps
//     attributes.dispatch_token = the tick id. Counting the rows that carry
//     THIS tick's id is exact per-tick attribution — it is the same class of
//     evidence the lane's own closeout quotes ("Keys written: 7"), and it
//     works for a tick with no transcript at all. Local file reads only: no
//     network call, no query on the DuckBrain server, no admission-path cost.
//     Measured cost on the live mirror: 169 files / 3.6k rows / ~26 ms.
//
//  2. SESSION TRANSCRIPT (floor, fallback): when no local mirror is present
//     (DuckBrain hosted elsewhere), the tick's session is resolved by tick id
//     in session_key OR in the session title, and the write-call rules are
//     extended with the helper-script rule. This counts CALLS, so it is a
//     floor, never an exact key count — a batch-writer invocation counts once.
//
// Both legs fail to 0 on any failure: an unmeasurable sync tick falls back to
// the git artifacts (dry_run), it never fabricates a committed verdict — the
// SCHED-GAP-1652 doctrine. A sync tick that wrote nothing reads 0 from both
// legs and stays dry_run, which is the row's other binding condition.

import (
	"context"
	"database/sql"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/coding-hermes/scheduler/internal/database"
)

const (
	// syncLaneSuffix is the lane-family marker. Explicit by name, never
	// inferred from workdir or namespace: the family gate is what keeps
	// foreman lanes on git artifacts only (this row's leg 5).
	syncLaneSuffix = "-sync"

	// duckbrainMirrorRootEnv overrides the DuckBrain storage-of-record root
	// for tests and for hosts that place it outside $HOME.
	duckbrainMirrorRootEnv = "SCHEDULER_DUCKBRAIN_ROOT"

	// syncMirrorTailBytes bounds how much of one current.jsonl is read. Rows
	// are appended, so a tick's own rows sit at EOF; 256 KiB covers hundreds
	// of rows. A short file is read whole.
	syncMirrorTailBytes = 256 << 10

	// syncMirrorMaxNamespaces / syncMirrorMaxFiles bound the walk so a
	// pathological store (thousands of namespaces) can never turn one tick's
	// completion into an unbounded scan. Hitting a cap under-reports, which
	// falls back to the git artifacts.
	syncMirrorMaxNamespaces = 4096
	syncMirrorMaxFiles      = 8192
)

// syncArtifactEvidence is what the sync-family probe found for one tick.
type syncArtifactEvidence struct {
	// Keys is the number of DuckBrain key writes credited to this tick.
	Keys int
	// Marker is the /sync/ row seen (usually /sync/<ns>/last-success), when
	// the evidence carries one — the lane's own success marker.
	Marker string
	// Source names which leg produced Keys: "duckbrain-mirror" (exact
	// persisted rows) or "session-transcript" (write-call floor).
	Source string
}

// isSyncFamilyLane reports whether a project name is a SYNC-FAMILY lane — the
// family whose deliverable is DuckBrain keys rather than commits. Detection is
// the explicit `-sync` name suffix; nothing about workdir or namespace is
// consulted, so a foreman lane can never inherit this leg.
func isSyncFamilyLane(project string) bool {
	p := strings.ToLower(strings.TrimSpace(project))
	return len(p) > len(syncLaneSuffix) && strings.HasSuffix(p, syncLaneSuffix)
}

// duckbrainMirrorRoot returns the DuckBrain storage-of-record root
// (<root>/namespaces/<ns>/<domain>/<YYYY-MM>/current.jsonl). Empty when the
// home directory is unresolvable — the caller then reads 0.
func duckbrainMirrorRoot() string {
	if v := strings.TrimSpace(os.Getenv(duckbrainMirrorRootEnv)); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, "duckbrain")
}

// countTickMemoryKeys is the per-tick DuckBrain key-write artifact count the
// outcome classifier records (SCHED-GAP-1680 column, SCHED-GAP-17121 signal).
//
// Precedence:
//  1. the legacy counter — tick-id session_key, memory-tool and curl rules —
//     runs for EVERY lane, unchanged (a foreman that writes keys is credited
//     the way it always was);
//  2. for SYNC-FAMILY lanes only, the exact mirror leg (then the
//     title-resolved transcript floor) is compared against it and the LARGER
//     count is recorded — a sync lane that wrote through a memory tool AND the
//     helper scripts is credited with the exact persisted row count, which the
//     legacy call-count can only under-report.
//
// A non-sync lane therefore observes exactly the pre-17121 value: 0 unless the
// legacy rules counted a write. That is leg 5, pinned by test.
func countTickMemoryKeys(tickID, project string, start, end time.Time) int {
	legacy := countMemoryKeysInSession(tickID)
	if !isSyncFamilyLane(project) || strings.TrimSpace(tickID) == "" {
		return legacy
	}
	ev := syncFamilyWriteEvidence(tickID, start, end)
	if ev.Keys > legacy {
		log.Printf("SYNC-ARTIFACT: %s counted %d DuckBrain key write(s) from %s (marker %q) — sync-family artifact, not a no-op (SCHED-GAP-17121)",
			tickID, ev.Keys, ev.Source, ev.Marker)
		return ev.Keys
	}
	return legacy
}

// syncFamilyWriteEvidence runs the two sync-family legs in precedence order.
func syncFamilyWriteEvidence(tickID string, start, end time.Time) syncArtifactEvidence {
	months := mirrorMonths(start, end)
	if keys, marker := countMirrorRowsAttributedToTick(tickID, months); keys > 0 {
		return syncArtifactEvidence{Keys: keys, Marker: marker, Source: "duckbrain-mirror"}
	}
	if keys := countSyncTickTranscriptWrites(tickID, start, end); keys > 0 {
		return syncArtifactEvidence{Keys: keys, Source: "session-transcript"}
	}
	return syncArtifactEvidence{}
}

// mirrorMonths returns the YYYY-MM partitions a tick's rows can land in — the
// month it started and the month it finished (a late-night tick crosses the
// boundary), deduplicated.
func mirrorMonths(start, end time.Time) []string {
	if start.IsZero() {
		return nil
	}
	if end.IsZero() || end.Before(start) {
		end = start
	}
	out := []string{start.UTC().Format("2006-01")}
	if m := end.UTC().Format("2006-01"); m != out[0] {
		out = append(out, m)
	}
	return out
}

// countMirrorRowsAttributedToTick counts persisted DuckBrain key rows whose
// attributes carry THIS tick id, and reports the /sync/ marker among them.
//
// The match is the exact JSON attribute `"dispatch_token":"<tickID>"` — the
// stamp every sync-lane write protocol sets. It never matches on the tick id
// appearing in a row's prose content, so a retrospective row that merely
// mentions another tick is not credited to it.
func countMirrorRowsAttributedToTick(tickID string, months []string) (int, string) {
	if strings.TrimSpace(tickID) == "" || len(months) == 0 {
		return 0, ""
	}
	root := duckbrainMirrorRoot()
	if root == "" {
		return 0, ""
	}
	nsRoot := filepath.Join(root, "namespaces")
	namespaces, err := os.ReadDir(nsRoot)
	if err != nil {
		return 0, ""
	}
	needle := `"dispatch_token":"` + tickID + `"`
	monthSet := make(map[string]bool, len(months))
	for _, m := range months {
		monthSet[m] = true
	}
	rows, marker, files := 0, "", 0
	for i, ns := range namespaces {
		if i >= syncMirrorMaxNamespaces || files >= syncMirrorMaxFiles {
			break
		}
		if !ns.IsDir() {
			continue
		}
		domains, err := os.ReadDir(filepath.Join(nsRoot, ns.Name()))
		if err != nil {
			continue
		}
		for _, dom := range domains {
			if files >= syncMirrorMaxFiles {
				break
			}
			if !dom.IsDir() {
				continue
			}
			for _, month := range months {
				if !monthSet[month] {
					continue
				}
				path := filepath.Join(nsRoot, ns.Name(), dom.Name(), month, "current.jsonl")
				n, mk, ok := countRowsInMirrorFile(path, needle)
				if !ok {
					continue
				}
				files++
				rows += n
				// Same preference across partitions: the canonical
				// last-success marker wins over a write-test/flat closeout
				// row found in an earlier partition.
				if mk != "" {
					if marker == "" || (!strings.Contains(marker, "last-success") && strings.Contains(mk, "last-success")) {
						marker = mk
					}
				}
			}
		}
	}
	return rows, marker
}

// countRowsInMirrorFile counts needle-carrying lines in the TAIL of one
// current.jsonl and extracts the /sync/ key of the last one seen. ok=false
// means the file does not exist (not an error — most namespace/domain/month
// combinations are empty).
func countRowsInMirrorFile(path, needle string) (count int, marker string, ok bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		return 0, "", false
	}
	off := int64(0)
	if info.Size() > syncMirrorTailBytes {
		off = info.Size() - syncMirrorTailBytes
	}
	if off > 0 {
		if _, err := f.Seek(off, io.SeekStart); err != nil {
			return 0, "", false
		}
	}
	buf, err := io.ReadAll(f)
	if err != nil || len(buf) == 0 {
		return 0, "", false
	}
	for _, line := range strings.Split(string(buf), "\n") {
		if !strings.Contains(line, needle) {
			continue
		}
		count++
		// Prefer the canonical success marker over any other /sync/ row the
		// tick wrote (write-test / flat closeout): the log line should name
		// the marker the lane's own protocol treats as proof of success.
		if cand := syncMarkerKeyInRow(line); cand != "" {
			if marker == "" || (!strings.Contains(marker, "last-success") && strings.Contains(cand, "last-success")) {
				marker = cand
			}
		}
	}
	return count, marker, true
}

// syncMarkerKeyInRow extracts the `"key":"/sync/…"` value of a row, when the
// row is the lane's success marker. Parsing is deliberately shallow: this is a
// log line, not a contract, and a miss only costs a nicer log message.
func syncMarkerKeyInRow(line string) string {
	const field = `"key":"/sync/`
	i := strings.Index(line, field)
	if i < 0 {
		return ""
	}
	rest := line[i+len(`"key":"`):]
	if j := strings.IndexByte(rest, '"'); j > 0 {
		return rest[:j]
	}
	return ""
}

// memoryWriteScripts are the sync family's write helpers — the surface neither
// the 1680 tool-NAME rule nor the 1651 curl rule can see. Each entry is a
// filename (or filename+subcommand) whose presence in a terminal call means at
// least one DuckBrain key write was attempted. Verify-only helpers
// (db-get-key.py, *-verify*, duckbrain-http.py get) are deliberately absent.
var memoryWriteScripts = []string{
	"http-post-memory.py",                // one key per call
	"db-post-key.py",                     // one key per call
	"duckbrain-http.py post",             // one key per call (subcommand form)
	"duckbrain-http.py put",              // update of an existing key
	"sync-write-batch.py",                // batch: >=1 key per call
	"duckbrain-write-batch.py",           // batch
	"duckbrain_write_batch.sh",           // batch
	"duckbrain-verified-batch-writer.py", // verified batch
	"focused-sync-batch-write.py",        // batch
	"sync-write-batch.sh",                // batch
}

// countScriptMemoryWritesInArgs counts DuckBrain write-helper invocations in
// one terminal call's arguments. A batch helper counts ONE — the exact key
// count is the mirror leg's job; this leg is a floor used only when no mirror
// is readable, and inflating it would be dishonest.
func countScriptMemoryWritesInArgs(rawArgs string) int {
	if rawArgs == "" {
		return 0
	}
	lowered := strings.ToLower(rawArgs)
	if !strings.Contains(lowered, "duckbrain") && !strings.Contains(lowered, "sync-write-batch") &&
		!strings.Contains(lowered, "http-post-memory") && !strings.Contains(lowered, "db-post-key") &&
		!strings.Contains(lowered, "focused-sync-batch-write") {
		return 0
	}
	n := 0
	for _, script := range memoryWriteScripts {
		n += strings.Count(lowered, script)
	}
	return n
}

// countSyncTickTranscriptWrites resolves a sync tick's gateway session and
// counts its DuckBrain write calls. The session lookup is the root-cause fix:
// the tick id lives in session_key for legacy spawns and in the session TITLE
// for the api_server transport, so both are matched inside the tick's own time
// window (the LIKE only ever runs over that window's rows).
func countSyncTickTranscriptWrites(tickID string, start, end time.Time) int {
	path := hermesStateDBPath()
	if path == "" {
		return 0
	}
	if _, err := os.Stat(path); err != nil {
		return 0
	}
	if start.IsZero() {
		return 0
	}
	if end.IsZero() || end.Before(start) {
		end = start.Add(2 * time.Hour)
	}
	sdb, err := database.OpenHermesStateReadOnly(path)
	if err != nil {
		return 0
	}
	defer sdb.Close()
	ctx, cancel := context.WithTimeout(context.Background(), hermesGuardQueryTimeout)
	defer cancel()

	like := "%" + tickID + "%"
	var sessionID string
	err = sdb.QueryRowContext(ctx, `
SELECT id FROM sessions
WHERE (session_key = ? OR title LIKE ? OR display_name LIKE ?)
  AND started_at BETWEEN ? AND ?
ORDER BY started_at DESC LIMIT 1`,
		tickID, like, like,
		float64(start.Add(-10*time.Minute).Unix()), float64(end.Add(10*time.Minute).Unix()),
	).Scan(&sessionID)
	if err != nil {
		if err != sql.ErrNoRows {
			log.Printf("SYNC-ARTIFACT: %s session resolve failed: %v (reading 0)", tickID, err)
		}
		return 0
	}
	keys, err := scanMemoryWriteCalls(ctx, sdb, sessionID, true)
	if err != nil {
		log.Printf("SYNC-ARTIFACT: %s transcript scan failed: %v (reading 0)", tickID, err)
		return 0
	}
	return keys
}

// scanMemoryWriteCalls counts memory-write calls in one session's assistant
// rows. includeScriptWrites adds the sync family's helper-script rule; the
// legacy caller (countMemoryKeysInSession) keeps it off so pre-17121 lane
// semantics are byte-identical.
func scanMemoryWriteCalls(ctx context.Context, sdb *sql.DB, sessionID string, includeScriptWrites bool) (int, error) {
	rows, err := sdb.QueryContext(ctx, `
SELECT COALESCE(tool_calls, '')
FROM messages
WHERE session_id = ?
ORDER BY timestamp DESC LIMIT 200`, sessionID)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	keys := 0
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			continue
		}
		for _, c := range callsFromAssistantRow(raw) {
			if memoryWriteToolName(c.name) {
				keys++
				continue
			}
			keys += countCurlMemoryPostsInArgs(c.args)
			if includeScriptWrites {
				keys += countScriptMemoryWritesInArgs(c.args)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	return keys, nil
}
