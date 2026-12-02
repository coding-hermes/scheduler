package scheduler

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Install a real executable shim so any accidental local fallback leaves evidence.
func schedGap16978ExecMarker(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	marker := filepath.Join(dir, "exec-ran")
	script := "#!/bin/sh\nprintf ran > \"$SCHED_GAP_16978_MARKER\"\n"
	if err := os.WriteFile(filepath.Join(dir, "hermes"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SCHED_GAP_16978_MARKER", marker)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return marker
}

func schedGap16978AssertNoExec(t *testing.T, marker string) {
	t.Helper()
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("local hermes executable ran or marker could not be checked: %v", err)
	}
}

func TestSCHEDGAP16978_SlowGatewayRecoversWithoutExec(t *testing.T) {
	db := newTestDB(t)
	const projectName, tickID = "gap16978-slow", "gap16978-slow-2026-08-28-10-01-25"
	mustCreateProjectINFRA012(t, db, projectName)
	insertRunningTick(t, db, tickID, projectName, 0)
	marker := schedGap16978ExecMarker(t)
	buf := schedGap080CaptureLog(t)
	var requests int32
	spawner := schedGap080Spawner(t, db, buf, func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&requests, 1) == 1 {
			// Exceed the per-attempt HTTP timeout; the same tick retries.
			time.Sleep(400 * time.Millisecond)
		} else {
			time.Sleep(50 * time.Millisecond)
		}
		schedGap080CompletedResponse(w)
	}, 200*time.Millisecond)
	spawner.SetGatewayTransientRetries(1)

	tick, err := spawner.Spawn(PackedProject{Name: projectName, Workdir: t.TempDir()}, tickID)
	if err != nil || tick == nil {
		t.Fatalf("Spawn = %v, %v; want recovered gateway tick", tick, err)
	}
	if outcome := tick.Wait(); outcome.Status != TickCompleted {
		t.Fatalf("Wait status = %s, want completed", outcome.Status)
	}
	if got := atomic.LoadInt32(&requests); got != 2 {
		t.Errorf("POSTs = %d, want timeout followed by successful retry", got)
	}
	schedGap16978AssertNoExec(t, marker)
	if logs := buf.String(); strings.Contains(logs, "SKIPPED") || strings.Contains(logs, "exec fallback disabled") || strings.Contains(logs, "falling back to exec.Command") {
		t.Errorf("slow recovered gateway produced drop or fallback logs: %s", logs)
	}
}

func TestSCHEDGAP16978_FailedPostDropHasRemedy(t *testing.T) {
	db := newTestDB(t)
	const projectName, tickID = "gap16978-failure", "gap16978-failure-2026-08-28-10-01-25"
	mustCreateProjectINFRA012(t, db, projectName)
	insertRunningTick(t, db, tickID, projectName, 0)
	marker := schedGap16978ExecMarker(t)
	buf := schedGap080CaptureLog(t)
	spawner := schedGap080Spawner(t, db, buf, func(w http.ResponseWriter, r *http.Request) {
		schedGap080ServerError(w)
	}, 5*time.Second)
	spawner.SetGatewayTransientRetries(0)

	_, err := spawner.Spawn(PackedProject{Name: projectName, Workdir: t.TempDir()}, tickID)
	if err == nil {
		t.Fatal("Spawn returned nil error for HTTP 500")
	}
	for _, want := range []string{
		"HTTP 500", "exec fallback disabled",
		"no local harness spawn was attempted; this drop is classified harness-side and excluded from the lane's failure rate. Operator: check the configured gateway and schedulerd logs for the gateway POST error, then retry after it recovers",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("drop error %q missing %q", err, want)
		}
	}
	if !HarnessFailure(err.Error()) {
		t.Errorf("drop is not classified as harness failure: %v", err)
	}
	var failures int
	if e := db.QueryRow(`SELECT consecutive_failures FROM projects WHERE name = ?`, projectName).Scan(&failures); e != nil || failures != 0 {
		t.Errorf("consecutive failures = %d, error = %v; want 0 and nil", failures, e)
	}
	schedGap16978AssertNoExec(t, marker)
}
