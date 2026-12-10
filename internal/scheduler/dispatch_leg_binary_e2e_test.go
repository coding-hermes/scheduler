package scheduler

// SCHED-GAP-16983 — the operator surface and the correlation contract, on ONE
// scratch bus, with the REAL binary.
//
// AC3 · the real cmd/scheduler-dispatch binary hands ONE unit of work out on
//   the scratch relay exactly as an operator runs it (a separate process,
//   argv + env), and the hand-out carries the correlation keys the receive
//   leg matches on: payload.corr_id == request_id == idempotency_key,
//   payload.reply_to naming the scheduler's inbox, and the directive as
//   text_b64. A reply carrying the hand-out's correlation key is matched by
//   the SHIPPED correlation path, and the tick awaiting on the same bus
//   completes.
//
// AC4 · a reply whose correlation key names no outstanding hand-out NEVER
//   completes anything: it is counted, named by the key it claimed in the
//   unmatched-reply line, and explicitly settled (acked — nothing outstanding
//   claims it) instead of silently closing a tick or rotting on the lease.
//
// WHAT IS DRIVEN, PRECISELY. The hand-out half runs as the real binary (its
// own process). The receive half runs as the shipped library the daemon
// calls — the rig's SlotPool → dispatchRemote → awaitDispatchReply — against
// the same scratch relay, where the answering agent's completion materialises
// when the scheduler first reads its inbox (the live fleet's ordering:
// dispatch → poller → agent runs → reply). The CLI-produced hand-out's own
// completion is proven through the same matcher and verdict reader the leg
// uses, against a receipt recorded with exactly the fields dispatchRemote
// records from a relay accept.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coding-hermes/scheduler/internal/bus"
	"github.com/coding-hermes/scheduler/internal/database"
)

// buildSchedulerDispatchBinary compiles the shipped operator surface, so the
// E2E exercises the process an operator actually runs — argv parsing, env
// resolution, main — not the in-process run() seam.
func buildSchedulerDispatchBinary(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	// <repo>/internal/scheduler/<this file> → <repo>.
	root := filepath.Dir(filepath.Dir(filepath.Dir(thisFile)))
	bin := filepath.Join(t.TempDir(), "scheduler-dispatch")
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/scheduler-dispatch")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build the real scheduler-dispatch binary: %v\n%s", err, out)
	}
	return bin
}

// runBinaryOnScratchBus runs the real binary with a HERMETIC environment: the
// lane shell's ambient CRIER_* / SCHEDULER_* variables must not reach it, or
// the run is measuring the host's config instead of this test's bus.
func runBinaryOnScratchBus(t *testing.T, bin string, args ...string) (string, int) {
	t.Helper()
	keep := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		switch strings.SplitN(kv, "=", 2)[0] {
		case "CRIER_URL", "CRIER_AUTH_TOKEN", "CRIER_REPLY_TO", "SCHEDULER_CONFIG", "SCHEDULER_ID":
			continue
		}
		keep = append(keep, kv)
	}
	private := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	der, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(t.TempDir(), "agent.pem")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}
	keep = append(keep, "CRIER_AGENT_ID=test-sched-inbox", "CRIER_AGENT_KEY_FILE="+keyPath)
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(bin, args...)
	cmd.Env = keep
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	code := 0
	if err != nil {
		exit, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("run %s: %v\nstderr=%s", bin, err, stderr.String())
		}
		code = exit.ExitCode()
	}
	return stdout.String(), code
}

// dispatcherCompletionBody is the completion envelope the fleet dispatcher
// posts (crier-fleet dispatcher.py reply_body), INCLUDING the corr_id echo
// that SCHED-GAP-16983 adds: in_reply_to for the relay's message id, corr_id
// for the hand-out's correlation key, the answer base64 — never the task body.
func dispatcherCompletionBody(t *testing.T, messageID, corrID, answer string, ok bool) map[string]any {
	t.Helper()
	body := map[string]any{
		"in_reply_to": messageID,
		"agent":       "helix-agent",
		"ok":          ok,
		"seconds":     1.5,
		"task_len":    len("the directive"),
		"reply_b64":   base64.StdEncoding.EncodeToString([]byte(answer)),
		"reply_len":   len(answer),
	}
	if corrID != "" {
		body["corr_id"] = corrID
	}
	if !ok {
		body["error_b64"] = body["reply_b64"]
	}
	return body
}

func TestDispatchE2E_BinaryHandOutOnScratchBusIsCompletedByAKeyedReply(t *testing.T) {
	bin := buildSchedulerDispatchBinary(t)

	relay := newFakeRelay(t, "test-sched-inbox", "helix-agent", "TICK ANSWER: shipped the fix")
	// CF-355: the live dispatcher always sends a boolean ok; the fixture conforms.
	yes := true
	relay.agentOK = &yes
	_, pool, _, gatewayHits, _ := newDispatchTestRig(t, relay, true)

	const cliCorr = "0190a000-0000-7000-8000-000000000009"

	// ── the surface refuses to emit an uncorrelatable hand-out at all ──
	// The original defect (SCHED-GAP-16983's premise): a hand-out with no
	// reply target can never be matched to its producer. The shipped surface
	// exits 2 (usage/config) and attempts nothing rather than emit one.
	var called bool
	unwired := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	defer unwired.Close()
	outNoReply, codeNoReply := runBinaryOnScratchBus(t, bin,
		"helix-agent", "--lane", "helix", "--board", "/b/tasks.jsonl",
		"--url", unwired.URL, "--scheduler-id", "test-sched",
	)
	if codeNoReply != 2 {
		t.Errorf("hand-out with no reply target: exit %d (stdout=%s), want 2 (usage/config, nothing attempted)", codeNoReply, outNoReply)
	}
	if called {
		t.Error("a dispatch with no reply target reached a relay — an uncorrelatable hand-out was emitted")
	}

	// ── AC3, hand-out half: the REAL binary dispatches onto the scratch bus ──
	out, code := runBinaryOnScratchBus(t, bin,
		"helix-agent",
		"--lane", "helix", "--board", "/b/tasks.jsonl", "--workdir", "/w",
		"--corr-id", cliCorr, "--reply-to", "test-sched-inbox",
		"--scheduler-id", "test-sched", "--url", relay.url(),
		"--text", "carry this directive",
	)
	if code != 0 {
		t.Fatalf("scheduler-dispatch exit %d, want 0 (accepted)\nstdout=%s", code, out)
	}
	for _, want := range []string{"DISPATCHED", "agent=helix-agent", "corr=" + cliCorr, "transport=inbox"} {
		if !strings.Contains(out, want) {
			t.Errorf("receipt line missing %q:\n%s", want, out)
		}
	}

	// The scratch bus recorded the hand-out with the correlation contract on
	// the wire: the keys the receive leg matches on, from the binary's body.
	if n := len(relay.dispatches); n != 1 {
		t.Fatalf("hand-outs = %d, want exactly 1 (the CLI's) before the tick", n)
	}
	d := relay.dispatches[0]
	if d.agent != "helix-agent" {
		t.Errorf("hand-out agent = %q, want helix-agent", d.agent)
	}
	if d.payload["corr_id"] != cliCorr || d.requestID != cliCorr || d.idempotencyKey != cliCorr {
		t.Errorf("correlation keys = payload.corr_id %v / request_id %q / idempotency_key %q, want %q on all three",
			d.payload["corr_id"], d.requestID, d.idempotencyKey, cliCorr)
	}
	if d.payload["reply_to"] != "test-sched-inbox" {
		t.Errorf("payload.reply_to = %v, want the scheduler's inbox identity", d.payload["reply_to"])
	}
	enc, _ := d.payload["text_b64"].(string)
	if dec, err := base64.StdEncoding.DecodeString(enc); err != nil || string(dec) != "carry this directive" {
		t.Errorf("text_b64 = %q (decode err %v), want the operator's directive", enc, err)
	}

	// ── AC3, the CLI hand-out is completable by a reply carrying its key ──
	// The receipt recorded from this accept carries exactly the fields
	// dispatchRemote records (agent used, corr, relay message id); the shipped
	// matcher must tie the dispatcher's completion body to it.
	cliReceipt := bus.DispatchReceipt{AgentID: d.agent, CorrID: cliCorr, MessageID: d.messageID}
	cliAnswer := dispatcherCompletionBody(t, d.messageID, cliCorr, "CLI WORK: done", true)
	raw, err := json.Marshal(cliAnswer)
	if err != nil {
		t.Fatalf("marshal completion body: %v", err)
	}
	payload, matched := correlateDispatchReply(bus.InboxMessage{
		ID:            "reply-cli",
		PayloadBase64: base64.StdEncoding.EncodeToString(raw),
	}, cliReceipt)
	if !matched {
		t.Fatalf("a reply carrying the CLI hand-out's correlation key did not correlate: body=%s receipt=%+v", raw, cliReceipt)
	}
	if ok, why := dispatchReplyVerdict(payload); !ok {
		t.Errorf("the correlated completion's verdict = false (%s), want a completing verdict", why)
	}
	if got := dispatchReplyText(payload); got != "CLI WORK: done" {
		t.Errorf("the correlated completion's answer = %q, want the decoded reply_b64", got)
	}

	// ── AC4 + AC3 completion: a tick awaits on the SAME bus ──
	// The CLI work's completion is parked in the scheduler's inbox BEFORE the
	// tick's await first polls (the stray), so the first batch leases it next
	// to the tick's own answer. Correlation is by identity, never arrival:
	// the stray must not close the tick, and must be named by its key.
	relay.preseed = []fakeMsg{{
		id:     "reply-cli",
		sender: "helix-agent",
		payload: mustJSON(t, dispatcherCompletionBody(t, d.messageID, cliCorr,
			"CLI WORK: done", true)),
	}}

	db := pool.spawner.db
	pool.Spawn(PackedProject{Name: "helix", Workdir: "/tmp/helix"}, time.Now(), true, db)

	row := waitForTerminalTick(t, db, "helix", 30*time.Second)
	if row.Status != "completed" {
		t.Fatalf("tick status = %q (error %q), want completed via its OWN keyed reply", row.Status, row.Err)
	}

	// The tick completed on ITS reply (keyed to the tick's hand-out), and the
	// stray keyed to the CLI hand-out was settled — both left the lease.
	_, _, acks := relay.counts()
	if !slicesContain(acks, "reply-1") {
		t.Errorf("acks = %v, want the tick's own answer acked", acks)
	}
	if !slicesContain(acks, "reply-cli") {
		t.Errorf("acks = %v, want the CLI-keyed stray settled (acked — no outstanding hand-out claims it)", acks)
	}

	// The receipt names the orphaned key in the unmatched-reply line, and the
	// answer it carries is the TICK's, never the stray's.
	rec, ok, err := database.TickDispatchForTick(context.Background(), db, row.ID)
	if err != nil || !ok {
		t.Fatalf("tick_dispatch row for %s: ok=%v err=%v", row.ID, ok, err)
	}
	if rec.State != database.DispatchStateReplied {
		t.Errorf("receipt state = %q, want replied", rec.State)
	}
	for _, want := range []string{
		"TICK ANSWER: shipped the fix",
		"[dispatch-inbox] seen=2 correlated=1 uncorrelated=1 keys=" + cliCorr + " acked=1 deferred=0",
	} {
		if !strings.Contains(rec.Reply, want) {
			t.Errorf("receipt reply = %q, want it to carry %q", rec.Reply, want)
		}
	}
	if strings.Contains(rec.Reply, "CLI WORK: done") {
		t.Errorf("the stray's answer body reached the tick — an uncorrelated reply must never contribute its payload: %q", rec.Reply)
	}

	// NO FALLBACK: not one request reached the shared gateway.
	if n := atomic.LoadInt64(gatewayHits); n != 0 {
		t.Errorf("gateway saw %d requests — a remote lane must never fall back", n)
	}
}
