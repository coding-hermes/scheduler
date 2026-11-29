package scheduler

// DOGFOOD-036: the gateway's non-2xx bodies on this fleet carry `error` as a
// plain JSON string ({"error": "<text>", "failure_reason": "<why>",
// "_router": {...}}), which the object envelope in authErrorDetail could not
// decode — so every failed tick row stored the RAW body (~4.16KB, dominated
// by the router-internal _router blob) and GET /api/v1/ticks spent ~79% of
// its payload on duplicated diagnostics. These tests pin the extraction
// order: object envelope first (unchanged legacy behavior), then the string
// shape with failure_reason, then a ≤256-char raw fallback for non-JSON
// bodies — plus the full non-2xx HTTP path, where the body must be READ in
// full (the legacy 4096-byte cap truncated the JSON) but STORED small.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// liveDrainErrorBody builds the live 9router 503 shape (DOGFOOD-036): the
// error string embeds its own type prefix, failure_reason names the routing
// verdict, and _router is the router-internal diagnostic object that used to
// flood the ticks table.
func liveDrainErrorBody() []byte {
	router := map[string]any{
		"chain":   []map[string]string{{"provider": "xkiro", "model": "openai/gpt-6.1-terra"}},
		"attempt": 1,
		"note":    strings.Repeat("router-internal diagnostic padding ", 128),
	}
	b, err := json.Marshal(map[string]any{
		"error":          "invalid_request_error: Gateway is draining existing work; retry shortly.",
		"failure_reason": "unservable-rating",
		"_router":        router,
	})
	if err != nil {
		panic(err)
	}
	return b
}

func TestGatewayAuthErrorDetail_StringErrorEnvelope(t *testing.T) {
	liveBody := liveDrainErrorBody()
	if len(liveBody) <= 4096 {
		t.Fatalf("premise: live-shaped body must exceed the legacy 4096-byte read cap (got %d bytes)", len(liveBody))
	}

	cases := []struct {
		name        string
		body        []byte
		want        string   // exact render (skipped when empty)
		wantEmpty   bool     // assert the render is exactly ""
		wantContain []string // substrings that MUST appear
		wantAbsent  []string // substrings that MUST NOT appear
		maxLen      int      // hard length cap (0 = unbounded)
	}{
		{
			name: "object envelope (legacy) unchanged",
			body: []byte(`{"error": {"type": "auth_error", "message": "Invalid gateway API key"}}`),
			want: "auth_error: Invalid gateway API key",
		},
		{
			name: "object envelope message-only unchanged",
			body: []byte(`{"error": {"message": "Invalid gateway API key"}}`),
			want: "Invalid gateway API key",
		},
		{
			name: "live 503 shape: string error + failure_reason + _router",
			body: liveBody,
			wantContain: []string{
				"invalid_request_error: Gateway is draining existing work; retry shortly.",
				"failure_reason: unservable-rating",
				"unservable-rating",
			},
			wantAbsent: []string{"_router", "router-internal diagnostic padding"},
			maxLen:     maxRawErrorDetail + len("failure_reason: unservable-rating") + len("invalid_request_error: Gateway is draining existing work; retry shortly."),
		},
		{
			name:       "string error without failure_reason",
			body:       []byte(`{"error": "invalid_request_error: Gateway is draining existing work; retry shortly."}`),
			want:       "invalid_request_error: Gateway is draining existing work; retry shortly.",
			wantAbsent: []string{"failure_reason"},
		},
		{
			name:        "non-JSON body: raw fallback capped at maxRawErrorDetail",
			body:        []byte(strings.Repeat("upstream connect error ", 60)),
			wantContain: []string{"upstream connect error"},
			maxLen:      maxRawErrorDetail,
		},
		{
			name:      "empty body stays empty",
			body:      []byte{},
			wantEmpty: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := authErrorDetail(tc.body)
			if tc.wantEmpty {
				if got != "" {
					t.Fatalf("authErrorDetail() = %q, want empty", got)
				}
				return
			}
			if tc.want != "" && got != tc.want {
				t.Fatalf("authErrorDetail() = %q, want %q", got, tc.want)
			}
			if tc.maxLen > 0 && len(got) > tc.maxLen {
				t.Fatalf("authErrorDetail() length %d exceeds cap %d: %q", len(got), tc.maxLen, got)
			}
			for _, s := range tc.wantContain {
				if !strings.Contains(got, s) {
					t.Errorf("authErrorDetail() = %q, want it to contain %q", got, s)
				}
			}
			for _, s := range tc.wantAbsent {
				if strings.Contains(got, s) {
					t.Errorf("authErrorDetail() = %q, want it to NOT contain %q", got, s)
				}
			}
		})
	}
}

// The raw fallback must be HARD-capped, not just "usually short": a multi-KB
// non-JSON body lands at exactly maxRawErrorDetail bytes.
func TestGatewayAuthErrorDetail_RawFallbackCappedAt256(t *testing.T) {
	body := []byte(strings.Repeat("gateway exploded ", 300)) // 5100 bytes, no JSON
	got := authErrorDetail(body)
	if len(got) != maxRawErrorDetail {
		t.Fatalf("raw fallback length = %d, want exactly %d", len(got), maxRawErrorDetail)
	}
	if !strings.HasPrefix(got, "gateway exploded ") {
		t.Fatalf("raw fallback = %q, want the body prefix", got)
	}
}

// TestGatewayClient_SendResponse_StringError503_Structured pins the full
// non-2xx path on the live body shape: the ~4KB+ body must be read in full
// (the legacy 4096-byte read cap truncated the JSON and would have forced the
// raw fallback even with the string shape supported), the stored error must
// carry the gateway's own error string plus the failure_reason suffix, the
// _router blob must be dropped, and isRouterRefusal must still classify the
// tick from the rendered text (the refusal verdict rides failure_reason).
func TestGatewayClient_SendResponse_StringError503_Structured(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write(liveDrainErrorBody())
	}))
	defer srv.Close()

	client := NewGatewayClient(srv.URL, "test-key", 5*time.Second)
	resp, err := client.SendResponse(context.Background(), "prompt", "model", "", "")
	if err == nil {
		t.Fatal("SendResponse on 503 must fail")
	}
	if resp != nil {
		t.Errorf("SendResponse(503) returned non-nil response %+v", resp)
	}

	var gse *GatewayStatusError
	if !errors.As(err, &gse) {
		t.Fatalf("err = %v (%T), want *GatewayStatusError", err, err)
	}
	if gse.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("StatusCode = %d, want 503", gse.StatusCode)
	}
	msg := gse.Error()
	for _, want := range []string{
		"gateway POST: HTTP 503:",
		"invalid_request_error: Gateway is draining existing work; retry shortly.",
		"failure_reason: unservable-rating",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("Error() = %q, want it to contain %q", msg, want)
		}
	}
	if strings.Contains(msg, "_router") {
		t.Errorf("Error() = %q, want the _router blob dropped", msg)
	}
	if len(msg) > 4096 {
		t.Errorf("Error() is %d bytes — the raw-body flood this row bans", len(msg))
	}
	if !isRouterRefusal(err) {
		t.Errorf("isRouterRefusal = false — the failure_reason suffix must keep refusals classifiable from the rendered text")
	}
}
