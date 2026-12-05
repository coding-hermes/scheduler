package scheduler

import (
	"context"
	"database/sql"
	"log"
	"math"
	"sync"
)

// SCHED-GAP-125 — load-average admission gate (Bane 2026-09-16):
//
//	"we might want to add another gate that people can decide to enable but
//	 to also use the load average to decide if they should run or not — for
//	 example we are a 16 core machine so if the load average is below 12
//	 maybe that is a good time to be running things so we don't overload
//	 the machine"
//
// Design law applied (zero hardcoding, Bane's standing rule):
//   - The threshold is CONFIG, not code: --load-gate-threshold flag
//     (env SCHEDULER_LOAD_GATE_THRESHOLD, TOML [scheduler] load_gate_threshold).
//     0 = disabled (the default — fleet behavior is byte-identical when unset).
//   - Namespaces can OPT OUT via load_gate='off' (migration v31): an
//     always-on infra lane keeps ticking even under load.
//   - The gate lives in SlotPool.spawn (the G7 ruling placement for
//     admission gates) and DEFERS, it does not cancel: the project stays
//     selected, gets re-picked on the next evaluation once load drops.
//     No cooldown damage, no tick consumed, no progress penalty.
//   - Sampled fresh at decision time (x/sys cpu load, 1-minute Linux
//     loadavg decay — the same number uptime prints).

var (
	loadThreshold, loadHardThreshold float64
	loadMu                           sync.RWMutex
)

// SetLoadGateThreshold installs the global threshold (0 disables the gate).
// Called once from main/loop wiring; last writer wins.
func SetLoadGateThreshold(threshold float64) {
	loadMu.Lock()
	defer loadMu.Unlock()
	loadThreshold = threshold
}

// loadGateThreshold returns the active threshold (0 = disabled).
func loadGateThreshold() float64 {
	loadMu.RLock()
	defer loadMu.RUnlock()
	return loadThreshold
}

// currentLoad1m returns the 1-minute load average; ok=false when the
// platform provides no reading (gate fails open on missing telemetry).
// The sampler is PLATFORM-SPLIT (SCHED-GAP-201): the real reading is
// Linux-only (unix.Sysinfo + SI_LOAD_SHIFT) and lives in
// load_gate_linux.go (//go:build linux); non-Linux builds get the
// always-missing stub in load_gate_other.go (//go:build !linux) —
// see that file for the gate-inactive consequence. Var (not func) so
// tests can inject a deterministic sampler on every platform.

// loadGateActive reports whether the gate is enabled AND the current load
// average is at or above the threshold (i.e. new spawns should defer).
// Missing telemetry → fail open (never block on absent data).
func loadGateActive() bool {
	return !projectLoadDecision(nil, "", "").allow
}

// loadGateSnapshot returns the reading and threshold for LOGGING (Bane
// 2026-09-25): a deferral must record what the gate actually saw, not just
// that it fired. ok=false when the gate is disabled or the platform has no
// reading — the caller then omits the fields rather than inventing a zero.
func loadGateSnapshot() (l1, threshold float64, ok bool) {
	t := loadGateThreshold()
	if t <= 0 {
		return 0, t, false
	}
	v, have := currentLoad1m()
	if !have {
		return 0, t, false
	}
	return v, t, true
}

// namespaceLoadGateOff reports whether the given namespace opted out
// (load_gate='off'). Unknown namespace / ” / DB error → false (gate applies).
func namespaceLoadGateOff(db *sql.DB, nsID string) bool {
	if db == nil || nsID == "" {
		return false
	}
	var mode string
	err := db.QueryRowContext(context.Background(),
		`SELECT load_gate FROM namespaces WHERE id = ?`, nsID).Scan(&mode)
	if err != nil {
		if err != sql.ErrNoRows {
			log.Printf("LOAD-GATE: namespace lookup %s: %v (fail open — gate applies)", nsID, err)
		}
		return false
	}
	return mode == "off"
}

// SetLoadGateHardThreshold sets the load at which batch lanes also defer.
// Without a hard threshold above the soft floor, the original single gate applies.
func SetLoadGateHardThreshold(threshold float64) {
	loadMu.Lock()
	defer loadMu.Unlock()
	loadHardThreshold = threshold
}

type loadDecision struct {
	allow  bool
	tier   string
	nice   int
	reason string
}

func decideLoad(load, soft, hard float64, batch, off bool) loadDecision {
	switch {
	case off || soft <= 0 || load < soft:
		return loadDecision{true, "normal", 0, "unrestricted"}
	case !(load < hard) || math.IsInf(hard, 1):
		return loadDecision{false, "hard_blocked", 0, "at capacity"}
	case batch:
		return loadDecision{true, "batch", 19, "background lane"}
	default:
		return loadDecision{false, "interactive_blocked", 0, "above soft floor"}
	}
}

func projectLoadDecision(db *sql.DB, ns, name string) loadDecision {
	loadMu.RLock()
	soft, hard := loadThreshold, loadHardThreshold
	loadMu.RUnlock()
	var load float64
	if soft > 0 {
		var ok bool
		load, ok = currentLoad1m()
		if !ok {
			return loadDecision{true, "normal", 0, "missing telemetry"}
		}
	}
	// Only named satellite roles enter the batch band.
	return decideLoad(load, soft, hard, IsRoleSuffixLane(name), soft > 0 && load >= soft && namespaceLoadGateOff(db, ns))
}

// LoadGateShouldDefer reports the interactive admission verdict for a namespace.
func LoadGateShouldDefer(db *sql.DB, nsID string) bool {
	return !projectLoadDecision(db, nsID, "").allow
}
