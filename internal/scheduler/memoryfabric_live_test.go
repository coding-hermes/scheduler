//go:build live

package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"testing"
	"time"
)

func TestWriteLaneBindingLive(t *testing.T) {
	// SCHED-TAG-001: TestMain clears the token for hermeticity unless the run
	// explicitly opts in with SCHEDTAG_ALLOW_LIVE_FABRIC=1; restore it here so
	// WriteLaneBinding (which reads the env directly) sees the real credential.
	if os.Getenv("SCHEDTAG_ALLOW_LIVE_FABRIC") != "1" {
		t.Skip("SCHEDTAG_ALLOW_LIVE_FABRIC=1 required for the live fabric binding probe (hermetic default)")
	}
	token := liveFabricToken
	if token == "" {
		token = os.Getenv("DUCKBRAIN_FABRIC_BINDING_TOKEN")
	}
	if token == "" {
		t.Skip("DUCKBRAIN_FABRIC_BINDING_TOKEN is empty; live fabric binding probe skipped")
	}
	t.Setenv("DUCKBRAIN_FABRIC_BINDING_TOKEN", token)
	probeID := fmt.Sprintf("sched-tag-live-probe-%d", time.Now().Unix())
	defer func() {
		// Self-clean: the probe row is AC evidence only for the duration of
		// this test; the durable proof lives in the tick report output.
		delCtx, delCancel := context.WithTimeout(context.Background(), memoryFabricTimeout)
		defer delCancel()
		client := &http.Client{Timeout: memoryFabricTimeout}
		delURL := memoryFabricBaseURL() + "/api/ns/fabric/tables/fabric_binding/" + url.PathEscape(probeID)
		_, _, _ = memoryFabricRequest(delCtx, client, http.MethodDelete, delURL, token, nil, false)
	}()
	if ok := WriteLaneBinding(context.Background(), "sched-tag-live-probe", probeID); !ok {
		t.Fatal("WriteLaneBinding did not receive a 2xx response from either binding write verb")
	}

	ctx, cancel := context.WithTimeout(context.Background(), memoryFabricTimeout)
	defer cancel()
	client := &http.Client{Timeout: memoryFabricTimeout}
	requestURL := memoryFabricBaseURL() + "/api/fabric/v1/binding?session_id=" + url.QueryEscape(probeID)
	status, body, err := memoryFabricRequest(ctx, client, http.MethodGet, requestURL, token, nil, true)
	if err != nil {
		t.Fatalf("read probe binding: %v", err)
	}
	if status < 200 || status >= 300 {
		t.Fatalf("read probe binding returned HTTP %d: %s", status, body)
	}
	var row struct {
		SessionID string   `json:"session_id"`
		Grade     string   `json:"grade"`
		Integrity string   `json:"integrity"`
		Issues    []string `json:"issues"`
	}
	if err := json.Unmarshal(body, &row); err != nil {
		t.Fatalf("decode probe binding: %v; body: %s", err, body)
	}
	if row.SessionID != probeID {
		t.Fatalf("probe binding session_id = %q, want %q", row.SessionID, probeID)
	}
	if row.Grade != "declared" {
		t.Fatalf("probe binding grade = %q, want declared; integrity=%q issues=%v", row.Grade, row.Integrity, row.Issues)
	}
	if row.Integrity != "ok" {
		t.Fatalf("probe binding integrity = %q, want ok; grade=%q issues=%v", row.Integrity, row.Grade, row.Issues)
	}
}
