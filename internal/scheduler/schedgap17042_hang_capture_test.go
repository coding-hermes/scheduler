package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// SCHED-GAP-17042 — capture-first gateway-hang diagnostics.
//
// The gate arm drives a no-progress window against a SCRATCH gateway (an
// in-process httptest SSE server that sends nothing) and requires all three
// artifacts to appear WITHIN one watchdog interval — before the idle
// deadline can abort the turn. The negative control drives a
// slow-but-eventually-successful request (real events inside every
// threshold window) and requires ZERO artifacts. The knob is the
// library-default OFF convention: every test arms it explicitly and
// restores 0 on cleanup, and the knob-off arm proves embedding behavior is
// unchanged (no artifacts, ever).

// hangCaptureArm arms the capture knob at d for the duration of the test.
func hangCaptureArm(t *testing.T, d time.Duration) {
	t.Helper()
	SetGatewayHangCaptureAfter(d)
	t.Cleanup(func() { SetGatewayHangCaptureAfter(0) })
}

// hangCaptureWorld points the artifact dir and the gateway log family at
// per-test scratch paths and seeds the gateway log with timestamped lines:
// one DEBUG line inside every window (now-1s), one INFO line inside, and
// one INFO line 10 minutes back (outside any test window).
func hangCaptureWorld(t *testing.T) (dir, logPath string) {
	t.Helper()
	dir = t.TempDir()
	logPath = filepath.Join(dir, "gateway.log")
	t.Setenv(envGatewayHangDir, dir)
	t.Setenv(envGatewayHangLog, logPath)
	stamp := func(ago time.Duration) string {
		return time.Now().Add(-ago).Format("2006-01-02 15:04:05,000")
	}
	lines := []string{
		stamp(10*time.Minute) + " INFO hermes_plugins.foreman: pre-window noise that must never appear",
		stamp(1*time.Second) + " DEBUG hermes.platform: turn loop entered stream mode (debug level evidence)",
		stamp(500*time.Millisecond) + " INFO hermes.platform: POST /v1/responses accepted",
	}
	if err := os.WriteFile(logPath, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatalf("seed gateway log: %v", err)
	}
	return dir, logPath
}

// hangArtifacts lists the gateway-hang-* artifact files in dir by suffix.
func hangArtifacts(t *testing.T, dir, suffix string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, "gateway-hang-*"+suffix))
	if err != nil {
		t.Fatalf("glob artifacts: %v", err)
	}
	return matches
}

// hangGatewaySSE starts the scratch gateway. hang=true answers with open
// SSE headers and then NEVER writes a byte (the pure hang); hang=false
// streams one real event every gap, then the terminal completed envelope.
func hangGatewaySSE(t *testing.T, hang bool, gap time.Duration) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/debug/pprof/") {
			// Realistic scratch gateway: no pprof surface (the Python
			// gateway has none either) — the probe must fail fast, not
			// hang the snapshot.
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Hermes-Session-Id", "sess-17042-scratch")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		flusher.Flush()
		if hang {
			<-r.Context().Done() // the hang: headers open, zero bytes after
			return
		}
		for i := 0; i < 5; i++ {
			fmt.Fprintf(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"tick %d\"}\n\n", i)
			flusher.Flush()
			select {
			case <-time.After(gap):
			case <-r.Context().Done():
				return
			}
		}
		fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-17042\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}}\n\n")
		flusher.Flush()
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestSCHEDGAP17042_PIDResolverFindsListener pins the /proc port→pid
// resolver against a REAL listening socket: the test's own httptest
// listener. An unused port resolves to 0.
func TestSCHEDGAP17042_PIDResolverFindsListener(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	if got := pidListeningOnAddr(srv.URL); got != os.Getpid() {
		t.Fatalf("pidListeningOnAddr(%s) = %d, want the test process pid %d", srv.URL, got, os.Getpid())
	}
	if got := pidListeningOnAddr("http://127.0.0.1:1"); got != 0 {
		t.Fatalf("pidListeningOnAddr(unbound port) = %d, want 0", got)
	}
}

// TestSCHEDGAP17042_MemArtifactShape pins artifact 2 against a real process
// (the test binary): the name embeds epoch seconds, and the body carries a
// real RSS and thread count.
func TestSCHEDGAP17042_MemArtifactShape(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(envGatewayHangPID, strconv.Itoa(os.Getpid()))
	path, err := writeGatewayHangMem(dir, time.Now().Unix(), gatewayHangSnapshot{
		Detector: "test", GatewayAddr: "http://127.0.0.1:1",
	})
	if err != nil {
		t.Fatalf("writeGatewayHangMem: %v", err)
	}
	if !regexp.MustCompile(`^gateway-hang-\d+\.mem$`).MatchString(filepath.Base(path)) {
		t.Fatalf("artifact name %q does not embed epoch seconds", filepath.Base(path))
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read mem artifact: %v", err)
	}
	s := string(body)
	rss := regexp.MustCompile(`rss_bytes=(\d+)`).FindStringSubmatch(s)
	if rss == nil {
		t.Fatalf("mem artifact missing rss_bytes:\n%s", s)
	}
	if n, _ := strconv.ParseInt(rss[1], 10, 64); n <= 0 {
		t.Errorf("rss_bytes = %s, want > 0", rss[1])
	}
	thr := regexp.MustCompile(`threads=(\d+)`).FindStringSubmatch(s)
	if thr == nil {
		t.Fatalf("mem artifact missing threads:\n%s", s)
	}
	if n, _ := strconv.Atoi(thr[1]); n <= 0 {
		t.Errorf("threads = %s, want > 0", thr[1])
	}
}

// TestSCHEDGAP17042_LogExcerptWindowAndDebug pins artifact 1: in-window
// lines survive (DEBUG included), pre-window lines are dropped, and the
// header records the window bounds.
func TestSCHEDGAP17042_LogExcerptWindowAndDebug(t *testing.T) {
	dir, _ := hangCaptureWorld(t)
	hangCaptureArm(t, 3*time.Minute)

	epoch := time.Now().Unix()
	path, err := writeGatewayHangLogExcerpt(dir, epoch, gatewayHangSnapshot{
		Detector: "test", TickID: "tick-17042", Project: "proj-17042",
		StartedAt: time.Now().Add(-30 * time.Second),
	}, time.Now())
	if err != nil {
		t.Fatalf("writeGatewayHangLogExcerpt: %v", err)
	}
	if filepath.Dir(path) != dir || !strings.HasSuffix(path, ".log") {
		t.Fatalf("unexpected excerpt path %q", path)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read excerpt: %v", err)
	}
	s := string(body)
	if !strings.Contains(s, "DEBUG hermes.platform: turn loop entered stream mode") {
		t.Errorf("excerpt dropped the in-window DEBUG line (>=DEBUG must be included):\n%s", s)
	}
	if !strings.Contains(s, "POST /v1/responses accepted") {
		t.Errorf("excerpt dropped the in-window INFO line:\n%s", s)
	}
	if strings.Contains(s, "pre-window noise") {
		t.Errorf("excerpt included the out-of-window line:\n%s", s)
	}
	if !strings.Contains(s, "window_start=") || !strings.Contains(s, "window_end=") {
		t.Errorf("excerpt header missing window bounds:\n%s", s)
	}
}

// TestSCHEDGAP17042_LogExcerptFallbackNeverVacuous: a gateway log with no
// parseable timestamps still ships a non-empty excerpt (the fallback tail
// with a loud NOTE) — the artifact must never be vacuous.
func TestSCHEDGAP17042_LogExcerptFallbackNeverVacuous(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "gateway.log")
	t.Setenv(envGatewayHangLog, logPath)
	if err := os.WriteFile(logPath, []byte("no timestamps at all in here\njust prose\n"), 0o644); err != nil {
		t.Fatalf("seed: %v", err)
	}
	hangCaptureArm(t, 3*time.Minute)
	path, err := writeGatewayHangLogExcerpt(dir, time.Now().Unix(), gatewayHangSnapshot{Detector: "test"}, time.Now())
	if err != nil {
		t.Fatalf("writeGatewayHangLogExcerpt: %v", err)
	}
	body, _ := os.ReadFile(path)
	s := string(body)
	if !strings.Contains(s, "NOTE:") || !strings.Contains(s, "no timestamps at all") {
		t.Errorf("fallback excerpt missing the NOTE or the tail lines:\n%s", s)
	}
}

// TestSCHEDGAP17042_HangGatewayCapturesAllThreeArtifactsBeforeAbort is the
// GATE ARM: a no-progress window against a scratch gateway produces all
// three artifacts WITHIN one watchdog interval — the capture lands while
// the request is still in flight, strictly before the idle deadline
// aborts the turn.
func TestSCHEDGAP17042_HangGatewayCapturesAllThreeArtifactsBeforeAbort(t *testing.T) {
	dir, _ := hangCaptureWorld(t)
	hangCaptureArm(t, 100*time.Millisecond) // the drill's watchdog interval

	srv := hangGatewaySSE(t, true, 0)
	registerGatewayHangContext("tick-17042-hang", "proj-17042")
	defer unregisterGatewayHangContext("tick-17042-hang")

	type outcome struct {
		err      error
		returned time.Time
	}
	done := make(chan outcome, 1)
	go func() {
		client := NewGatewayClient(srv.URL, "k", 5*time.Second)
		_, _, err := client.SendResponseStream(context.Background(), "prompt", "m", "p", "k", "tick-17042-hang", 800*time.Millisecond)
		done <- outcome{err: err, returned: time.Now()}
	}()

	// The capture must appear while the request is STILL in flight (before
	// any restart): poll bounded — well under the 800ms deadline.
	deadline := time.Now().Add(600 * time.Millisecond)
	var reqPath string
	for time.Now().Before(deadline) {
		if m := hangArtifacts(t, dir, ".req"); len(m) > 0 {
			reqPath = m[0]
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if reqPath == "" {
		t.Fatal("no .req artifact appeared within the watchdog interval")
	}
	select {
	case oc := <-done:
		t.Fatalf("SendResponseStream returned (%v) before the capture could be observed in flight", oc.err)
	default:
	}
	oc := <-done // wait for the deadline abort
	var tde *TurnDeadlineError
	if !errors.As(oc.err, &tde) {
		t.Fatalf("error %v is not a *TurnDeadlineError", oc.err)
	}

	// All three artifacts exist, names embedding epoch seconds. The .mem
	// snapshot is the slowest (its pprof probe rides the capture goroutine),
	// so wait for it bounded — still near hang time (the probe timeout is
	// 1s by design).
	for _, suffix := range []string{".log", ".mem", ".req"} {
		var m []string
		deadline := time.Now().Add(1500 * time.Millisecond)
		for time.Now().Before(deadline) {
			if m = hangArtifacts(t, dir, suffix); len(m) > 0 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if len(m) != 1 {
			t.Fatalf("want exactly 1 %s artifact, got %d", suffix, len(m))
		}
		if !regexp.MustCompile(`^gateway-hang-\d+(` + regexp.QuoteMeta(suffix) + `|-2` + regexp.QuoteMeta(suffix) + `)$`).MatchString(filepath.Base(m[0])) {
			t.Fatalf("%s artifact name %q does not embed epoch seconds", suffix, filepath.Base(m[0]))
		}
	}
	// Artifact 3: the in-flight request dump carries route, lane/project,
	// session id, elapsed seconds.
	body, err := os.ReadFile(reqPath)
	if err != nil {
		t.Fatalf("read req dump: %v", err)
	}
	var dump gatewayHangRequestDump
	if err := json.Unmarshal(body, &dump); err != nil {
		t.Fatalf("unmarshal req dump: %v", err)
	}
	if dump.Route != "/v1/responses" {
		t.Errorf("route = %q, want /v1/responses", dump.Route)
	}
	if dump.Project != "proj-17042" || dump.Lane != "proj-17042" {
		t.Errorf("lane/project = %q/%q, want proj-17042", dump.Lane, dump.Project)
	}
	if dump.TickID != "tick-17042-hang" || dump.SessionKey != "tick-17042-hang" {
		t.Errorf("tick/session key = %q/%q, want tick-17042-hang", dump.TickID, dump.SessionKey)
	}
	if dump.SessionID != "sess-17042-scratch" {
		t.Errorf("session id = %q, want sess-17042-scratch (the header arrived at stream open)", dump.SessionID)
	}
	if dump.ElapsedSeconds < 0.09 {
		t.Errorf("elapsed_seconds = %v, want >= the 100ms threshold", dump.ElapsedSeconds)
	}
	if dump.Detector != "turn-watch-no-progress" {
		t.Errorf("detector = %q", dump.Detector)
	}
	// Artifact 1: the window's DEBUG evidence survived.
	logBody, _ := os.ReadFile(hangArtifacts(t, dir, ".log")[0])
	if !strings.Contains(string(logBody), "DEBUG hermes.platform") {
		t.Errorf("log excerpt missing the in-window DEBUG line:\n%s", logBody)
	}
	// Artifact 2: real process numbers (the scratch gateway IS the test
	// process's httptest listener).
	memBody, _ := os.ReadFile(hangArtifacts(t, dir, ".mem")[0])
	if !strings.Contains(string(memBody), fmt.Sprintf("pid=%d", os.Getpid())) {
		t.Errorf("mem snapshot did not resolve the scratch gateway pid:\n%s", memBody)
	}
}

// TestSCHEDGAP17042_SlowSuccessDoesNotCapture is the strengthened negative
// control: a slow-but-eventually-successful request — real progress inside
// every threshold window — completes and produces ZERO artifacts.
func TestSCHEDGAP17042_SlowSuccessDoesNotCapture(t *testing.T) {
	dir, _ := hangCaptureWorld(t)
	hangCaptureArm(t, 100*time.Millisecond)

	srv := hangGatewaySSE(t, false, 40*time.Millisecond) // events every 40ms, then completed
	client := NewGatewayClient(srv.URL, "k", 5*time.Second)
	resp, trace, err := client.SendResponseStream(context.Background(), "prompt", "m", "p", "k", "tick-17042-slow", 5*time.Second)
	if err != nil {
		t.Fatalf("slow-success request failed: %v", err)
	}
	if resp == nil || resp.Status != "completed" {
		t.Fatalf("resp = %+v, want completed", resp)
	}
	if trace == nil || trace.Classification != "completed" {
		t.Fatalf("trace classification = %+v, want completed", trace)
	}
	if m := hangArtifacts(t, dir, ""); len(m) != 0 {
		t.Errorf("slow-success request captured %d artifact(s), want 0: %v", len(m), m)
	}
}

// TestSCHEDGAP17042_KnobOffIsByteIdentical: with the knob at its library
// default (0), a hung gateway produces NO artifacts — embedding behavior is
// unchanged.
func TestSCHEDGAP17042_KnobOffIsByteIdentical(t *testing.T) {
	dir, _ := hangCaptureWorld(t)
	// deliberately NOT armed

	srv := hangGatewaySSE(t, true, 0)
	client := NewGatewayClient(srv.URL, "k", 5*time.Second)
	_, _, err := client.SendResponseStream(context.Background(), "prompt", "m", "p", "k", "tick-17042-off", 150*time.Millisecond)
	if err == nil {
		t.Fatal("hung request must still abort at the deadline")
	}
	time.Sleep(50 * time.Millisecond) // settle: no capture timer exists to fire
	if m := hangArtifacts(t, dir, ""); len(m) != 0 {
		t.Errorf("capture fired with the knob off: %v", m)
	}
}

// TestSCHEDGAP17042_SessionSilenceCapturesBeforeCancel: the silence
// watchdog's kill is a restart — the three artifacts must exist by the time
// the pass returns, naming the detector and the measured quiet span. The
// second arm: a silence shorter than the capture threshold (restart below
// the 3m hang definition) kills WITHOUT capturing.
func TestSCHEDGAP17042_SessionSilenceCapturesBeforeCancel(t *testing.T) {
	f := newSilenceFixture(t, "hangproj-17042")
	dir, _ := hangCaptureWorld(t)
	SetSessionSilenceGrace(15 * time.Minute)
	t.Cleanup(func() { SetSessionSilenceGrace(0) })
	hangCaptureArm(t, 3*time.Minute)
	tickID := f.tickID("hangproj-17042")
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.spawner.RegisterTickSessionContext(tickID, cancel)

	f.advance(20 * time.Minute)
	if killed := f.loop.sessionSilencePass(f.loopClockNow()); killed != 1 {
		t.Fatalf("killed=%d, want 1", killed)
	}
	for _, suffix := range []string{".log", ".mem", ".req"} {
		if m := hangArtifacts(t, dir, suffix); len(m) != 1 {
			t.Fatalf("silence watchdog captured %d %s artifact(s), want 1", len(m), suffix)
		}
	}
	body, err := os.ReadFile(hangArtifacts(t, dir, ".req")[0])
	if err != nil {
		t.Fatalf("read req dump: %v", err)
	}
	var dump gatewayHangRequestDump
	if err := json.Unmarshal(body, &dump); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if dump.Detector != "session-silence-watchdog" {
		t.Errorf("detector = %q, want session-silence-watchdog", dump.Detector)
	}
	if dump.Project != "hangproj-17042" || dump.TickID != tickID {
		t.Errorf("project/tick = %q/%q", dump.Project, dump.TickID)
	}
	if dump.ElapsedSeconds < 1200 {
		t.Errorf("elapsed_seconds = %v, want >= 1200 (the measured quiet span)", dump.ElapsedSeconds)
	}

	// Sub-threshold silence: the watchdog kills but capture must NOT fire.
	// A fresh artifact world so the first arm's capture cannot leak into
	// this assertion.
	dir2, _ := hangCaptureWorld(t)
	f2 := newSilenceFixture(t, "subthresh-17042")
	SetSessionSilenceGrace(1 * time.Minute)
	id2 := f2.tickID("subthresh-17042")
	_, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	f2.spawner.RegisterTickSessionContext(id2, cancel2)
	f2.advance(2 * time.Minute) // 2m quiet < the 3m capture threshold
	if killed := f2.loop.sessionSilencePass(f2.loopClockNow()); killed != 1 {
		t.Fatalf("sub-threshold kill=%d, want 1", killed)
	}
	if m := hangArtifacts(t, dir2, ""); len(m) != 0 {
		t.Errorf("sub-threshold silence captured %d artifact(s), want 0: %v", len(m), m)
	}
}

// TestSCHEDGAP17042_CaptureFailureNeverMasks: an unwritable artifact dir
// must not panic and must not block the caller — the tick failure path is
// unaffected.
func TestSCHEDGAP17042_CaptureFailureNeverMasks(t *testing.T) {
	hangCaptureArm(t, 3*time.Minute)
	// A FILE as the artifact dir: every write fails loudly but safely.
	blocked := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocked, []byte("x"), 0o644); err != nil {
		t.Fatalf("seed blocker: %v", err)
	}
	t.Setenv(envGatewayHangDir, blocked)
	reportGatewayHang(gatewayHangSnapshot{ // must not panic
		Route: "/v1/responses", TickID: "tick-17042-block",
		StartedAt: time.Now().Add(-time.Minute), Detector: "test",
	})
}

// TestSCHEDGAP17042_ExcerptIsBounded: a log larger than the bound ships a
// truncated HEAD with the tail preserved.
func TestSCHEDGAP17042_ExcerptIsBounded(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "gateway.log")
	t.Setenv(envGatewayHangLog, logPath)
	hangCaptureArm(t, 3*time.Minute)
	now := time.Now()
	var b strings.Builder
	for i := 0; i < 30000; i++ {
		fmt.Fprintf(&b, "%s INFO hermes.platform: filler line %d %s\n",
			now.Add(-time.Second).Format("2006-01-02 15:04:05,000"), i, strings.Repeat("x", 120))
	}
	if err := os.WriteFile(logPath, []byte(b.String()), 0o644); err != nil {
		t.Fatalf("seed big log: %v", err)
	}
	path, err := writeGatewayHangLogExcerpt(dir, now.Unix(), gatewayHangSnapshot{Detector: "test"}, now)
	if err != nil {
		t.Fatalf("excerpt: %v", err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if fi.Size() > maxGatewayHangExcerptBytes+512 {
		t.Errorf("excerpt size %d exceeds the bound", fi.Size())
	}
	body, _ := os.ReadFile(path)
	if !strings.Contains(string(body), "head truncated") {
		t.Errorf("bounded excerpt missing the truncation marker")
	}
	if !strings.Contains(string(body), "filler line 29999") {
		t.Errorf("bounded excerpt dropped the freshest line (tail must be kept)")
	}
}
