package main

// SCHED-GAP-17087, sync half — cross-node propagation of groups.jsonl is OUT
// OF SCOPE (docs/api.md: "groups.jsonl has no sync path — the file is the
// source of truth for the node that owns it"). What must hold instead is that
// divergence is DETECTABLE: two stores holding different approved mappings
// produce different DestinationPolicyFingerprint values, on both surfaces an
// operator compares — the schedulerd DEST-STORE boot line (which computes
// blocks.DestinationPolicyFingerprint over a fresh ListGroups of the file) and
// destaudit --json (whose policy_fingerprint field is the same primitive over
// the same read path).
//
// This test drives the real `destaudit --json` surface (run()) against two
// real groups.jsonl stores and pins the boot-line contract separately in
// cmd/schedulerd (TestDestStoreBootLineBindsThePolicyFingerprint).

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/coding-hermes/scheduler/internal/blocks"
	"github.com/coding-hermes/scheduler/internal/database"
)

// TestDivergentStoresAreDetectableByPolicyFingerprint proves the detection
// property end to end: same group name, different approved destination, two
// files — the JSON reports must disagree, and each must agree with what a
// fresh store read (the schedulerd boot shape) computes.
func TestDivergentStoresAreDetectableByPolicyFingerprint(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "scheduler.db")
	if _, err := database.InitDB(dbPath); err != nil {
		t.Fatalf("InitDB: %v", err)
	}

	pathA := filepath.Join(dir, "a-groups.jsonl")
	pathB := filepath.Join(dir, "b-groups.jsonl")
	templatesPath := filepath.Join(dir, "templates.jsonl")
	for path, target := range map[string]string{
		pathA: auditTargetA,
		pathB: auditTargetB,
	} {
		store := blocks.NewStore(path, templatesPath)
		if err := store.CreateGroup(blocks.Group{Name: "conv-group", Projects: []string{"lane"}}); err != nil {
			t.Fatalf("create group in %s: %v", path, err)
		}
		if _, err := store.UpdateGroup("conv-group", blocks.GroupUpdate{DestinationPolicy: &blocks.DestinationPolicy{
			Destination: target,
			Approved:    true,
		}}); err != nil {
			t.Fatalf("approve policy in %s: %v", path, err)
		}
	}

	fp := map[string]string{}
	for _, path := range []string{pathA, pathB} {
		var out, errOut strings.Builder
		if code := run([]string{"--db", dbPath, "--groups", path, "--json"}, &out, &errOut); code != 0 {
			t.Fatalf("destaudit --json %s: exit %d, stderr: %s", path, code, errOut.String())
		}
		var report struct {
			PolicyFingerprint string `json:"policy_fingerprint"`
		}
		if err := json.Unmarshal([]byte(out.String()), &report); err != nil {
			t.Fatalf("decode %s report: %v\n%s", path, err, out.String())
		}
		if !strings.HasPrefix(report.PolicyFingerprint, "sha256:") {
			t.Fatalf("%s fingerprint = %q", path, report.PolicyFingerprint)
		}
		fp[path] = report.PolicyFingerprint

		// The audit surface must agree with the boot-line surface: a fresh
		// store read of the same file (the schedulerd boot shape) computes
		// exactly this value.
		groups, err := blocks.NewStore(path, templatesPath).ListGroups()
		if err != nil {
			t.Fatalf("fresh read %s: %v", path, err)
		}
		if want := blocks.DestinationPolicyFingerprint(groups); report.PolicyFingerprint != want {
			t.Fatalf("%s: json fingerprint %q != fresh-read fingerprint %q", path, report.PolicyFingerprint, want)
		}

		// And neither surface may publish the destination.
		for _, raw := range []string{auditTargetA, auditTargetB, "telegram:"} {
			if strings.Contains(out.String(), raw) {
				t.Fatalf("%s: json report leaked %q:\n%s", path, raw, out.String())
			}
		}
	}

	if fp[pathA] == fp[pathB] {
		t.Fatalf("two stores with different approved mappings share a fingerprint (%s) — divergence is silent", fp[pathA])
	}

	// Re-reading the same file must be stable: a node reboots to the same
	// fingerprint it reported before.
	groups, err := blocks.NewStore(pathA, templatesPath).ListGroups()
	if err != nil {
		t.Fatalf("re-read: %v", err)
	}
	if again := blocks.DestinationPolicyFingerprint(groups); again != fp[pathA] {
		t.Fatalf("fingerprint not stable across re-reads: %q then %q", fp[pathA], again)
	}
}
