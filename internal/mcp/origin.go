package mcp

// DOGFOOD-045 — Origin validation for the MCP streamable-HTTP transport.
//
// The daemon serves /mcp with no Origin check, so a page on an attacker's
// origin that DNS-rebinds its hostname to the daemon's address can drive
// every MCP read tool from the victim's browser: the browser applies the
// same-origin policy against the (now rebound) page origin and happily
// delivers the responses. Cross-site requests from a NON-rebound page are
// refused by the browser itself, and CORS headers are irrelevant here —
// DNS rebinding makes the request same-origin by construction, so no
// response-header policy can stop it. The only server-side control that
// addresses the attack is validating the Origin header the browser reports.
//
// Accepted requests:
//   - any request with NO Origin header (SDKs, curl, the Hermes plugin —
//     non-browser clients never send one, so the guard must not see it);
//   - Origin matching one of the daemon's own origins wired from main.go
//     (configured bind address and --public-url advertisement);
//   - Origin matching the request's own host when that host is a loopback
//     name (127.0.0.1, localhost, ::1) or an IP literal. These are safe
//     without configuration because a rebinding attacker controls a DNS
//     NAME: the browser keeps the attacker's name as the page origin, so a
//     rebound request can never present a loopback name or the daemon's IP
//     literal as its Origin host.
//
// Everything else — an attacker's DNS name above all — is refused with 403
// at the transport layer: no JSON-RPC envelope, no tool payload. A JSON-RPC
// error served with HTTP 200 would read to the attacker's script as a
// successful (if odd) reply, the same trap the 405 transport refusal
// (DOGFOOD-046) already avoids.

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// crossOriginRefusal is the stable marker the 403 body leads with, so an
// operator reading a daemon log or a client reading a body can name the
// guard without parsing the rest of the sentence.
const crossOriginRefusal = "MCP transport refused: cross-origin request (DNS rebinding guard, DOGFOOD-045)"

// SetAllowedOrigins installs the daemon's own origins (scheme://host[:port],
// one per entry, order-insensitive). Called once from main.go with the
// configured bind/advertised origins via DaemonOrigins. An empty or missing
// call is safe: the loopback/IP-literal arm keeps direct deployments working.
func (s *Server) SetAllowedOrigins(origins []string) {
	set := make(map[string]bool, len(origins))
	for _, o := range origins {
		if o = strings.TrimSpace(o); o != "" {
			set[strings.ToLower(o)] = true
		}
	}
	s.allowedOrigins = set
}

// originAllowed reports whether the request may enter the MCP transport.
// See the package-level DOGFOOD-045 comment for the accepted classes.
func (s *Server) originAllowed(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		// Non-browser clients (Python/TS MCP SDKs, curl, the Hermes
		// plugin, federation probes) send no Origin header. Blocking
		// them would break every headless integration; a browser never
		// omits Origin on a cross-site request, so absent ≠ attacker.
		return true
	}

	// Malformed origins ("null" from sandboxed frames, credentials-bearing
	// strings, junk) are not browser same-origin traffic: refuse.
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	want := normalizeOrigin(u.Scheme, u.Host)

	// 1. The daemon's own origins, wired from the configured bind address
	//    and the advertised public URL. This is the arm that catches the
	//    rebound request outright: its Origin host is the attacker's DNS
	//    name, which is never a configured daemon origin.
	if s.allowedOrigins[want] {
		return true
	}

	// 2. The request's own host, but ONLY when that host cannot belong to
	//    an attacker: loopback names and IP literals. Comparing against
	//    the raw Host header unconditionally would re-open the attack —
	//    a rebound browser sends Host: attacker.example and matching
	//    Origin, so a naive same-host comparison accepts the very
	//    request the guard exists to refuse.
	host, _, _ := splitHostPort(r.Host)
	if host == "" {
		return false
	}
	if isLoopbackHost(host) || isIPLiteral(host) {
		return want == normalizeOrigin(requestScheme(r), r.Host)
	}
	return false
}

// requestScheme derives the scheme the client itself used. Direct TLS is
// authoritative; behind a TLS-terminating proxy the forwarded proto is the
// only signal (browsers cannot set X-Forwarded-Proto — it is a forbidden
// header name — so an attacker page cannot fake a scheme match with it).
func requestScheme(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}
	if p := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))); p != "" {
		return p
	}
	return "http"
}

// refuseCrossOrigin writes the transport-level 403: a plain-text body that
// names the refusal, no JSON-RPC envelope, no tool payload.
func refuseCrossOrigin(w http.ResponseWriter, origin string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusForbidden)
	_, _ = fmt.Fprintf(w, "%s: Origin %q is not this server's origin; non-browser clients (no Origin header) are unaffected.\n",
		crossOriginRefusal, origin)
}

// DaemonOrigins derives the daemon's own browser-reachable origins from the
// configured scheme, listen address and public URL — the list main.go wires
// into SetAllowedOrigins. A wildcard bind (":port", "0.0.0.0:port", "[::]:port")
// names no single origin, so it expands to the loopback aliases only: those
// are the origins a same-origin dashboard page presents for the default
// deployment. publicURL (--public-url) contributes its own scheme://host[:port]
// with any path stripped. Origin strings are canonicalized by normalizeOrigin.
func DaemonOrigins(scheme, listen, publicURL string) []string {
	var out []string
	add := func(hostport string) {
		if hp := strings.TrimSpace(hostport); hp != "" {
			out = append(out, normalizeOrigin(scheme, hp))
		}
	}
	if host, port, hasPort := splitHostPort(listen); hasPort {
		switch host {
		case "", "0.0.0.0", "::":
			for _, lh := range []string{"127.0.0.1", "localhost", "::1"} {
				add(joinHostPort(lh, port))
			}
		default:
			add(listen)
		}
	} else if l := strings.TrimSpace(listen); l != "" {
		add(l)
	}
	if publicURL != "" {
		if u, err := url.Parse(strings.TrimSpace(publicURL)); err == nil && u.Host != "" {
			ps := strings.ToLower(u.Scheme)
			if ps != "http" && ps != "https" {
				ps = scheme // non-transport scheme in the URL: fall back to the daemon scheme
			}
			out = append(out, normalizeOrigin(ps, u.Host))
		}
	}
	return out
}

// splitHostPort splits "host:port" / "[v6]:port", returning hasPort=false for
// a bare host. IPv6 hosts come back UNBRACKETED ("::1").
func splitHostPort(hostport string) (host string, port string, hasPort bool) {
	h, p, err := net.SplitHostPort(strings.TrimSpace(hostport))
	if err != nil {
		host = strings.Trim(strings.TrimSpace(hostport), "[]")
		return host, "", false
	}
	return strings.ToLower(h), p, true
}

// joinHostPort reassembles host[:port], bracketing IPv6. An empty port
// yields the bare (bracketed) host with no dangling colon.
func joinHostPort(host, port string) string {
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port == "" {
		return host
	}
	return host + ":" + port
}

// isLoopbackHost reports whether host is a loopback NAME or address.
func isLoopbackHost(host string) bool {
	switch host {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}

// isIPLiteral reports whether host is an IP address literal (v4 or v6).
func isIPLiteral(host string) bool {
	return net.ParseIP(host) != nil
}

// normalizeOrigin canonicalizes scheme://host[:port] so comparisons are
// byte-stable: lowercase host, IPv6 kept bracketed, default ports dropped.
func normalizeOrigin(scheme, hostport string) string {
	host, port, hasPort := splitHostPort(hostport)
	sc := strings.ToLower(scheme)
	if !hasPort || (sc == "http" && port == "80") || (sc == "https" && port == "443") {
		return sc + "://" + joinHostPort(host, "")
	}
	return sc + "://" + joinHostPort(host, port)
}
