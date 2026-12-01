package mcp_test

// DOGFOOD-046 — the MCP dispatcher must honour three JSON-RPC 2.0 / MCP
// Streamable-HTTP base-protocol MUSTs that it previously violated:
//
//  1. JSON-RPC 2.0 §4.1 — the server MUST NOT reply to a Notification; MCP
//     Streamable HTTP (2025-03-26) says a POST whose body is solely
//     notifications/responses answers HTTP 202 with an empty body.
//  2. MCP Utilities/Ping — {"jsonrpc":"2.0","id":N,"method":"ping"} answers
//     {"jsonrpc":"2.0","id":N,"result":{}}.
//  3. MCP Streamable HTTP — a server that offers no SSE stream answers GET /mcp
//     with 405 Method Not Allowed, not 200 plus a -32600 envelope.
//
// Every probe here drives the real handler through the httptest server, so a
// regression in the method switch (not a test double) turns these red.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// rawPost sends body verbatim to /mcp and returns the status plus the raw bytes.
func rawPost(t *testing.T, url, body string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url+"/mcp", bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

// TestDOGFOOD046_NotificationGets202EmptyBody pins MUST 1.
func TestDOGFOOD046_NotificationGets202EmptyBody(t *testing.T) {
	m := newMCPTestServer(t)
	for _, method := range []string{"notifications/initialized", "notifications/cancelled"} {
		body := `{"jsonrpc":"2.0","method":"` + method + `"}`
		status, raw := rawPost(t, m.ts.URL, body)
		if status != http.StatusAccepted {
			t.Errorf("%s: status = %d, want %d (JSON-RPC notifications must not be replied to)", method, status, http.StatusAccepted)
		}
		if len(raw) != 0 {
			t.Errorf("%s: body = %q, want empty (no JSON-RPC envelope for a notification)", method, string(raw))
		}
	}
}

// TestDOGFOOD046_UnknownNotificationStillSilent proves the silence rule is
// method-agnostic: any id-less message is a notification, so an unknown
// notification must not be answered with -32601 either.
func TestDOGFOOD046_UnknownNotificationStillSilent(t *testing.T) {
	m := newMCPTestServer(t)
	status, raw := rawPost(t, m.ts.URL, `{"jsonrpc":"2.0","method":"rooting/not-implemented"}`)
	if status != http.StatusAccepted {
		t.Errorf("status = %d, want %d", status, http.StatusAccepted)
	}
	if len(raw) != 0 {
		t.Errorf("body = %q, want empty", string(raw))
	}
}

// TestDOGFOOD046_PingAnswersEmptyResult pins MUST 2.
func TestDOGFOOD046_PingAnswersEmptyResult(t *testing.T) {
	m := newMCPTestServer(t)
	status, raw := rawPost(t, m.ts.URL, `{"jsonrpc":"2.0","id":7,"method":"ping"}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%q)", status, string(raw))
	}
	var parsed struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      *int            `json:"id"`
		Result  json.RawMessage `json:"result"`
		Error   *struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal: %v (body=%q)", err, string(raw))
	}
	if parsed.Error != nil {
		t.Fatalf("ping answered an error (code=%d, body=%q); a keepalive client reads this as a dead server", parsed.Error.Code, string(raw))
	}
	if parsed.ID == nil || *parsed.ID != 7 {
		t.Errorf("id = %v, want 7 echoed back", parsed.ID)
	}
	if strings.TrimSpace(string(parsed.Result)) != "{}" {
		t.Errorf("result = %s, want {}", string(parsed.Result))
	}
}

// TestDOGFOOD046_GetMCPIs405 pins MUST 3 for both non-POST verbs.
func TestDOGFOOD046_GetMCPIs405(t *testing.T) {
	m := newMCPTestServer(t)
	for _, verb := range []string{http.MethodGet, http.MethodDelete} {
		req, err := http.NewRequest(verb, m.ts.URL+"/mcp", nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", verb, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s /mcp status = %d, want %d", verb, resp.StatusCode, http.StatusMethodNotAllowed)
		}
		if len(raw) != 0 {
			t.Errorf("%s /mcp body = %q, want empty", verb, string(raw))
		}
	}
}

// TestDOGFOOD046_HappyPathsUnchanged guards the blast radius: initialize,
// tools/list and the tools/call unknown-tool path keep their existing shapes,
// and an id-carrying unknown method still gets -32601 (a real request MUST be
// answered).
func TestDOGFOOD046_HappyPathsUnchanged(t *testing.T) {
	m := newMCPTestServer(t)

	status, parsed := m.call(t, map[string]interface{}{"jsonrpc": "2.0", "id": 1, "method": "initialize"})
	if status != http.StatusOK || parsed.Error != nil || parsed.Result == nil {
		t.Fatalf("initialize = status %d, err %+v, want a result", status, parsed.Error)
	}

	status, parsed = m.call(t, map[string]interface{}{"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
	if status != http.StatusOK || parsed.Error != nil {
		t.Fatalf("tools/list = status %d, err %+v", status, parsed.Error)
	}
	tools, ok := parsed.Result.(map[string]interface{})["tools"].([]interface{})
	if !ok || len(tools) == 0 {
		t.Fatalf("tools/list result carries no tools: %+v", parsed.Result)
	}

	status, parsed = m.call(t, map[string]interface{}{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]interface{}{"name": "no_such_tool", "arguments": map[string]interface{}{}},
	})
	if status != http.StatusOK {
		t.Fatalf("tools/call unknown tool status = %d, want 200", status)
	}
	if parsed.Error == nil || !strings.Contains(parsed.Error.Message, "unknown tool") {
		t.Fatalf("tools/call unknown tool = %+v, want an 'unknown tool' error", parsed.Error)
	}

	status, parsed = m.call(t, map[string]interface{}{"jsonrpc": "2.0", "id": 4, "method": "resources/list"})
	if parsed.Error == nil || parsed.Error.Code != -32601 {
		t.Errorf("id-carrying unknown method = %+v (status %d), want -32601", parsed.Error, status)
	}
}
