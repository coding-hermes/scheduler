package mcp_test

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"
)

// TestMCP_FleetStatus_DescriptionPayloadContract pins the fleet_status
// contract both ways (DOGFOOD-032): the field list the tool description
// promises after the colon must match the payload keys the handler
// actually returns — no promised field without a payload key, and no
// payload key the description fails to promise. The description format
// "Return fleet-wide status: <field, field, ...>" slugifies each comma-
// separated phrase (lowercase, spaces→underscores) to the payload key
// that must fulfill it, so either surface drifting alone fails here.
// The former "running foremen" promise was removed because the payload
// never carried a running_foremen field.
func TestMCP_FleetStatus_DescriptionPayloadContract(t *testing.T) {
	m := newMCPTestServer(t)
	mustCreateMCPProject(t, m.db, "alpha")

	// Promised field list, read from the live tools/list registry.
	_, resp := m.call(t, map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/list",
	})
	result, ok := resp.Result.(map[string]interface{})
	if !ok {
		t.Fatalf("result not an object: %T", resp.Result)
	}
	tools, ok := result["tools"].([]interface{})
	if !ok {
		t.Fatalf("tools not an array: %T", result["tools"])
	}
	desc := ""
	for _, tool := range tools {
		td, ok := tool.(map[string]interface{})
		if !ok {
			t.Fatalf("tool not object: %T", tool)
		}
		if td["name"] == "fleet_status" {
			desc, _ = td["description"].(string)
		}
	}
	if desc == "" {
		t.Fatal("fleet_status missing from tools/list or has an empty description")
	}

	const descPrefix = "Return fleet-wide status: "
	if !strings.HasPrefix(desc, descPrefix) {
		t.Fatalf("fleet_status description lost its contract prefix: %q", desc)
	}
	phrases := strings.Split(strings.TrimPrefix(desc, descPrefix), ", ")
	promised := make([]string, 0, len(phrases))
	for _, phrase := range phrases {
		promised = append(promised, strings.ToLower(strings.ReplaceAll(strings.TrimSpace(phrase), " ", "_")))
	}
	if len(promised) == 0 {
		t.Fatalf("fleet_status description promises no fields: %q", desc)
	}

	// Payload the handler actually returns.
	_, callResp := m.call(t, map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]interface{}{
			"name":      "fleet_status",
			"arguments": map[string]interface{}{},
		},
	})
	if callResp.Error != nil {
		t.Fatalf("fleet_status error: %+v", callResp.Error)
	}
	var payload map[string]interface{}
	if err := json.Unmarshal([]byte(extractText(t, callResp.Result)), &payload); err != nil {
		t.Fatalf("fleet_status payload is not a JSON object: %v", err)
	}

	inPayload := func(key string) bool { _, ok := payload[key]; return ok }
	inPromised := func(key string) bool {
		for _, p := range promised {
			if p == key {
				return true
			}
		}
		return false
	}

	// Direction 1: every promised field must exist in the payload.
	for _, key := range promised {
		if !inPayload(key) {
			t.Errorf("description/payload drift: description promises %q but the payload lacks it (payload keys: %v)", key, payloadKeys(payload))
		}
	}
	// Direction 2: every payload key must be promised by the description.
	for key := range payload {
		if !inPromised(key) {
			t.Errorf("description/payload drift: payload returns %q but the description does not promise it (promised: %v)", key, promised)
		}
	}

	// Non-degenerate payload: the seeded project is counted.
	if got, ok := payload["total_projects"].(float64); !ok || got != 1 {
		t.Errorf("total_projects = %v, want 1", payload["total_projects"])
	}
}

func payloadKeys(m map[string]interface{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
