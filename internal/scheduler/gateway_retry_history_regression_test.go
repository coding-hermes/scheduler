package scheduler

import (
	"testing"
	"time"

	"github.com/coding-hermes/scheduler/internal/database"
)

func TestGatewayRetryHistoryStaleNamespaceSelection(t *testing.T) {
	const project, ns = "task-router-releng", "retry-history-ns"
	now := time.Date(2026, 12, 9, 17, 51, 0, 0, time.UTC)
	db := newTestDB(t)
	l := gap214NewTasksLoop(t, db, ns, now)
	if _, err := db.Exec(`UPDATE namespaces SET admission_mode='cooldown' WHERE id=?`, ns); err != nil {
		t.Fatal(err)
	}
	wd := admitWorkdirWithBoard(t, `{"id":"T1","status":"pending","title":"work","acceptance_criteria":"done"}`)
	gap214InsertLane(t, db, project, ns, wd, 86400, database.LastStatusCompleted, now.Add(-25*time.Minute))
	if _, err := db.Exec(`UPDATE ticks SET outcome='dry_run' WHERE project_name=?`, project); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO ticks (id,project_name,status,outcome,spawned_at,completed_at,created_at,error) VALUES (?,?,'deferred','deferred',?,?,?,?)`, "old-rate", project, "2026-12-02T12:00:00Z", "2026-12-02T12:00:00Z", "2026-12-02T12:00:00Z", gatewayRateLimitedStamp); err != nil {
		t.Fatal(err)
	}
	// A conflicting deferral at the exact success instant must not change
	// the shared gate, eligibility mirror, or actual selection.
	if _, err := db.Exec(`INSERT INTO ticks (id,project_name,status,outcome,spawned_at,completed_at,created_at,error) SELECT 'zzzz-tie',project_name,'deferred','deferred',spawned_at,completed_at,created_at,? FROM ticks WHERE project_name=? AND status='completed'`, gatewayRateLimitedStamp, project); err != nil {
		t.Fatal(err)
	}
	dec, ok := l.effectiveCooldownGate(cooldownGateCall{Project: project})
	if !ok || !dec.Defer {
		t.Errorf("stale deferral bypassed cooldown: ok=%v decision=%+v", ok, dec)
	}
	if got := l.countEligibleProjects(now, map[string]bool{}); got != 0 {
		t.Errorf("eligible=%d want 0", got)
	}
	l.evaluate()
	if got := gap214CountTicks(t, db, project); got != 0 {
		t.Errorf("selected=%d want 0", got)
	}
}

func TestGatewayRetryEqualInstantConflictsFailClosed(t *testing.T) {
	db := newTestDB(t)
	now := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
	gap214InsertLane(t, db, "tie", "", "", 86400, database.LastStatusDeferred, now.Add(-20*time.Minute))
	gap17096StampDeferralError(t, db, "tie", gatewayRateLimitedStamp)
	_, err := db.Exec(`INSERT INTO ticks (id,project_name,status,outcome,spawned_at,completed_at,created_at,error) VALUES ('zzzz','tie','deferred','deferred',?,?,?,?)`, "2026-12-09T12:45:00-05:00", "2026-12-09T12:45:00-05:00", "2026-12-09T12:45:00-05:00", gatewayRateLimitedStamp)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO ticks (id,project_name,status,outcome,spawned_at,completed_at,created_at) VALUES ('aaaa','tie','completed','dry_run',?,?,?)`, "2026-12-09T17:45:00Z", "2026-12-09T17:45:00Z", "2026-12-09T17:45:00Z")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := loadGatewayRateLimitedRetries(db)["tie"]; ok {
		t.Fatal("conflicting terminal outcomes at the same instant must not retry")
	}
}

func TestGatewayRetryDuplicateInstantsFailClosed(t *testing.T) {
	for _, stamp := range []string{"2026-12-09T17:40:00Z", "2026-12-09T12:40:00-05:00"} {
		t.Run(stamp, func(t *testing.T) {
			db := newTestDB(t)
			now := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
			gap214InsertLane(t, db, "tie", "", "", 86400, database.LastStatusDeferred, now.Add(-20*time.Minute))
			gap17096StampDeferralError(t, db, "tie", gatewayRateLimitedStamp)
			if _, err := db.Exec(`INSERT INTO ticks (id,project_name,status,outcome,spawned_at,completed_at,created_at,error) VALUES ('duplicate','tie','deferred','deferred',?,?,?,?)`, stamp, stamp, stamp, gatewayRateLimitedStamp); err != nil {
				t.Fatal(err)
			}
			if retry, ok := loadGatewayRateLimitedRetries(db)["tie"]; ok {
				t.Fatalf("ambiguous duplicate must use normal cadence: %+v", retry)
			}
		})
	}
}

func TestGatewayRetryDistinctInstantsStillCount(t *testing.T) {
	db := newTestDB(t)
	now := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
	gap214InsertLane(t, db, "distinct", "", "", 86400, database.LastStatusDeferred, now.Add(-20*time.Minute))
	gap17096StampDeferralError(t, db, "distinct", gatewayRateLimitedStamp)
	stamp := "2026-12-09T12:41:00-05:00"
	if _, err := db.Exec(`INSERT INTO ticks (id,project_name,status,outcome,spawned_at,completed_at,created_at,error) VALUES ('next','distinct','deferred','deferred',?,?,?,?)`, stamp, stamp, stamp, gatewayRateLimitedStamp); err != nil {
		t.Fatal(err)
	}
	retry, ok := loadGatewayRateLimitedRetries(db)["distinct"]
	if !ok || retry.Streak != 2 {
		t.Fatalf("distinct retries: %+v exists=%v, want streak 2", retry, ok)
	}
}

func TestGatewayRetryHistoryStreakMixedTimestamps(t *testing.T) {
	db := newTestDB(t)
	now := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
	gap214InsertLane(t, db, "history", "", "", 86400, database.LastStatusDeferred, now.Add(-20*time.Minute))
	gap17096StampDeferralError(t, db, "history", gatewayRateLimitedStamp)
	// Offset timestamp is later than the previous deferral despite lexical ordering.
	if _, err := db.Exec(`INSERT INTO ticks (id,project_name,status,outcome,spawned_at,completed_at,created_at,error) VALUES ('success','history','completed','dry_run',?,?,?,NULL)`, "2026-12-09T12:45:00-05:00", "2026-12-09T12:45:00-05:00", "2026-12-09T12:45:00-05:00"); err != nil {
		t.Fatal(err)
	}
	if _, ok := loadGatewayRateLimitedRetries(db)["history"]; ok {
		t.Error("newer successful terminal must suppress retry")
	}
	if _, err := db.Exec(`INSERT INTO ticks (id,project_name,status,outcome,spawned_at,completed_at,created_at,error) VALUES ('latest','history','deferred','deferred',?,?,?,?)`, "2026-12-09T17:46:00Z", "2026-12-09T17:46:00Z", "2026-12-09T17:46:00Z", gatewayRateLimitedStamp); err != nil {
		t.Fatal(err)
	}
	retry, ok := loadGatewayRateLimitedRetries(db)["history"]
	if !ok || retry.Streak != 1 {
		t.Errorf("retry=%+v exists=%v want streak 1", retry, ok)
	}
	if _, err := db.Exec(`UPDATE ticks SET completed_at=NULL WHERE id='success'`); err != nil {
		t.Fatal(err)
	}
	if _, ok := loadGatewayRateLimitedRetries(db)["history"]; ok {
		t.Error("unknown terminal timestamp must suppress retry")
	}
}
