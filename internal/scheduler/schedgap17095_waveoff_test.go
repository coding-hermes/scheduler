package scheduler

import (
	"context"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/coding-hermes/scheduler/internal/database"
)

// ── SCHED-GAP-17095: namespaces.wave_enabled is authoritative in the
// spawn/packer path. Before this row, wave injection keyed ONLY on
// wave_workers_cap > 0, so an operator with wave_enabled=false and a
// residual cap could not opt out of waves. The contract pinned here:
//
//	wave_enabled=false + cap>0 → WAVE_BUDGET: 0 (serial) + exactly ONE
//	                            WAVE-OFF log line naming the flag and the
//	                            namespace.
//	wave_enabled=false + cap=0 → inject NOTHING (legacy default-off rows
//	                            stay byte-identical, no prompt change).
//	wave_enabled=true  + cap>0 → cap − depth, the SCHED-GAP-17094 default-on
//	                            behavior, unchanged.
//
// The admission-layer shed (resolveWaveShed) gates on the flag too: a
// wave-off namespace is never shed.

// TestWaveBudget_WaveEnabledFalseCapPositiveInjectsSerialZero — the AC pin:
// wave_enabled=false with wave_workers_cap=4 must inject WAVE_BUDGET: 0
// (a serial tick) and log exactly one WAVE-OFF line citing the flag, the
// namespace and the project. RED-proven against the pre-fix code: the old
// arithmetic injected WAVE_BUDGET: 4.
func TestWaveBudget_WaveEnabledFalseCapPositiveInjectsSerialZero(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	if err := database.CreateNamespace(ctx, db, &database.Namespace{
		ID: "waveoff", Weight: 10, Reserved: 1, HardCap: 100,
		Enabled: true, WaveEnabled: false, WaveWorkersCap: 4,
	}); err != nil {
		t.Fatalf("CreateNamespace: %v", err)
	}

	// The budget resolution itself: 0 injected, inject=true (serial line).
	s := NewSpawner(db, 5)
	n, inject := s.waveBudget(PackedProject{Name: "demo", NamespaceID: "waveoff"})
	if !inject || n != 0 {
		t.Fatalf("waveBudget(wave_enabled=false, cap=4) = (%d, %v), want (0, true) — the opt-out must inject the serial budget", n, inject)
	}

	// The full spawn prompt: legacy body + exactly the serial line.
	p := PackedProject{Name: "demo", NamespaceID: "waveoff"}
	tickID := "demo-tick-17095"

	var buf lockedBuffer
	orig := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(orig) })

	out := s.buildSpawnPrompt(p, tickID)
	want := buildForemanPrompt(p, tickID) + "\n" + waveBudgetLine(0)
	if out != want {
		t.Errorf("flag-off spawn prompt not the serial budget:\n got: %q\nwant: %q", out, want)
	}

	line := buf.String()
	if got := strings.Count(line, "WAVE-OFF"); got != 1 {
		t.Errorf("WAVE-OFF log lines = %d, want exactly 1; log:\n%s", got, line)
	}
	for _, want := range []string{"wave_enabled=false", "waveoff", "demo"} {
		if !strings.Contains(line, want) {
			t.Errorf("WAVE-OFF log line must name %q; log:\n%s", want, line)
		}
	}
	if strings.Contains(line, "WAVE-SHED") {
		t.Errorf("flag-off namespace must log WAVE-OFF, never WAVE-SHED; log:\n%s", line)
	}
}

// TestWaveBudget_WaveOffNoCapByteIdentical — a legacy default-off row (flag
// false, cap 0) keeps the pre-17095 contract: NOTHING is injected, the
// prompt stays byte-identical to buildForemanPrompt, and no WAVE-OFF line
// fires (the default-off fleet sees zero prompt change, exactly as the
// S12 default-off doctrine requires).
func TestWaveBudget_WaveOffNoCapByteIdentical(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	if err := database.CreateNamespace(ctx, db, &database.Namespace{
		ID: "legacyoff", Weight: 10, Reserved: 1, HardCap: 100,
		Enabled: true, WaveEnabled: false, WaveWorkersCap: 0,
	}); err != nil {
		t.Fatalf("CreateNamespace: %v", err)
	}

	s := NewSpawner(db, 5)
	if n, inject := s.waveBudget(PackedProject{Name: "demo", NamespaceID: "legacyoff"}); inject || n != 0 {
		t.Fatalf("waveBudget(legacy default-off) = (%d, %v), want (0, false) — inject NOTHING", n, inject)
	}

	var buf lockedBuffer
	orig := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(orig) })

	p := PackedProject{Name: "demo", NamespaceID: "legacyoff"}
	out := s.buildSpawnPrompt(p, "demo-tick-17095")
	if out != buildForemanPrompt(p, "demo-tick-17095") {
		t.Errorf("legacy default-off prompt changed — must stay byte-identical:\n got: %q", out)
	}
	if strings.Contains(buf.String(), "WAVE-OFF") {
		t.Errorf("legacy default-off row must not log WAVE-OFF; log:\n%s", buf.String())
	}
}

// TestWaveBudget_WaveEnabledTrueKeepsBudget — enforcement must not dent the
// SCHED-GAP-17094 default-on behavior: wave_enabled=true with cap=4 still
// injects the full WAVE_BUDGET: 4 (no live depth), byte-identical to the
// legacy + budget-line shape.
func TestWaveBudget_WaveEnabledTrueKeepsBudget(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	if err := database.CreateNamespace(ctx, db, &database.Namespace{
		ID: "waveon", Weight: 10, Reserved: 1, HardCap: 100,
		Enabled: true, WaveEnabled: true, WaveWorkersCap: 4,
	}); err != nil {
		t.Fatalf("CreateNamespace: %v", err)
	}

	s := NewSpawner(db, 5)
	if n, inject := s.waveBudget(PackedProject{Name: "demo", NamespaceID: "waveon"}); !inject || n != 4 {
		t.Fatalf("waveBudget(wave_enabled=true, cap=4) = (%d, %v), want (4, true) — default-on unchanged", n, inject)
	}

	p := PackedProject{Name: "demo", NamespaceID: "waveon"}
	out := s.buildSpawnPrompt(p, "demo-tick-17095")
	want := buildForemanPrompt(p, "demo-tick-17095") + "\n" + waveBudgetLine(4)
	if out != want {
		t.Errorf("wave-enabled prompt not the full budget:\n got: %q\nwant: %q", out, want)
	}
}

// TestPack_WaveShedRequiresWaveEnabled — the packer shed gates on the flag
// too (SCHED-GAP-17095): a live wave in a wave_enabled=false namespace never
// sheds its members (the spawn resolves WAVE-OFF serial on its own), while a
// wave_enabled=true namespace with the same cap and live wave still sheds.
func TestPack_WaveShedRequiresWaveEnabled(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	shedOff, shedOn := "shedoff", "shedon"
	if err := database.CreateNamespace(ctx, db, &database.Namespace{
		ID: shedOff, Weight: 10, Reserved: 1, HardCap: 100,
		Enabled: true, WaveEnabled: false, WaveWorkersCap: 3,
	}); err != nil {
		t.Fatalf("CreateNamespace shedoff: %v", err)
	}
	if err := database.CreateNamespace(ctx, db, &database.Namespace{
		ID: shedOn, Weight: 10, Reserved: 1, HardCap: 100,
		Enabled: true, WaveEnabled: true, WaveWorkersCap: 3,
	}); err != nil {
		t.Fatalf("CreateNamespace shedon: %v", err)
	}

	makeNsProject := func(name, ns string) {
		t.Helper()
		id := ns
		p := &database.Project{
			Name: name, RepoURL: "https://example.com/" + name,
			Workdir: "/tmp/" + name, Weight: 1, Priority: 5,
			CooldownS: 0, DecayRate: 1.0, Enabled: true, NamespaceID: &id,
		}
		if err := database.CreateProject(ctx, db, p); err != nil {
			t.Fatalf("CreateProject %s: %v", name, err)
		}
	}
	for _, n := range []string{"shedoff-a", "shedoff-b"} {
		makeNsProject(n, shedOff)
	}
	for _, n := range []string{"shedon-a", "shedon-b"} {
		makeNsProject(n, shedOn)
	}

	// One live 3-worker wave per namespace (the shed precondition).
	for _, tc := range []struct{ proj string }{{"shedoff-a"}, {"shedon-a"}} {
		tick := &database.Tick{
			ID: tc.proj + "-wave-17095", ProjectName: tc.proj,
			Status: database.StatusRunning, WorkerCount: 3,
			SpawnedAt: time.Now().UTC().Format(time.RFC3339),
		}
		if err := database.CreateTick(ctx, db, tick); err != nil {
			t.Fatalf("CreateTick %s: %v", tick.ID, err)
		}
	}

	nss, err := database.ListNamespaces(ctx, db, false)
	if err != nil {
		t.Fatalf("ListNamespaces: %v", err)
	}
	projs, err := database.ListProjects(ctx, db, false)
	if err != nil {
		t.Fatalf("ListProjects: %v", err)
	}
	calc := NewUrgencyCalculator(time.Minute, time.Hour, 10)
	mp := NewMultiPoolPacker(100, 10, nil)
	mp.SetWaveShedDB(db)

	result := mp.Pack(projs, nss, calc, nil, []string{"shedoff-a", "shedon-a"}, time.Now())

	var offSerial, onSerial *bool
	for i := range result.Projects {
		pp := &result.Projects[i]
		switch pp.Name {
		case "shedoff-b":
			v := pp.WaveSerial
			offSerial = &v
		case "shedon-b":
			v := pp.WaveSerial
			onSerial = &v
		}
	}
	if offSerial == nil {
		t.Fatal("shedoff-b did not pack — fixture broken (namespace must still pack, shed is serial-only, not a block)")
	}
	if *offSerial {
		t.Error("shedoff-b must NOT be WaveSerial — wave_enabled=false namespaces are never shed (SCHED-GAP-17095); the opt-out shows up as WAVE-OFF at spawn, not as a pack-time shed")
	}
	if onSerial == nil {
		t.Fatal("shedon-b did not pack — fixture broken")
	}
	if !*onSerial {
		t.Error("shedon-b must be WaveSerial — the shed still applies to wave_enabled=true namespaces (SCHED-GAP-113 unchanged)")
	}
}
