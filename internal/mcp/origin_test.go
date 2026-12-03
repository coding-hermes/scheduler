package mcp_test

// DOGFOOD-045 — the MCP streamable-HTTP transport must refuse cross-origin
// requests (DNS rebinding class) at the transport layer, while keeping
// non-browser clients (no Origin header) and same-origin browser traffic
// working. Every probe drives the real Handler() through an httptest server,
// so a regression in the guard (not a test double) turns these red.
//
// The critical arm is the rebound-Host probe: a DNS-rebinding page sends
// Host: evil.example:9931 together with Origin: http://evil.example:9931, so
// any guard that compares Origin against the request's own Host header
// accepts the very request it exists to refuse. The guard must match only
// the daemon's wired origins, or the request's loopback/IP-literal host.

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coding-hermes/scheduler/internal/mcp"
)

// mcpPost sends an initialize POST to /mcp with an optional Origin header and
// an optional Host override, returning status, body and response headers.
func mcpPost(t *testing.T, base, origin, host string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, base+"/mcp",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if host != "" {
		req.Host = host // overrides the Host header; connection still goes to base
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

// assertRefused pins the refusal shape for one request: HTTP 403, a body that
// names the DNS-rebinding refusal, and NO JSON-RPC envelope or tool payload —
// the attacker's script must not be able to read the refusal as an RPC reply.
func assertRefused(t *testing.T, label string, status int, body string) {
	t.Helper()
	if status != http.StatusForbidden {
		t.Errorf("%s: status = %d, want 403", label, status)
	}
	if !strings.Contains(body, "DNS rebinding guard") || !strings.Contains(body, "refused") {
		t.Errorf("%s: body %q does not name the cross-origin refusal", label, body)
	}
	if strings.Contains(body, `"jsonrpc"`) || strings.Contains(body, `"tools"`) {
		t.Errorf("%s: body %q carries a JSON-RPC/tool payload — the refusal must be transport-level", label, body)
	}
}

// assertInitialized pins the handler-reached shape: HTTP 200 with the real
// initialize result (protocolVersion), proving the request traversed the
// guard AND the dispatcher.
func assertInitialized(t *testing.T, label string, status int, body string) {
	t.Helper()
	if status != http.StatusOK {
		t.Fatalf("%s: status = %d, want 200 (body=%q)", label, status, body)
	}
	if !strings.Contains(body, `"protocolVersion":"2024-11-05"`) {
		t.Errorf("%s: body %q is not the initialize result — the request did not reach the handler", label, body)
	}
}

// TestDOGFOOD045_CrossOriginRefused is the table over refused origins: every
// foreign, malformed, or scheme-mismatched Origin gets 403 with the named
// refusal and no payload.
func TestDOGFOOD045_CrossOriginRefused(t *testing.T) {
	m := newMCPTestServer(t)
	base := m.ts.URL // http://127.0.0.1:<port>

	cases := []struct {
		label  string
		origin string
		host   string // empty = default (the httptest host)
	}{
		{"foreign origin, default host", "https://evil.example", ""},
		{"foreign origin with foreign port", "http://evil.example:9931", ""},
		{"REBOUND: attacker origin AND attacker Host (the Host-comparison trap)", "http://evil.example:9931", "evil.example:9931"},
		{"foreign name on the daemon's own port", "http://attacker.test:" + strings.TrimPrefix(base, "http://127.0.0.1:"), ""},
		{"https origin against http transport (scheme mismatch)", "https://127.0.0.1:" + strings.TrimPrefix(base, "http://127.0.0.1:"), ""},
		{"null origin (sandboxed frame)", "null", ""},
		{"garbage origin", "not-a-url", ""},
		{"origin without host", "http://", ""},
	}
	for _, tc := range cases {
		status, body := mcpPost(t, base, tc.origin, tc.host)
		assertRefused(t, tc.label, status, body)
	}
}

// TestDOGFOOD045_NoOriginReachesHandler pins the non-browser contract: a
// request with NO Origin header — what every SDK, curl call, and the Hermes
// plugin sends — passes the guard and reaches the real dispatcher.
func TestDOGFOOD045_NoOriginReachesHandler(t *testing.T) {
	m := newMCPTestServer(t)
	status, body := mcpPost(t, m.ts.URL, "", "")
	assertInitialized(t, "no Origin header", status, body)
}

// TestDOGFOOD045_SameOriginAccepted pins criterion 3: a same-origin browser
// request (Origin = the daemon's own loopback scheme/host/port, as a
// dashboard fetch presents it) is accepted end to end on an UNCONFIGURED
// server — the loopback arm must not depend on main.go wiring.
func TestDOGFOOD045_SameOriginAccepted(t *testing.T) {
	m := newMCPTestServer(t)
	base := m.ts.URL
	status, body := mcpPost(t, base, base, "")
	assertInitialized(t, "same-origin loopback (Origin == request origin)", status, body)

	// The localhost alias of the same port: the dashboard origin for a
	// localhost-named deployment.
	port := strings.TrimPrefix(base, "http://127.0.0.1:")
	status, body = mcpPost(t, base, "http://localhost:"+port, "localhost:"+port)
	assertInitialized(t, "same-origin localhost alias", status, body)
}

// TestDOGFOOD045_ConfiguredAdvertisedOriginAccepted pins the wired-origin
// arm: an Origin matching a configured daemon origin (--public-url style
// advertisement) is accepted even when the request arrives on a different
// Host (proxy deployments).
func TestDOGFOOD045_ConfiguredAdvertisedOriginAccepted(t *testing.T) {
	m := newMCPTestServer(t)
	m.server.SetAllowedOrigins([]string{"https://mcp.example.com"})
	status, body := mcpPost(t, m.ts.URL, "https://mcp.example.com", "mcp.example.com")
	assertInitialized(t, "configured advertised origin", status, body)

	// Default port is dropped on both sides: https://mcp.example.com:443
	// must equal https://mcp.example.com.
	status, body = mcpPost(t, m.ts.URL, "https://mcp.example.com:443", "mcp.example.com")
	assertInitialized(t, "configured origin with explicit default port", status, body)
}

// TestDOGFOOD045_GetForeignOriginRefused pins transport-level coverage for
// the non-POST verb: a foreign-origin GET must be refused by the guard (403)
// BEFORE the DOGFOOD-046 method gate can answer 405.
func TestDOGFOOD045_GetForeignOriginRefused(t *testing.T) {
	m := newMCPTestServer(t)
	req, err := http.NewRequest(http.MethodGet, m.ts.URL+"/mcp", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Origin", "https://evil.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	assertRefused(t, "GET with foreign origin", resp.StatusCode, string(raw))
}

// TestDOGFOOD045_HandlerStillServesUnderGuard is a wiring sanity check: the
// guard wraps the mux, and an accepted request still reaches the mux's
// route (not a stub). Proven via tools/list, which the mux-served handler
// answers with the full tool registry.
func TestDOGFOOD045_HandlerStillServesUnderGuard(t *testing.T) {
	m := newMCPTestServer(t)
	req, err := http.NewRequest(http.MethodPost, m.ts.URL+"/mcp",
		strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", m.ts.URL) // same-origin
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%q)", resp.StatusCode, string(raw))
	}
	if !strings.Contains(string(raw), `"fleet_status"`) {
		t.Errorf("tools/list through the guard lost the tool registry (body=%q)", string(raw))
	}
}

// TestDOGFOOD045_DaemonOrigins unit-tests the derivation main.go wires into
// SetAllowedOrigins: bind-address expansion (loopback aliases for wildcard
// binds), scheme propagation, public-URL path stripping, default-port drops.
func TestDOGFOOD045_DaemonOrigins(t *testing.T) {
	cases := []struct {
		label     string
		scheme    string
		listen    string
		publicURL string
		want      []string
	}{
		{
			label:  "specific loopback bind",
			scheme: "http", listen: "127.0.0.1:9931",
			want: []string{"http://127.0.0.1:9931"},
		},
		{
			label:  "wildcard bind expands to loopback aliases",
			scheme: "http", listen: ":9931",
			want: []string{"http://127.0.0.1:9931", "http://localhost:9931", "http://[::1]:9931"},
		},
		{
			label:  "IPv4 wildcard bind expands to loopback aliases",
			scheme: "http", listen: "0.0.0.0:9090",
			want: []string{"http://127.0.0.1:9090", "http://localhost:9090", "http://[::1]:9090"},
		},
		{
			label:  "https scheme propagates to aliases",
			scheme: "https", listen: ":8443",
			want: []string{"https://127.0.0.1:8443", "https://localhost:8443", "https://[::1]:8443"},
		},
		{
			label:  "public URL is stripped to scheme://host:port",
			scheme: "http", listen: "127.0.0.1:9090", publicURL: "https://mcp.example.com/scheduler/",
			want: []string{"http://127.0.0.1:9090", "https://mcp.example.com"},
		},
		{
			label:  "http default port 80 is dropped",
			scheme: "http", listen: ":80",
			want: []string{"http://127.0.0.1", "http://localhost", "http://[::1]"},
		},
		{
			label:  "https default port 443 is dropped",
			scheme: "https", listen: "127.0.0.1:443",
			want: []string{"https://127.0.0.1"},
		},
	}
	for _, tc := range cases {
		got := mcp.DaemonOrigins(tc.scheme, tc.listen, tc.publicURL)
		if len(got) != len(tc.want) {
			t.Errorf("%s: DaemonOrigins = %v, want %v", tc.label, got, tc.want)
			continue
		}
		set := map[string]bool{}
		for _, g := range got {
			set[g] = true
		}
		for _, w := range tc.want {
			if !set[w] {
				t.Errorf("%s: DaemonOrigins = %v, missing %v", tc.label, got, w)
			}
		}
	}
}

// TestDOGFOOD045_UnconfiguredServerStillGuards proves the fail-safe default:
// with no SetAllowedOrigins call at all, foreign origins are still refused
// (the guard never fails open), while the loopback arm keeps tests and
// direct deployments alive.
func TestDOGFOOD045_UnconfiguredServerStillGuards(t *testing.T) {
	srv := mcp.NewServer(nil, nil) // nothing wired: no origins, no auth
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	status, body := mcpPost(t, ts.URL, "https://evil.example", "")
	assertRefused(t, "unconfigured server, foreign origin", status, body)

	status, body = mcpPost(t, ts.URL, ts.URL, "")
	assertInitialized(t, "unconfigured server, same-origin loopback", status, body)
}
