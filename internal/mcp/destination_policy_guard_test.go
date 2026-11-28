package mcp_test

// SCHED-GAP-17087: the MCP groups tools are a reader/manager surface, not an
// approval surface. Three properties are pinned here:
//
//  1. groups_create / groups_update cannot install or persist a
//     destination_policy — the field is stripped exactly like the migration
//     ledger is, because the policy is written only by the approval path
//     (the operator API's PUT /api/v1/groups/{name} with its DEST-OVERWRITE
//     alert). Asserted against the STORE BYTES and a fresh read-back, not
//     just the response.
//  2. no groups response ever carries a raw destination — no chat id, no
//     "telegram:" prefix. An approved policy is echoed as <sha256:8> refs.
//  3. with an approved policy present, groups_get / groups_list still carry
//     only refs (red-proved during development by removing the sanitize
//     calls and watching these tests fail, then restoring them).

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/coding-hermes/scheduler/internal/blocks"
)

// Raw destination fixtures. These are the values that must NEVER appear in
// any groups tool response or, for the create/update guards, in the store.
const (
	policyRawTarget    = "telegram:-100888:77"
	policyRawException = "telegram:-100888:78"
	policyAttemptedNew = "telegram:-100888:99"
	policyChatIDLeak   = "-100888"
)

// The ref forms the responses are allowed to carry (computed at init —
// DestinationRef is a hash, not a constant).
var (
	policyRefTarget    = blocks.DestinationRef(policyRawTarget)
	policyRefException = blocks.DestinationRef(policyRawException)
)

// newDestPolicyTestServer mirrors newBlocksTestServer but keeps the store
// paths, so a test can assert on the raw groups.jsonl bytes and re-read the
// store the way a restarted process would.
func newDestPolicyTestServer(t *testing.T) (*mcpTestServer, string, string) {
	t.Helper()
	m := newMCPTestServer(t)
	dir := t.TempDir()
	groupsPath := filepath.Join(dir, "groups.jsonl")
	templatesPath := filepath.Join(dir, "templates.jsonl")
	m.server.SetBlocksStore(blocks.NewStore(groupsPath, templatesPath))
	return m, groupsPath, templatesPath
}

func assertNoRawDestination(t *testing.T, where, body string) {
	t.Helper()
	if strings.Contains(body, "telegram:") || strings.Contains(body, policyChatIDLeak) {
		t.Fatalf("%s leaked a destination:\n%s", where, body)
	}
}

func readStoreBytes(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// seedApprovedPolicy installs an approved policy the way the approval path
// does: through the blocks store itself (the same writer the operator API's
// PUT drives), never through the MCP groups tools.
func seedApprovedPolicy(t *testing.T, store *blocks.Store, group string) {
	t.Helper()
	if err := store.CreateGroup(blocks.Group{Name: group, Projects: []string{"lane-a"}}); err != nil {
		t.Fatalf("create group: %v", err)
	}
	if _, err := store.UpdateGroup(group, blocks.GroupUpdate{DestinationPolicy: &blocks.DestinationPolicy{
		Destination: policyRawTarget,
		Approved:    true,
		Exceptions: map[string]blocks.DestinationException{
			"lane-a": {Destination: policyRawException, Approved: true},
		},
	}}); err != nil {
		t.Fatalf("seed policy: %v", err)
	}
}

// TestMCP_GroupsCreateCannotInstallDestinationPolicy is guard (1) for create:
// a create body carrying destination_policy must not change the stored policy
// (there must be none), and the response must carry no chat id.
func TestMCP_GroupsCreateCannotInstallDestinationPolicy(t *testing.T) {
	m, groupsPath, templatesPath := newDestPolicyTestServer(t)

	text, err := callTool(t, m, 1, "groups_create", map[string]interface{}{
		"name": "guard-create",
		"destination_policy": map[string]interface{}{
			"destination": policyRawTarget,
			"approved":    true,
		},
	})
	if err != nil {
		t.Fatalf("groups_create: %+v", err)
	}
	assertNoRawDestination(t, "groups_create response", text)

	// The store must not hold the policy: read back through a FRESH store
	// (the restart shape) and through the raw bytes.
	fresh := blocks.NewStore(groupsPath, templatesPath)
	group, readErr := fresh.GetGroup("guard-create")
	if readErr != nil {
		t.Fatalf("read back: %v", readErr)
	}
	if group.DestinationPolicy != nil {
		t.Fatalf("create body installed a destination policy: %+v", group.DestinationPolicy)
	}
	assertNoRawDestination(t, "groups.jsonl bytes", readStoreBytes(t, groupsPath))
}

// TestMCP_GroupsUpdateCannotChangeStoredPolicy is guard (1) for update: with
// an approved policy already present, an update body carrying
// destination_policy must not change the stored policy.
func TestMCP_GroupsUpdateCannotChangeStoredPolicy(t *testing.T) {
	m, groupsPath, templatesPath := newDestPolicyTestServer(t)
	seedApprovedPolicy(t, blocks.NewStore(groupsPath, templatesPath), "guard-update")

	text, err := callTool(t, m, 1, "groups_update", map[string]interface{}{
		"name": "guard-update",
		"patch": map[string]interface{}{
			"description": "unrelated change",
			"destination_policy": map[string]interface{}{
				"destination": policyAttemptedNew,
				"approved":    true,
			},
		},
	})
	if err != nil {
		t.Fatalf("groups_update: %+v", err)
	}
	assertNoRawDestination(t, "groups_update response", text)
	if !strings.Contains(text, `"description":"unrelated change"`) {
		t.Fatalf("the unrelated patch was not applied: %s", text)
	}
	// The echoed policy carries refs, not the raw approval.
	if !strings.Contains(text, policyRefTarget) {
		t.Fatalf("groups_update response does not carry the policy ref: %s", text)
	}

	// The stored policy is byte-for-byte the seeded one: the attempted
	// replacement never reached the file.
	fresh := blocks.NewStore(groupsPath, templatesPath)
	group, readErr := fresh.GetGroup("guard-update")
	if readErr != nil {
		t.Fatalf("read back: %v", readErr)
	}
	if group.DestinationPolicy == nil ||
		group.DestinationPolicy.Destination != policyRawTarget ||
		!group.DestinationPolicy.Approved {
		t.Fatalf("an MCP update changed the stored policy: %+v", group.DestinationPolicy)
	}
	storeBytes := readStoreBytes(t, groupsPath)
	if strings.Contains(storeBytes, policyAttemptedNew) {
		t.Fatal("the attempted replacement reached the store")
	}
	if !strings.Contains(storeBytes, policyRawTarget) {
		t.Fatal("the seeded policy vanished from the store")
	}
}

// TestMCP_GroupsGetAndListCarryRefsOnly is guard (2) + (3): with an approved
// policy present, get/list responses carry only <sha256:8> refs.
func TestMCP_GroupsGetAndListCarryRefsOnly(t *testing.T) {
	m, groupsPath, templatesPath := newDestPolicyTestServer(t)
	seedApprovedPolicy(t, blocks.NewStore(groupsPath, templatesPath), "guard-read")

	text, err := callTool(t, m, 1, "groups_get", map[string]interface{}{"name": "guard-read"})
	if err != nil {
		t.Fatalf("groups_get: %+v", err)
	}
	assertNoRawDestination(t, "groups_get response", text)
	if !strings.Contains(text, policyRefTarget) || !strings.Contains(text, policyRefException) {
		t.Fatalf("groups_get response does not carry the policy refs:\n%s", text)
	}

	text, err = callTool(t, m, 2, "groups_list", map[string]interface{}{})
	if err != nil {
		t.Fatalf("groups_list: %+v", err)
	}
	assertNoRawDestination(t, "groups_list response", text)
	if !strings.Contains(text, policyRefTarget) || !strings.Contains(text, policyRefException) {
		t.Fatalf("groups_list response does not carry the policy refs:\n%s", text)
	}
}

// TestMCP_GroupsServerNeverPersistsViaCreateRoundTrip closes the loop: a
// create that strips the policy must not be able to smuggle one back in
// through a later update of the same group.
func TestMCP_GroupsServerNeverPersistsViaCreateRoundTrip(t *testing.T) {
	m, groupsPath, templatesPath := newDestPolicyTestServer(t)

	if _, err := callTool(t, m, 1, "groups_create", map[string]interface{}{
		"name":               "guard-round",
		"destination_policy": map[string]interface{}{"destination": policyRawTarget, "approved": true},
	}); err != nil {
		t.Fatalf("groups_create: %+v", err)
	}
	if _, err := callTool(t, m, 2, "groups_update", map[string]interface{}{
		"name": "guard-round",
		"patch": map[string]interface{}{
			"destination_policy": map[string]interface{}{"destination": policyAttemptedNew, "approved": true},
		},
	}); err != nil {
		t.Fatalf("groups_update: %+v", err)
	}

	fresh := blocks.NewStore(groupsPath, templatesPath)
	group, readErr := fresh.GetGroup("guard-round")
	if readErr != nil {
		t.Fatalf("read back: %v", readErr)
	}
	if group.DestinationPolicy != nil {
		t.Fatalf("an MCP round trip persisted a destination policy: %+v", group.DestinationPolicy)
	}
	assertNoRawDestination(t, "groups.jsonl bytes", readStoreBytes(t, groupsPath))
}
