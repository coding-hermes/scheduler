package mcp_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/coding-hermes/scheduler/internal/database"
)

// ── SCHED-GAP-17095 companion pin: the MCP createNamespace default-on
// semantics (SCHED-GAP-17094) must survive the wave_enabled enforcement
// change. Omitted wave_enabled → true + cap 4; an explicit false still
// wins; an explicit cap is kept verbatim. (The spawn-path enforcement —
// wave_enabled=false + cap>0 → WAVE_BUDGET: 0 — is pinned in
// internal/scheduler/schedgap17095_waveoff_test.go.)

// TestMCP_NamespacesCreate_WaveDefaultOn — the MCP twin of the REST
// namespace_wave_default_test.go pins: omitted flag defaults true + cap 4
// on BOTH the returned row and the persisted row.
func TestMCP_NamespacesCreate_WaveDefaultOn(t *testing.T) {
	m := newMCPTestServer(t)
	ctx := context.Background()

	// Omitted wave_enabled AND cap → default-on true + cap 4.
	out, err := callTool(t, m, 1, "namespaces_create", map[string]interface{}{
		"id": "wave-default-on", "weight": 10,
	})
	if err != nil {
		t.Fatalf("namespaces_create omitted wave: %+v", err)
	}
	var created database.Namespace
	if err := json.Unmarshal([]byte(out), &created); err != nil {
		t.Fatalf("decode create result %q: %v", out, err)
	}
	if !created.WaveEnabled {
		t.Errorf("omitted wave_enabled must default to true (SCHED-GAP-17094), got false")
	}
	if created.WaveWorkersCap != 4 {
		t.Errorf("omitted wave_workers_cap must default to 4, got %d", created.WaveWorkersCap)
	}
	got, dbErr := database.GetNamespace(ctx, m.db, "wave-default-on")
	if dbErr != nil {
		t.Fatalf("GetNamespace: %v", dbErr)
	}
	if !got.WaveEnabled || got.WaveWorkersCap != 4 {
		t.Errorf("persisted row wave=(%v, cap %d), want (true, cap 4)", got.WaveEnabled, got.WaveWorkersCap)
	}

	// Omitted flag + explicit cap → true + the explicit cap, kept verbatim.
	if _, err := callTool(t, m, 2, "namespaces_create", map[string]interface{}{
		"id": "wave-cap9", "weight": 10, "wave_workers_cap": 9,
	}); err != nil {
		t.Fatalf("namespaces_create cap 9: %+v", err)
	}
	got, dbErr = database.GetNamespace(ctx, m.db, "wave-cap9")
	if dbErr != nil {
		t.Fatalf("GetNamespace wave-cap9: %v", dbErr)
	}
	if !got.WaveEnabled {
		t.Errorf("omitted wave_enabled with explicit cap must still default to true, got false")
	}
	if got.WaveWorkersCap != 9 {
		t.Errorf("explicit wave_workers_cap 9 must be kept, got %d", got.WaveWorkersCap)
	}

	// An explicit wave_enabled=false must win (the opt-out says so) — the
	// exact row shape the spawn-path WAVE-OFF contract keys on.
	if _, err := callTool(t, m, 3, "namespaces_create", map[string]interface{}{
		"id": "wave-optout", "weight": 10, "wave_enabled": false, "wave_workers_cap": 4,
	}); err != nil {
		t.Fatalf("namespaces_create opt-out: %+v", err)
	}
	got, dbErr = database.GetNamespace(ctx, m.db, "wave-optout")
	if dbErr != nil {
		t.Fatalf("GetNamespace wave-optout: %v", dbErr)
	}
	if got.WaveEnabled {
		t.Errorf("explicit wave_enabled=false must be honored, got true")
	}
	if got.WaveWorkersCap != 4 {
		t.Errorf("explicit wave_workers_cap 4 must be kept beside the opt-out, got %d", got.WaveWorkersCap)
	}
}
