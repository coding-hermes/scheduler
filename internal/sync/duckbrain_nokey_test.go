package sync

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coding-hermes/scheduler/internal/database"
)

// SCHED-GAP-17014: a fresh boot with NO DuckBrain credential used to run the
// full sync cycle unauthenticated — every write 401'd and logged its own
// "duckbrain key rejected (HTTP 401)" line (~56 lines, 42% of the boot log
// on the fixture fleet). The contract now: exactly ONE line naming the
// missing setting, sync OFF (no startup cycle, no periodic loop, zero
// requests, zero spool), and Run still returns on ctx cancellation.

// TestRun_NoCredential_OneLineAndSyncOff — with DUCKBRAIN_API_KEY empty,
// Run logs exactly one disabled line naming DUCKBRAIN_API_KEY, performs
// ZERO requests to DuckBrain, and exits promptly when ctx is cancelled.
func TestRun_NoCredential_OneLineAndSyncOff(t *testing.T) {
	t.Setenv("DUCKBRAIN_API_KEY", "")

	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1) // ANY request here is a defect — sync must be off
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	s, db := newTestDuckBrainSync(t, srv.URL)
	s.interval = time.Hour // never tick again, even if the gate regresses

	// Seed rows so an un-gated cycle would produce several POSTs.
	insertProject(t, db, "p1", "r1", "w1", 1)
	ctxBg := context.Background()
	if _, err := db.Exec(`INSERT INTO namespaces (id, weight, reserved, hard_cap, enabled) VALUES ('ns1', 10, 1, 100, 1)`); err != nil {
		t.Fatalf("insert ns: %v", err)
	}

	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)

	ctx, cancel := context.WithCancel(ctxBg)
	runDone := make(chan struct{})
	go func() {
		s.Run(ctx)
		close(runDone)
	}()

	// Give Run time to take the disabled path (it then blocks on ctx.Done).
	time.Sleep(300 * time.Millisecond)
	cancel()
	select {
	case <-runDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not exit within 2s of cancel (disabled path must still honor ctx)")
	}

	// Reading buf is safe here: close(runDone) happens-after every log call
	// Run made (log writes are mutex-guarded and precede the return).
	out := buf.String()
	if got := strings.Count(out, "no API key configured"); got != 1 {
		t.Errorf("disabled lines = %d, want exactly 1; log:\n%s", got, out)
	}
	if !strings.Contains(out, "DUCKBRAIN_API_KEY") {
		t.Errorf("disabled line must name DUCKBRAIN_API_KEY; log:\n%s", out)
	}
	if strings.Contains(out, "key rejected") {
		t.Errorf("log mentions 'key rejected' with no credential — want zero; log:\n%s", out)
	}
	if strings.Contains(out, "running sync cycle") || strings.Contains(out, "sync started") {
		t.Errorf("sync ran despite no credential — want zero cycles; log:\n%s", out)
	}
	if got := requests.Load(); got != 0 {
		t.Errorf("requests to DuckBrain = %d, want 0 (sync must be off)", got)
	}
	n, err := database.CountSpooledMemories(ctxBg, db)
	if err != nil {
		t.Fatalf("count spool: %v", err)
	}
	if n != 0 {
		t.Errorf("spooled = %d, want 0 (disabled sync must not spool)", n)
	}
	if h := s.Health(); !h.Disabled {
		t.Error("Health().Disabled = false with no credential, want true")
	}
}
