package scheduler

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/coding-hermes/scheduler/internal/database"
)

// ── Owner ruling 2026-11-30: the LOAD dimension never decides how far a
// foreman scales out. The load gate exists to bound how many FOREMEN run at
// once (admission), not the wave depth INSIDE one foreman's tick ("Don't let
// the load stuff decide how far we scale out — it is only there to limit the
// number of foreman, not what the foreman does").
//
// SCHED-GAP-170's 1-worker-per-spare-load-point clamp is REMOVED by this
// ruling: WAVE_BUDGET is cap − live depth, full stop, whatever the host load
// reads. These tests pin both directions.

func setLoadForTest(t *testing.T, v float64, ok bool) {
	t.Helper()
	prev := currentLoad1m
	currentLoad1m = func() (float64, bool) { return v, ok }
	t.Cleanup(func() { currentLoad1m = prev })
}

// TestWaveBudgetIgnoresHostLoad — the ruling, at the composition boundary:
// a namespace capped at 12 must inject WAVE_BUDGET: 12 even when the 1m load
// average is at/above the load-gate threshold. Pre-ruling this clamped to 1.
func TestWaveBudgetIgnoresHostLoad(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	ns := "ruling-capped"
	if err := database.CreateNamespace(ctx, db, &database.Namespace{
		ID: ns, Weight: 10, Reserved: 1, HardCap: 100,
		// SCHED-GAP-17095: a wave-capable namespace carries the flag.
		Enabled: true, WaveEnabled: true, WaveWorkersCap: 12,
	}); err != nil {
		t.Fatalf("CreateNamespace: %v", err)
	}
	// Host under heavy load: far above the load-gate threshold (12).
	setLoadForTest(t, 16.0, true)
	// Legacy wiring may still install a ceiling — it must be inert.
	SetWaveLoadCeiling(12)
	t.Cleanup(func() { SetWaveLoadCeiling(0) })

	s := NewSpawner(db, 5)
	p := PackedProject{Name: "demo", Workdir: "/home/kara/demo", NamespaceID: ns}
	out := s.buildSpawnPrompt(p, "demo-tick")
	if !strings.Contains(out, waveBudgetLine(12)) {
		t.Fatalf("load 16 must NOT shrink the wave budget: want %q in prompt, got:\n%s",
			waveBudgetLine(12), out)
	}
}

// TestWaveBudgetStillCapMinusDepth — the depth arithmetic survives the
// ruling: cap=5 with a live 2-worker wave injects 3 regardless of load.
func TestWaveBudgetStillCapMinusDepth(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	ns := "ruling-depth"
	if err := database.CreateNamespace(ctx, db, &database.Namespace{
		ID: ns, Weight: 10, Reserved: 1, HardCap: 100,
		// SCHED-GAP-17095: a wave-capable namespace carries the flag.
		Enabled: true, WaveEnabled: true, WaveWorkersCap: 5,
	}); err != nil {
		t.Fatalf("CreateNamespace: %v", err)
	}
	waveProj := database.Project{
		Name: "wave-host", RepoURL: "https://example.com/w", Workdir: "/tmp/w2",
		Weight: 1, Priority: 5, CooldownS: 0, DecayRate: 1.0,
		Model: "m", Provider: "p", Enabled: true, NamespaceID: &ns,
	}
	if err := database.CreateProject(ctx, db, &waveProj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	if err := database.CreateTick(ctx, db, &database.Tick{
		ID: "wave-host-t9", ProjectName: "wave-host",
		Status: database.StatusRunning, WorkerCount: 2,
		SpawnedAt: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("CreateTick: %v", err)
	}
	setLoadForTest(t, 16.0, true)

	s := NewSpawner(db, 5)
	p := PackedProject{Name: "demo", Workdir: "/home/kara/demo", NamespaceID: ns}
	out := s.buildSpawnPrompt(p, "demo-tick")
	if !strings.Contains(out, waveBudgetLine(3)) {
		t.Fatalf("cap 5 − depth 2 must inject %q under load, got:\n%s", waveBudgetLine(3), out)
	}
}

func TestWaveBudgetLineExactText(t *testing.T) {
	got := waveBudgetLine(7)
	want := "WAVE_BUDGET: 7 — max concurrent wave workers this tick (0 = serial tick, do not compose a wave)."
	if got != want {
		t.Fatalf("budget line drifted:\n got: %s\nwant: %s", got, want)
	}
	if !strings.Contains(waveBudgetReminder, "INDEPENDENT") {
		t.Fatalf("reminder must carry the independent-rows-only rule: %s", waveBudgetReminder)
	}
}
