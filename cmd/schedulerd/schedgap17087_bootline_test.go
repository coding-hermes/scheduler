package main

// SCHED-GAP-17087, sync half — the schedulerd side of the divergence-detection
// contract. Cross-node propagation of groups.jsonl is out of scope (no sync
// path exists); the operator detects divergence by comparing the DEST-STORE
// boot line's policy_fingerprint against `destaudit --json`'s
// policy_fingerprint. That comparison is only honest if the boot line computes
// its fingerprint from the SAME shared primitive over the SAME fresh read of
// the file — this source-invariant guard pins that wiring, so a local digest,
// a cached read or a dropped field cannot silently break the comparison.

import (
	"os"
	"strings"
	"testing"
)

// TestDestStoreBootLineBindsThePolicyFingerprint asserts, on main.go's source,
// that the DEST-STORE boot line still prints policy_fingerprint from
// blocks.DestinationPolicyFingerprint(bootGroups) — the primitive destaudit's
// JSON surface uses. Each assertion is independently load-bearing: the format
// string proves the field is printed, the expression proves where the value
// comes from.
func TestDestStoreBootLineBindsThePolicyFingerprint(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	source := string(src)

	wantLine := "DEST-STORE: groups=%s approved_policies=%d policy_fingerprint=%s"
	if !strings.Contains(source, wantLine) {
		t.Fatalf("the DEST-STORE boot line no longer prints a policy_fingerprint (want %q in main.go)", wantLine)
	}
	if !strings.Contains(source, "blocks.DestinationPolicyFingerprint(bootGroups)") {
		t.Fatal("the boot line's fingerprint is not computed by blocks.DestinationPolicyFingerprint(bootGroups) — the schedulerd/destaudit comparison is no longer apples-to-apples")
	}
	if !strings.Contains(source, "deliveryGroups.ListGroups()") {
		t.Fatal("the boot fingerprint is not read from a fresh ListGroups of the groups file — a cached or local value would break cross-node comparison")
	}
}
