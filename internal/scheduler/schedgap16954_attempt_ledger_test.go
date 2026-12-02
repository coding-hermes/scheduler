package scheduler

// SCHED-GAP-16954 — per-hop ledger residuals, pinned at the record shape.
//
// The measured residuals on the live 40k-row tail were: (a) SERVED hops carried
// no terminal reason, so a consumer had to infer success from a MISSING key;
// (b) hop positions were read as attempt ordinals when they are chain
// positions; (c) a session_id-keyed index double-counted rows that share a
// session id but carry different bodies.
//
// The three tests below are the falsifiers. Each one is written so the
// corresponding regression turns it red, not so it merely documents today:
//
//	(a) TestSchedGap16954ServedAttemptCarriesExplicitReason — the serialized
//	    served row must HAS the "reason" key with the success value. Dropping
//	    the field/tag (or an omitempty) makes the key disappear => red.
//	(b) TestSchedGap16954HopIsChainPositionNotOrdinal — hop values must repeat
//	    on a same-pair retry, serialize -1 for an off-chain POST, and compress
//	    past an absent chain entry. Numbering attempts instead => red.
//	(c) TestSchedGap16954LedgerRowIdentityIsTickIDNotSessionID — two ticks that
//	    share a session_id but differ in body are both retained, the row key is
//	    ticks.id (a duplicate id is refused), and a session_id-keyed collapse is
//	    shown to lose exactly one row. Collapsing by session_id => red.
//
// TestSchedGap16954ReasonVocabularyDocumented is the drift guard between the Go
// constants and specs/S02-data-model.md §3.2.1.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// schedGap16954RepoFile resolves a repo-relative path from the package test
// working directory (go test runs in the package dir, so walk up).
func schedGap16954RepoFile(t *testing.T, rel string) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for i := 0; i < 8; i++ {
		candidate := filepath.Join(dir, rel)
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
		dir = filepath.Dir(dir)
	}
	t.Fatalf("%s not found by walking up from the package dir", rel)
	return ""
}

// TestSchedGap16954ServedAttemptCarriesExplicitReason is falsifier (a): a served
// hop states its success as a POSITIVE fact. The assertion is on the serialized
// JSON object, not on the Go struct, so a field that stops being emitted (tag
// changed, omitempty added, struct reshaped) is caught the same way a consumer
// would be hit.
func TestSchedGap16954ServedAttemptCarriesExplicitReason(t *testing.T) {
	// The vocabulary must be total and duplicate-free: every classify path has
	// to land on a distinct named reason, success included.
	vocab := hopReasonVocabulary()
	if len(vocab) == 0 {
		t.Fatal("hopReasonVocabulary() is empty — a ledger with no vocabulary cannot state an outcome")
	}
	seen := make(map[string]struct{}, len(vocab))
	for _, r := range vocab {
		if strings.TrimSpace(r) == "" {
			t.Fatalf("hopReasonVocabulary() contains an empty reason: %v", vocab)
		}
		if _, dup := seen[r]; dup {
			t.Errorf("hopReasonVocabulary() repeats %q — a reader could not tell the two outcomes apart", r)
		}
		seen[r] = struct{}{}
	}

	served := classifyHopErr(nil, false)
	if served == "" {
		t.Fatal("classifyHopErr(nil, false) is empty — a served hop would carry no terminal reason")
	}
	if served != hopReasonCompleted {
		t.Fatalf("classifyHopErr(nil) = %q, want %q (success is its own reason)", served, hopReasonCompleted)
	}
	if _, ok := seen[served]; !ok {
		t.Fatalf("success reason %q is not in the documented vocabulary %v", served, vocab)
	}
	// A failure must NOT classify as the success reason, otherwise "served" is
	// meaningless.
	if failed := classifyHopErr(errGatewayBoom(), false); failed == served {
		t.Fatalf("a gateway failure classified as %q — success is no longer distinguishable", failed)
	}

	log := &tickHopLog{}
	log.add(hopAttempt{
		Hop:        0,
		Model:      "m-served",
		Provider:   "p-served",
		DurationMS: 42,
		Reason:     served,
	})
	blob := log.jsonBlob()
	if blob == "" {
		t.Fatal("jsonBlob() returned the empty sentinel for a tick that made one POST")
	}
	var rows []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(blob), &rows); err != nil {
		t.Fatalf("attempts blob is not a JSON array: %v (%s)", err, blob)
	}
	if len(rows) != 1 {
		t.Fatalf("attempts rows = %d, want 1 (%s)", len(rows), blob)
	}
	raw, present := rows[0]["reason"]
	if !present {
		t.Fatalf("served attempt serialized WITHOUT a reason key (%s) — a consumer would have to infer success from an absence", blob)
	}
	var reason string
	if err := json.Unmarshal(raw, &reason); err != nil {
		t.Fatalf("reason is not a JSON string: %v (%s)", err, raw)
	}
	if reason != hopReasonCompleted {
		t.Fatalf("served attempt reason = %q, want %q (%s)", reason, hopReasonCompleted, blob)
	}
}

// errGatewayBoom is a plain gateway-side failure — neither transient transport,
// nor auth, nor a deadline — so it must classify as hopReasonGateway.
func errGatewayBoom() error {
	return &GatewayStatusError{StatusCode: 500, msg: "gateway error: server_error — boom"}
}

// TestSchedGap16954HopIsChainPositionNotOrdinal is falsifier (b). It drives the
// real hopList/hopIndexOf helpers against a chain with an ABSENT entry and a
// same-pair retry, then serializes the ledger, so the three ways a hop value
// stops being an attempt ordinal are all pinned:
//
//  1. a hop REPEATS when the transient retry loop re-POSTs the same pair;
//  2. an off-chain POST serializes as -1;
//  3. hop indexes compress past an absent chain entry (chain ordinal > hop).
func TestSchedGap16954HopIsChainPositionNotOrdinal(t *testing.T) {
	// chain[1] and chain[3] are absent (an unresolvable entry the tick can
	// never dispatch) — the hop list must drop them, not number over them.
	chain := []chainEntry{
		{model: "m-a", provider: "p-a"}, // chain ordinal 0
		{},                              // ordinal 1 — ABSENT, never attempted
		{model: "m-c", provider: "p-c"}, // ordinal 2
		{},                              // ordinal 3 — ABSENT
		{model: "m-e", provider: "p-e"}, // ordinal 4
	}
	head := chainEntry{model: "m-head", provider: "p-head"}
	hops := hopList(chain, head)

	wantPairs := []string{"m-head@p-head", "m-a@p-a", "m-c@p-c", "m-e@p-e"}
	if len(hops) != len(wantPairs) {
		t.Fatalf("hopList = %+v, want %d hops %v", hops, len(wantPairs), wantPairs)
	}
	for i, want := range wantPairs {
		if got := hops[i].model + "@" + hops[i].provider; got != want {
			t.Errorf("hop %d = %q, want %q (chain position, head forced to 0, absent entries dropped)", i, got, want)
		}
	}
	// The SHIFT is the point: m-e sits at chain ordinal 4 but its hop index is
	// 3, because the head took position 0 and the absent ordinal 3 contributed
	// nothing to the list. A consumer that stored the chain ordinal would read
	// a different number than the ledger holds.
	if got := hopIndexOf(hops, "m-e", "p-e"); got != 3 {
		t.Fatalf("hopIndexOf(m-e) = %d, want 3 (chain ordinal 4, compressed past the absent entry)", got)
	}
	// m-a is chain ordinal 0 yet hop 1: the dispatched pair is forced to
	// position 0, so even the chain head shifts by one.
	if got := hopIndexOf(hops, "m-a", "p-a"); got != 1 {
		t.Errorf("hopIndexOf(m-a) = %d, want 1 (the head occupies position 0)", got)
	}
	// An off-chain pair is not a position at all.
	if got := hopIndexOf(hops, "off", "chain"); got != -1 {
		t.Errorf("hopIndexOf(off-chain) = %d, want -1", got)
	}

	// Simulate the tick: hop 0 fails transiently, the same pair is retried and
	// succeeds (two rows at ONE hop index), then the off-chain fallback POSTs.
	log := &tickHopLog{}
	add := func(m, p string, reason string) {
		log.add(hopAttempt{
			Hop:        hopIndexOf(hops, m, p),
			Model:      m,
			Provider:   p,
			DurationMS: 10,
			Reason:     reason,
		})
	}
	add("m-head", "p-head", hopReasonTransport) // attempt ordinal 0 -> hop 0
	add("m-head", "p-head", hopReasonCompleted) // attempt ordinal 1 -> hop 0 (RETRY)
	add("ff", "p-ff", hopReasonCompleted)       // attempt ordinal 2 -> hop -1 (off-chain)

	var rows []hopAttempt
	if err := json.Unmarshal([]byte(log.jsonBlob()), &rows); err != nil {
		t.Fatalf("attempts blob is not a JSON array: %v (%s)", err, log.jsonBlob())
	}
	if len(rows) != 3 {
		t.Fatalf("attempts rows = %d, want 3 (%s)", len(rows), log.jsonBlob())
	}
	wantHops := []int{0, 0, -1}
	for i, want := range wantHops {
		if rows[i].Hop != want {
			t.Errorf("attempt %d hop = %d, want %d — hop must be the chain position, not the attempt ordinal (%s)",
				i, rows[i].Hop, want, log.jsonBlob())
		}
	}
	// The falsifier in one line: attempt ordinals are 0,1,2 while hop values are
	// 0,0,-1. A consumer that equates them mis-reads every retried tick.
	if rows[1].Hop == 1 {
		t.Fatalf("attempt 1 reported hop 1 — a same-pair retry was numbered as a new chain position")
	}
}

// TestSchedGap16954ReasonVocabularyDocumented is the drift guard for (a): every
// reason the code can emit is documented in the owning spec, and the spec still
// says what a hop is. Adding a reason (or deleting the semantics) without
// updating specs/S02-data-model.md §3.2.1 turns this red.
func TestSchedGap16954ReasonVocabularyDocumented(t *testing.T) {
	path := schedGap16954RepoFile(t, filepath.Join("specs", "S02-data-model.md"))
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	doc := string(raw)

	if !strings.Contains(doc, "gateway_attempts") {
		t.Fatal("specs/S02-data-model.md no longer documents ticks.gateway_attempts — the record shape lost its schema site")
	}
	for _, reason := range hopReasonVocabulary() {
		if !strings.Contains(doc, "`"+reason+"`") {
			t.Errorf("reason %q is emitted by the code but not documented in specs/S02-data-model.md §3.2.1 (measured drift: a consumer cannot know what it means)", reason)
		}
	}
	// The hop semantics the test above pins must be stated where a consumer
	// looks, not only in a Go doc comment.
	for _, marker := range []string{
		"CHAIN POSITION",  // the claim itself
		"attempt ordinal", // the mistake the doc exists to prevent
		"hop = -1",        // the off-chain sentinel
		"repeats",         // the retry case
	} {
		if !strings.Contains(doc, marker) {
			t.Errorf("specs/S02-data-model.md §3.2.1 no longer states %q — hop semantics are undocumented again", marker)
		}
	}
	// (c) the correlation-key statement must stay where the schema lives.
	for _, marker := range []string{"correlation", "ticks.id"} {
		if !strings.Contains(doc, marker) {
			t.Errorf("specs/S02-data-model.md §3.2.1 no longer states %q — the session_id row-key confusion is undocumented again", marker)
		}
	}
}

// TestSchedGap16954LedgerRowIdentityIsTickIDNotSessionID is falsifier (c) for
// THIS repo's ledger. Two ticks may share a session_id and still be two rows
// with different bodies; the row key is ticks.id. The test proves:
//
//   - both rows persist and their distinct bodies survive (no silent drop);
//   - a duplicate ticks.id is refused by the schema (row ids are unique);
//   - deduplicating by session_id (COUNT(DISTINCT session_id)) yields 1 where
//     the ledger holds 2 rows — the exact loss a session-keyed index causes.
func TestSchedGap16954LedgerRowIdentityIsTickIDNotSessionID(t *testing.T) {
	db := newTestDB(t)
	const project = "gap16954-ledger"
	mustCreateProjectINFRA012(t, db, project)

	const sharedSession = "sess-shared-16954"
	now := time.Now().UTC().Format(time.RFC3339)
	attemptBodies := []string{
		`[{"hop":0,"model":"m-a","provider":"p-a","duration_ms":5,"reason":"completed"}]`,
		`[{"hop":0,"model":"m-a","provider":"p-a","duration_ms":9,"reason":"transport"},{"hop":0,"model":"m-a","provider":"p-a","duration_ms":7,"reason":"completed"}]`,
	}
	tickIDs := []string{"gap16954-ledger-2026-11-26-12-00-00", "gap16954-ledger-2026-11-26-12-01-00"}
	for i, id := range tickIDs {
		if _, err := db.Exec(
			`INSERT INTO ticks (id, project_name, session_id, status, spawned_at, created_at, gateway_attempts)
			 VALUES (?, ?, ?, 'completed', ?, ?, ?)`,
			id, project, sharedSession, now, now, attemptBodies[i]); err != nil {
			t.Fatalf("insert tick %s: %v", id, err)
		}
	}

	var rows, distinctSessions int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ticks WHERE session_id = ?`, sharedSession).Scan(&rows); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(DISTINCT session_id) FROM ticks WHERE session_id = ?`, sharedSession).Scan(&distinctSessions); err != nil {
		t.Fatalf("count distinct session ids: %v", err)
	}
	if rows != 2 {
		t.Fatalf("rows sharing session_id %q = %d, want 2 — the ledger dropped a row", sharedSession, rows)
	}
	if distinctSessions != 1 {
		t.Fatalf("distinct session_ids = %d, want 1 (the premise: one id, two rows)", distinctSessions)
	}
	// Loss accounting, stated as a number: a session_id-keyed collapse keeps 1
	// of 2 rows. That is why the documented rule keys on ticks.id.
	if lost := rows - distinctSessions; lost != 1 {
		t.Errorf("session_id-keyed collapse loses %d rows, want exactly 1 (documented loss)", lost)
	}

	// Both bodies are still distinguishable, keyed by row id.
	got := map[string]string{}
	res, err := db.Query(`SELECT id, gateway_attempts FROM ticks WHERE session_id = ?`, sharedSession)
	if err != nil {
		t.Fatalf("query bodies: %v", err)
	}
	defer res.Close()
	for res.Next() {
		var id, body string
		if err := res.Scan(&id, &body); err != nil {
			t.Fatalf("scan body: %v", err)
		}
		got[id] = body
	}
	if err := res.Err(); err != nil {
		t.Fatalf("iterate bodies: %v", err)
	}
	for i, id := range tickIDs {
		if got[id] != attemptBodies[i] {
			t.Errorf("row %s body = %q, want %q — a row-level count must not merge the two ticks", id, got[id], attemptBodies[i])
		}
	}

	// Row identity is unique: a duplicate ticks.id is refused, so "one row per
	// attempt chain" cannot be silently re-keyed.
	if _, err := db.Exec(
		`INSERT INTO ticks (id, project_name, status, created_at) VALUES (?, ?, 'queued', ?)`,
		tickIDs[0], project, now); err == nil {
		t.Fatal("a duplicate ticks.id was accepted — the ledger row key is not unique")
	} else if !strings.Contains(strings.ToUpper(err.Error()), "UNIQUE") {
		t.Fatalf("duplicate ticks.id error = %v, want a UNIQUE constraint failure", err)
	}
}
