package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coding-hermes/scheduler/internal/database"
)

func TestRemoteTickUsesHostPoolNotLocalPool(t *testing.T) {
	db, err := database.InitDB(t.TempDir() + "/usage-pools.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	pools := []database.UsagePool{
		{ID: "local:control", Kind: "local", ActiveLimit: 12, Enabled: true},
		{ID: "host:build-01", Kind: "host", ActiveLimit: 8, Enabled: true},
		{ID: "project:helix", Kind: "project", ActiveLimit: 2, Enabled: true},
	}
	if err := database.ConfigureUsagePools(ctx, db, pools, map[string][]string{"helix": {"project:helix"}}); err != nil {
		t.Fatal(err)
	}
	pool := NewSlotPool(1, nil, nil)
	pool.SetUsagePoolPolicy(UsagePoolPolicy{Enabled: true, LocalPoolID: "local:control"})
	reserved, err := pool.reserveUsagePools(ctx, db, "helix", "tick-1", DispatchTarget{HostID: "build-01"}, true)
	if err != nil || !reserved {
		t.Fatalf("remote reserve = %t, %v", reserved, err)
	}
	stats, err := database.UsagePoolStats(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	active := map[string]int{}
	for _, stat := range stats {
		active[stat.PoolID] = stat.Active
	}
	if active["host:build-01"] != 1 || active["project:helix"] != 1 || active["local:control"] != 0 {
		t.Fatalf("remote pool occupancy = %#v", active)
	}
	if err := database.ReleaseUsagePoolLease(ctx, db, "tick-1"); err != nil {
		t.Fatal(err)
	}
}

func TestRemoteMissingHostPoolFailsClosed(t *testing.T) {
	db, err := database.InitDB(t.TempDir() + "/usage-pools.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if err := database.ConfigureUsagePools(ctx, db, []database.UsagePool{{ID: "local:control", Kind: "local", ActiveLimit: 12, Enabled: true}}, nil); err != nil {
		t.Fatal(err)
	}
	pool := NewSlotPool(1, nil, nil)
	pool.SetUsagePoolPolicy(UsagePoolPolicy{Enabled: true, LocalPoolID: "local:control"})
	if _, err := pool.reserveUsagePools(ctx, db, "remote-lane", "tick-missing", DispatchTarget{HostID: "missing"}, true); !errors.Is(err, database.ErrUsagePoolMissing) {
		t.Fatalf("missing host-pool error = %v", err)
	}
	var leases int
	if err := db.QueryRow(`SELECT COUNT(*) FROM usage_pool_leases`).Scan(&leases); err != nil || leases != 0 {
		t.Fatalf("lease count = %d, error = %v", leases, err)
	}
}

func TestUsagePoolMissingLocalConfigLeavesDurableQueuedTick(t *testing.T) {
	db := newTestDB(t)
	if _, err := db.Exec(`INSERT INTO projects (name, repo_url, workdir, weight, priority, cooldown_s, decay_rate, model, provider, enabled, created_at, updated_at) VALUES ('pool-queued-test', 'https://example.invalid/repo', '/tmp/pool-queued-test', 10, 5, 900, 1.0, 'm', 'p', 1, datetime('now'), datetime('now'))`); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvDispatchTargets, filepath.Join(t.TempDir(), "missing-targets.jsonl"))
	pool := NewSlotPool(1, NewSpawner(db, 1), NewLifecycleTracker(db))
	pool.SetUsagePoolPolicy(UsagePoolPolicy{Enabled: true, LocalPoolID: "local:missing"})
	tickID := pool.Spawn(PackedProject{Name: "pool-queued-test", Workdir: "/tmp/pool-queued-test"}, time.Unix(1_800_000_000, 0), true, db)

	deadline := time.After(5 * time.Second)
	for {
		var status string
		err := db.QueryRow(`SELECT status FROM ticks WHERE id=?`, tickID).Scan(&status)
		if err == nil {
			if status != "queued" {
				t.Fatalf("tick status after missing-pool refusal = %q, want queued", status)
			}
			break
		}
		if err != sql.ErrNoRows {
			t.Fatalf("read queued tick: %v", err)
		}
		select {
		case <-deadline:
			t.Fatalf("tick %s was not durably enqueued before pool refusal", tickID)
		case <-time.After(time.Millisecond):
		}
	}
	var leases, dispatches int
	if err := db.QueryRow(`SELECT COUNT(*) FROM usage_pool_leases WHERE tick_id=?`, tickID).Scan(&leases); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM tick_dispatch WHERE tick_id=?`, tickID).Scan(&dispatches); err != nil {
		t.Fatal(err)
	}
	if leases != 0 || dispatches != 0 || pool.Running() != 0 {
		t.Fatalf("refused tick leaked lease/dispatch/local slot: leases=%d dispatches=%d slots=%d", leases, dispatches, pool.Running())
	}
}

func TestRemoteMissingHostPoolFailsClosedNoFallback(t *testing.T) {
	db := newTestDB(t)
	if _, err := db.Exec(`INSERT INTO projects (name,repo_url,workdir,created_at,updated_at) VALUES ('remote-missing-pool','https://example.invalid/repo','/tmp/remote-missing-pool','now','now')`); err != nil {
		t.Fatal(err)
	}
	if err := database.ConfigureUsagePools(context.Background(), db, []database.UsagePool{{ID: "local:control", Kind: "local", ActiveLimit: 1, Enabled: true}}, nil); err != nil {
		t.Fatal(err)
	}
	targets := writeDispatchTargets(t, `{"lane":"remote-missing-pool","agent":"agent-1","host_id":"bunker-1","workdir":"/remote"}`+"\n")
	t.Setenv(EnvDispatchTargets, targets)
	resetDispatchTargetsCache()
	pool := NewSlotPool(1, NewSpawner(db, 1), NewLifecycleTracker(db))
	pool.SetEventLogger(NewEventLogger(db))
	pool.SetUsagePoolPolicy(UsagePoolPolicy{Enabled: true, LocalPoolID: "local:control"})
	tickID := pool.Spawn(PackedProject{Name: "remote-missing-pool", Workdir: "/tmp/remote-missing-pool"}, time.Unix(1_800_000_000, 0), true, db)
	deadline := time.After(5 * time.Second)
	for {
		var reason string
		err := db.QueryRow(`SELECT message FROM events WHERE component='usage_pool' AND message='usage-pool admission refused' ORDER BY id DESC LIMIT 1`).Scan(&reason)
		if err == nil {
			if reason != "usage-pool admission refused" {
				t.Fatalf("refusal event=%q", reason)
			}
			break
		}
		if err != sql.ErrNoRows {
			t.Fatal(err)
		}
		select {
		case <-deadline:
			t.Fatal("missing remote host pool did not emit refusal event")
		case <-time.After(time.Millisecond):
		}
	}
	var status string
	if err := db.QueryRow(`SELECT status FROM ticks WHERE id=?`, tickID).Scan(&status); err != nil || status != "queued" {
		t.Fatalf("tick status=%q err=%v, want durable queued row", status, err)
	}
	var leases, dispatches int
	if err := db.QueryRow(`SELECT COUNT(*) FROM usage_pool_leases WHERE tick_id=?`, tickID).Scan(&leases); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM tick_dispatch WHERE tick_id=?`, tickID).Scan(&dispatches); err != nil {
		t.Fatal(err)
	}
	if leases != 0 || dispatches != 0 || pool.Running() != 0 {
		t.Fatalf("fallback/handout occurred: leases=%d dispatches=%d local_slots=%d", leases, dispatches, pool.Running())
	}
	var detail string
	if err := db.QueryRow(`SELECT details FROM events WHERE component='usage_pool' AND message='usage-pool admission refused' ORDER BY id DESC LIMIT 1`).Scan(&detail); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"reason":"usage_pool_missing"`, `"host_id":"bunker-1"`, `"pool_id":"host:bunker-1"`, `"retryable":false`} {
		if !strings.Contains(detail, field) {
			t.Errorf("refusal detail %q missing %s", detail, field)
		}
	}
}

// ch:trace row=INT-CI-188 spec=none:row-cites-live-ci-failure wave=.coding-hermes/waves/coding-hermes-scheduler-foreman-2026-10-22-21-23-23.json#INT-CI-188 test=internal/scheduler/usage_pool_policy_test.go::TestUsagePoolLeaseReleasedAfterRemoteDispatchRefusal doc=none:code-fix prompt=/tmp/sched-20261022212323-INT-CI-188-brief.txt evidence=commit witness=none:foreman-verifies-race-battery verdict=none:pending-foreman-trace commit=none:pending-foreman memory=none:not-written
//
// TestUsagePoolLeaseReleasedAfterRemoteDispatchRefusal (INT-CI-188) pins the
// lease-retention invariant on a refused remote dispatch: once the tick row is
// OBSERVABLY terminal (status left queued/running), no usage pool may retain an
// active lease and no local slot may stay consumed. The invariant must hold by
// construction — the implementation releases the lease BEFORE the terminal
// status write (slot_pool.go, INT-CI-188) — so the assertion right after
// waitForTickTerminal is deterministic: no fixed sleep, and no release-vs-read
// race. The lease row itself is additionally verified to exist with
// state='released', which keeps the test from passing vacuously if a later
// change stops taking or releasing remote-dsp lane leases entirely.
// CI failure provenance: Race Detector step red on run 39401386941.
func TestUsagePoolLeaseReleasedAfterRemoteDispatchRefusal(t *testing.T) {
	db := newTestDB(t)
	if _, err := db.Exec(`INSERT INTO projects(name,repo_url,workdir,created_at,updated_at) VALUES('remote-refused','url','/tmp','now','now')`); err != nil {
		t.Fatal(err)
	}
	if err := database.ConfigureUsagePools(context.Background(), db, []database.UsagePool{{ID: "host:bunker", Kind: "host", ActiveLimit: 8, Enabled: true}}, nil); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvDispatchTargets, writeDispatchTargets(t, `{"lane":"remote-refused","agent":"agent-1","host_id":"bunker","workdir":"/remote"}`+"\n"))
	resetDispatchTargetsCache()
	pool := NewSlotPool(1, NewSpawner(db, 1), NewLifecycleTracker(db))
	pool.SetEventLogger(NewEventLogger(db))
	pool.SetUsagePoolPolicy(UsagePoolPolicy{Enabled: true})
	tickID := pool.Spawn(PackedProject{Name: "remote-refused", Workdir: "/tmp"}, time.Now(), true, db)
	if status, ok := waitForTickTerminal(t, db, tickID, 15*time.Second); !ok || status != "failed" {
		t.Fatalf("remote dispatch refusal status=%q terminal=%t, want failed", status, ok)
	}
	// INT-CI-188: the lease the refusal consumed must be visible in the
	// lease table AND proven released — an empty pool list would let a
	// missing reserve or a missing release both pass vacuously.
	stats, err := database.UsagePoolStats(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	sawLeasePool := false
	for _, stat := range stats {
		if stat.PoolID != "host:bunker" {
			continue
		}
		sawLeasePool = true
		if stat.Active != 0 {
			t.Fatalf("pool host:bunker retained %d active lease(s) behind an already-terminal tick row", stat.Active)
		}
	}
	if !sawLeasePool {
		t.Fatal("host:bunker pool produced no lease row — reserve was skipped or released by lease_id, not by pool stats")
	}
	var leaseState int
	if err := db.QueryRow(`SELECT COUNT(*) FROM usage_pool_leases WHERE tick_id=? AND state='released'`, tickID).Scan(&leaseState); err != nil {
		t.Fatal(err)
	}
	if leaseState != 1 {
		t.Fatalf("tick=%s lease rows at state='released'=%d, want exactly one", tickID, leaseState)
	}
	assertNoActiveUsagePoolLeases(t, db)
	if pool.Running() != 0 {
		t.Fatalf("remote refusal consumed local slot: running=%d", pool.Running())
	}
}

func TestUsagePoolLeaseReleaseAcrossRemoteCompletionCancelAndTimeout(t *testing.T) {
	for _, tc := range []struct {
		name       string
		holdReply  bool
		cancel     bool
		timeout    time.Duration
		wantStatus string
	}{
		{name: "completion", wantStatus: "completed"},
		{name: "cancel", holdReply: true, cancel: true, wantStatus: "timeout"},
		{name: "timeout", holdReply: true, timeout: 50 * time.Millisecond, wantStatus: "timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			relay := newFakeRelay(t, "usage-pool-scheduler", "usage-pool-agent", "completed")
			// CF-355: the live dispatcher always sends a boolean ok; a bare
			// answer is now modelled as a nonconforming reply, so this
			// fixture conforms (the completion arm must complete).
			yes := true
			relay.agentOK = &yes
			relay.holdReply = tc.holdReply
			_, pool, _, _, _ := newDispatchTestRig(t, relay, true)
			db := pool.spawner.db
			if err := database.ConfigureUsagePools(context.Background(), db, []database.UsagePool{{ID: "host:bunker", Kind: "host", ActiveLimit: 8, Enabled: true}}, nil); err != nil {
				t.Fatal(err)
			}
			t.Setenv(EnvDispatchTargets, writeDispatchTargets(t, `{"lane":"helix","agent":"usage-pool-agent","host_id":"bunker","workdir":"/agent/helix"}`+"\n"))
			resetDispatchTargetsCache()
			pool.SetUsagePoolPolicy(UsagePoolPolicy{Enabled: true})
			if tc.timeout > 0 {
				pool.spawner.timeout = tc.timeout
				if got := pool.spawner.effectiveTickTimeout(PackedProject{Name: "helix", Workdir: "/tmp/helix"}); got != tc.timeout {
					t.Fatalf("effective tick timeout=%s, want %s", got, tc.timeout)
				}
			}
			started := time.Now()
			tickID := pool.Spawn(PackedProject{Name: "helix", Workdir: "/tmp/helix"}, time.Now(), true, db)
			if tc.cancel {
				deadline := time.Now().Add(5 * time.Second)
				for time.Now().Before(deadline) {
					var state string
					err := db.QueryRow(`SELECT state FROM tick_dispatch WHERE tick_id=?`, tickID).Scan(&state)
					if err == nil && state == database.DispatchStateDispatched {
						if !pool.spawner.CancelTickSession(tickID) {
							t.Fatal("cancel registry refused the live remote tick")
						}
						break
					}
					if err != nil && err != sql.ErrNoRows {
						t.Fatal(err)
					}
					if time.Now().Add(time.Millisecond).After(deadline) {
						t.Fatalf("tick %s was not handed off before cancellation", tickID)
					}
					time.Sleep(time.Millisecond)
				}
			}
			if status, ok := waitForTickTerminal(t, db, tickID, 15*time.Second); !ok || status != tc.wantStatus {
				t.Fatalf("tick status=%q terminal=%t, want %q", status, ok, tc.wantStatus)
			}
			if tc.timeout > 0 && time.Since(started) > 2*time.Second {
				t.Fatalf("configured %s timeout took %s; deadline override was not applied", tc.timeout, time.Since(started))
			}
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				stats, err := database.UsagePoolStats(context.Background(), db)
				if err != nil {
					t.Fatal(err)
				}
				if len(stats) == 1 && stats[0].Active == 0 {
					return
				}
				time.Sleep(time.Millisecond)
			}
			assertNoActiveUsagePoolLeases(t, db)
		})
	}
}

func TestUsagePoolLeaseReleasedAfterLocalSlotTimeout(t *testing.T) {
	// QA-CHS-188: this test JUDGES lease ownership, so the store it reads must
	// be an instance the test owns. newTestDB hands every test its own byte
	// copy of the migrated schema (GAP-060) rather than a shared handle —
	// assert that instead of assuming it: a lease row already present here
	// would mean the timeout assertion is grading another test's admission
	// state, and a closed sibling handle could only ever misreport it.
	db := newTestDB(t)
	var preexistingLeases int
	if err := db.QueryRow(`SELECT COUNT(*) FROM usage_pool_leases`).Scan(&preexistingLeases); err != nil {
		t.Fatalf("private usage-pool store unreadable at setup: %v", err)
	}
	if preexistingLeases != 0 {
		t.Fatalf("private usage-pool store started with %d lease rows; the slot-timeout assertion would judge foreign state", preexistingLeases)
	}
	if _, err := db.Exec(`INSERT INTO projects(name,repo_url,workdir,created_at,updated_at) VALUES('local-timeout','url','/tmp','now','now')`); err != nil {
		t.Fatal(err)
	}
	if err := database.ConfigureUsagePools(context.Background(), db, []database.UsagePool{{ID: "local:control", Kind: "local", ActiveLimit: 1, Enabled: true}}, nil); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvDispatchTargets, writeDispatchTargets(t, ""))
	resetDispatchTargetsCache()
	pool := NewSlotPool(1, NewSpawner(db, 1), NewLifecycleTracker(db))
	pool.SetEventLogger(NewEventLogger(db))
	pool.SetUsagePoolPolicy(UsagePoolPolicy{Enabled: true, LocalPoolID: "local:control"})
	pool.SetPatience(time.Millisecond)
	if !pool.Acquire(context.Background(), "busy-other") {
		t.Fatal("failed to occupy local slot for timeout fixture")
	}
	// Release is a project-scoped no-op when the name holds nothing, so this
	// keeps the fixture's slot free on the failure paths too.
	defer pool.Release("busy-other")
	tickID := pool.Spawn(PackedProject{Name: "local-timeout", Workdir: "/tmp"}, time.Now(), true, db)
	// The drop event is the only thing the spawn goroutine publishes BEFORE it
	// returns; its deferred lease release runs one goroutine hop later. Waiting
	// on the event and asserting immediately therefore read another
	// goroutine's in-flight state ("pool local:control retained 1 active
	// leases") whenever the spawn goroutine had not been rescheduled yet —
	// which the whole-package -race run reproduced under load. Join on the
	// lease row this test reserved instead.
	if !waitForSlotDropEvent(t, db, 5*time.Second) {
		t.Fatalf("slot timeout did not drop tick %s", tickID)
	}
	pool.Release("busy-other")
	waitForUsagePoolLeaseReleased(t, db, tickID, 10*time.Second)
	var leaseState string
	if err := db.QueryRow(`SELECT state FROM usage_pool_leases WHERE lease_id=? AND tick_id=? AND lane='local-timeout'`, tickID, tickID).Scan(&leaseState); err != nil {
		t.Fatalf("own lease row for tick %s unreadable after release: %v", tickID, err)
	}
	if leaseState != "released" {
		t.Fatalf("own lease %s state=%q, want released", tickID, leaseState)
	}
	assertNoActiveUsagePoolLeases(t, db)
}

// TestUsagePoolWaitJoinsInFlightSpawnBeforeReturning is the QA-CHS-209
// regression. SlotPool.Wait() used to key on Running() alone, which reads 0
// before the spawn goroutine's first Acquire — so on a loaded clean-machine
// CI box (act multiarch, 2026-12-05) TestUsagePoolLeaseReleasedWhenStartFails
// asserted while its spawn goroutine was still mid-flight, the test returned,
// t.Cleanup closed the DB under the goroutine's pending lease release, the
// release failed with "sql: database is closed", and the lease was silently
// retained ("pool local:control retained 1 active leases").
//
// The park here is deterministic, not a timing race: the store allows a
// single connection and this test holds it in a transaction BEFORE spawning,
// so the spawn goroutine deterministically parks on its first DB statement
// (the pre-admission Enqueue) and cannot reach Acquire. A Wait() that
// returns while the goroutine is parked is proof the caller was told the
// pool was idle while a spawn was in flight.
func TestUsagePoolWaitJoinsInFlightSpawnBeforeReturning(t *testing.T) {
	db := newTestDB(t)
	if _, err := db.Exec(`INSERT INTO projects(name,repo_url,workdir,created_at,updated_at) VALUES('wait-join','url','/tmp','now','now')`); err != nil {
		t.Fatal(err)
	}
	if err := database.ConfigureUsagePools(context.Background(), db, []database.UsagePool{
		{ID: "local:wait-join", Kind: "local", ActiveLimit: 1, Enabled: true},
	}, nil); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvDispatchTargets, writeDispatchTargets(t, ""))
	resetDispatchTargetsCache()
	sp := NewSpawner(db, 1)
	// Same reasoning as the sibling start-fails test: no gateway client and
	// no exec fallback, so the spawned tick defers instead of shelling out.
	sp.SetNoExecFallback(true)
	pool := NewSlotPool(1, sp, NewLifecycleTracker(db))
	pool.SetUsagePoolPolicy(UsagePoolPolicy{Enabled: true, LocalPoolID: "local:wait-join"})

	// Hold the store's only connection so the spawn goroutine parks on its
	// first DB statement, before it can Acquire a slot or reserve a lease.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	pool.Spawn(PackedProject{Name: "wait-join", Workdir: "/tmp"}, time.Now(), true, db)

	waitDone := make(chan error, 1)
	go func() { waitDone <- pool.Wait(context.Background()) }()
	select {
	case err := <-waitDone:
		_ = tx.Rollback()
		t.Fatalf("Wait returned while the spawn goroutine was still in flight (err=%v) — the caller was told the pool was idle before the spawned tick settled (QA-CHS-209)", err)
	case <-time.After(500 * time.Millisecond):
		// Wait is still joined on the parked spawn goroutine — the fix holds.
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	// Unparked, the goroutine must run to a full settle — lease released —
	// and only then may Wait return. When it does, the pool must be clean
	// with no polling grace period: Wait's contract is "returned ⇒ settled".
	select {
	case err := <-waitDone:
		if err != nil {
			t.Fatalf("Wait after unpark: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Wait never returned after the spawn goroutine was unparked")
	}
	assertNoActiveUsagePoolLeases(t, db)
}

func TestUsagePoolLeaseReleasedWhenStartFails(t *testing.T) {
	db := newTestDB(t)
	if _, err := db.Exec(`INSERT INTO projects(name,repo_url,workdir,created_at,updated_at) VALUES('start-fails','url','/tmp','now','now')`); err != nil {
		t.Fatal(err)
	}
	if err := database.ConfigureUsagePools(context.Background(), db, []database.UsagePool{
		{ID: "local:control", Kind: "local", ActiveLimit: 1, Enabled: true},
		{ID: "project:start-fails", Kind: "project", ActiveLimit: 1, Enabled: true},
	}, map[string][]string{"start-fails": {"project:start-fails"}}); err != nil {
		t.Fatal(err)
	}
	// Make StartRunning refuse after the lease has been reserved. Ignoring the
	// queued→running update deterministically exercises post-admission cleanup.
	if _, err := db.Exec(`CREATE TRIGGER fail_start_after_usage_lease BEFORE UPDATE OF status ON ticks WHEN OLD.status='queued' AND NEW.status='running' BEGIN SELECT RAISE(IGNORE); END`); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvDispatchTargets, writeDispatchTargets(t, ""))
	resetDispatchTargetsCache()
	sp := NewSpawner(db, 1)
	// SCHED-GAP-1734: the spawner has no gateway client, so with the exec
	// fallback enabled Spawn would shell out to the LIVE hermes CLI and leak
	// a real foreman session on every suite run. Disable the fallback so the
	// nil-gateway path defers instead of exec-spawning.
	sp.SetNoExecFallback(true)
	pool := NewSlotPool(1, sp, NewLifecycleTracker(db))
	pool.SetUsagePoolPolicy(UsagePoolPolicy{Enabled: true, LocalPoolID: "local:control"})
	tickID := pool.Spawn(PackedProject{Name: "start-fails", Workdir: "/tmp"}, time.Now(), true, db)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := pool.Wait(ctx); err != nil {
		t.Fatalf("spawn did not exit after start refusal: %v", err)
	}
	assertNoActiveUsagePoolLeases(t, db)
	var activeMemberships int
	if err := db.QueryRow(`SELECT COUNT(*) FROM usage_pool_lease_members m JOIN usage_pool_leases l ON l.lease_id=m.lease_id WHERE l.tick_id=? AND l.state='active'`, tickID).Scan(&activeMemberships); err != nil || activeMemberships != 0 {
		t.Fatalf("active lease memberships after start refusal=%d err=%v", activeMemberships, err)
	}
}

func TestUsagePoolLeaseReleasedWhenSpawnPanics(t *testing.T) {
	if path := os.Getenv("USAGE_POOL_PANIC_CHILD_DB"); path != "" {
		t.Setenv(EnvDispatchTargets, os.Getenv("USAGE_POOL_PANIC_TARGETS"))
		resetDispatchTargetsCache()
		db, err := database.InitDB(path)
		if err != nil {
			t.Fatal(err)
		}
		pool := NewSlotPool(1, nil, NewLifecycleTracker(db))
		pool.SetUsagePoolPolicy(UsagePoolPolicy{Enabled: true, LocalPoolID: "local:panic"})
		pool.Spawn(PackedProject{Name: "panic-lane", Workdir: "/tmp"}, time.Now(), true, db)
		time.Sleep(time.Second)
		t.Fatal("nil spawner did not panic in production spawn lifecycle")
	}

	dbPath := filepath.Join(t.TempDir(), "panic.db")
	targetPath := filepath.Join(t.TempDir(), "dispatch-targets.jsonl")
	if err := os.WriteFile(targetPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := database.InitDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.ConfigureUsagePools(context.Background(), db, []database.UsagePool{{ID: "local:panic", Kind: "local", ActiveLimit: 1, Enabled: true}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO projects(name,repo_url,workdir,created_at,updated_at) VALUES('panic-lane','url','/tmp','now','now')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestUsagePoolLeaseReleasedWhenSpawnPanics$")
	cmd.Env = append(os.Environ(), "USAGE_POOL_PANIC_CHILD_DB="+dbPath, "USAGE_POOL_PANIC_TARGETS="+targetPath)
	output, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "nil pointer dereference") {
		t.Fatalf("child did not panic through SlotPool.spawn: err=%v output=%s", err, output)
	}
	db, err = database.InitDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	assertNoActiveUsagePoolLeases(t, db)
	var state string
	if err := db.QueryRow(`SELECT state FROM usage_pool_leases WHERE lane='panic-lane' ORDER BY created_at DESC LIMIT 1`).Scan(&state); err != nil || state != "released" {
		t.Fatalf("production panic cleanup state=%q err=%v, want released", state, err)
	}
	if err := database.ReleaseUsagePoolLease(context.Background(), db, mustQueryLeaseID(t, db, "panic-lane")); err != nil {
		t.Fatalf("repeat release after panic: %v", err)
	}
}

func TestUsagePoolLeaseReleasedByReaper(t *testing.T) {
	db := newTestDB(t)
	if _, err := db.Exec(`INSERT INTO projects(name,repo_url,workdir,created_at,updated_at) VALUES('reaper-lane','url','/tmp','now','now')`); err != nil {
		t.Fatal(err)
	}
	if err := database.ConfigureUsagePools(context.Background(), db, []database.UsagePool{
		{ID: "local:reaper", Kind: "local", ActiveLimit: 1, Enabled: true},
		{ID: "project:reaper", Kind: "project", ActiveLimit: 1, Enabled: true},
	}, map[string][]string{"reaper-lane": {"project:reaper"}}); err != nil {
		t.Fatal(err)
	}
	lifecycle := NewLifecycleTracker(db)
	if err := lifecycle.Enqueue("reaper-lane", "reaper-tick"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE ticks SET status='timeout' WHERE id='reaper-tick'`); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ReserveAll(context.Background(), db, "reaper-tick", "reaper-tick", "reaper-lane", []string{"local:reaper", "project:reaper"}); err != nil {
		t.Fatal(err)
	}
	pool := NewSlotPool(1, NewSpawner(db, 1), lifecycle)
	pool.releaseReaped([]string{"reaper-lane"})
	pool.releaseReaped([]string{"reaper-lane"})
	assertNoActiveUsagePoolLeases(t, db)
	var state string
	if err := db.QueryRow(`SELECT state FROM usage_pool_leases WHERE lease_id='reaper-tick'`).Scan(&state); err != nil || state != "released" {
		t.Fatalf("reaper lease state=%q err=%v, want released", state, err)
	}
}

func TestUsagePoolLeaseReleaseAllExits(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*testing.T)
	}{
		{name: "local acquire timeout", run: TestUsagePoolLeaseReleasedAfterLocalSlotTimeout},
		{name: "enqueue or start failure", run: TestUsagePoolLeaseReleasedWhenStartFails},
		{name: "dispatch refusal", run: TestUsagePoolLeaseReleasedAfterRemoteDispatchRefusal},
		{name: "cancel completion and timeout", run: TestUsagePoolLeaseReleaseAcrossRemoteCompletionCancelAndTimeout},
		{name: "production spawn panic", run: TestUsagePoolLeaseReleasedWhenSpawnPanics},
		{name: "reaper", run: TestUsagePoolLeaseReleasedByReaper},
	} {
		t.Run(tc.name, tc.run)
	}
}

func assertNoActiveUsagePoolLeases(t *testing.T, db *sql.DB) {
	t.Helper()
	stats, err := database.UsagePoolStats(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	for _, stat := range stats {
		if stat.Active != 0 {
			t.Fatalf("pool %s retained %d active leases", stat.PoolID, stat.Active)
		}
	}
}

// waitForSlotDropEvent waits until the slot pool publishes its drop event for
// the fixture lane, and reports false when the window closes without one.
func waitForSlotDropEvent(t *testing.T, db *sql.DB, within time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		var message string
		err := db.QueryRow(`SELECT message FROM events WHERE component='slot_pool' AND message LIKE 'slot wait expired%' LIMIT 1`).Scan(&message)
		if err == nil {
			return true
		}
		if err != sql.ErrNoRows {
			t.Fatalf("read slot-drop event: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
	return false
}

// waitForUsagePoolLeaseReleased joins the lease the caller RESERVED, in the
// store the caller owns (QA-CHS-188). The slot-drop path publishes its event
// first and releases the admission lease from the spawn goroutine's deferred
// cleanup, so asserting right after the event observes another goroutine's
// in-flight state; polling the lease row is the synchronization point. A
// store that cannot be read (closed handle, corrupt DB) fails immediately
// with that error instead of being read as "still active", so a genuine
// release failure stays distinguishable from a teardown race.
func waitForUsagePoolLeaseReleased(t *testing.T, db *sql.DB, leaseID string, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	var state string
	for {
		err := db.QueryRow(`SELECT state FROM usage_pool_leases WHERE lease_id=?`, leaseID).Scan(&state)
		if err == nil && state == "released" {
			return
		}
		if err != nil && err != sql.ErrNoRows {
			t.Fatalf("lease %s unreadable in the test's own store after %s: %v", leaseID, within, err)
		}
		if !time.Now().Before(deadline) {
			// Quote the retained occupancy, not just the surprising state —
			// with the release removed this is the assertion that fails.
			stats, statErr := database.UsagePoolStats(context.Background(), db)
			if statErr != nil {
				t.Fatalf("lease %s state=%q after %s; retained occupancy unreadable: %v", leaseID, state, within, statErr)
			}
			retained := make([]string, 0, len(stats))
			for _, stat := range stats {
				if stat.Active != 0 {
					retained = append(retained, fmt.Sprintf("%s=%d", stat.PoolID, stat.Active))
				}
			}
			t.Fatalf("pool lease %s state=%q after %s; retained active leases: %s", leaseID, state, within, strings.Join(retained, ","))
		}
		time.Sleep(time.Millisecond)
	}
}

func mustQueryLeaseID(t *testing.T, db *sql.DB, lane string) string {
	t.Helper()
	var id string
	if err := db.QueryRow(`SELECT lease_id FROM usage_pool_leases WHERE lane=? ORDER BY created_at DESC LIMIT 1`, lane).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestUsagePoolsDisabledCompatibility(t *testing.T) {
	db := newTestDB(t)
	pool := NewSlotPool(1, nil, nil)
	reserved, err := pool.reserveUsagePools(context.Background(), db, "local-lane", "compat-tick", DispatchTarget{}, false)
	if err != nil || reserved {
		t.Fatalf("disabled policy decision=%t err=%v", reserved, err)
	}
	var leases int
	if err := db.QueryRow(`SELECT COUNT(*) FROM usage_pool_leases`).Scan(&leases); err != nil || leases != 0 {
		t.Fatalf("disabled policy changed lease state: count=%d err=%v", leases, err)
	}
}

func TestUsagePoolsObserveOnlyNoMutation(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	if err := database.ConfigureUsagePools(ctx, db, []database.UsagePool{{ID: "host:bunker", Kind: "host", ActiveLimit: 8, Enabled: true}}, nil); err != nil {
		t.Fatal(err)
	}
	pool := NewSlotPool(1, nil, nil)
	pool.SetUsagePoolPolicy(UsagePoolPolicy{Enabled: true, ObserveOnly: true})
	reserved, err := pool.reserveUsagePools(ctx, db, "remote-lane", "observe-tick", DispatchTarget{HostID: "bunker"}, true)
	if err != nil || reserved {
		t.Fatalf("observe-only decision=%t err=%v", reserved, err)
	}
	var leases int
	if err := db.QueryRow(`SELECT COUNT(*) FROM usage_pool_leases`).Scan(&leases); err != nil || leases != 0 {
		t.Fatalf("observe-only created %d leases, err=%v", leases, err)
	}
}
