package scheduler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/coding-hermes/scheduler/internal/clock"
)

const (
	memoryFabricDefaultURL = "http://127.0.0.1:3000"
	memoryFabricTimeout    = 5 * time.Second
)

var memoryFabricSessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@#+=,-]{0,199}$`)

// memoryFabricBindingRow is confined to the fabric_binding columns accepted by
// DuckBrain's row-upsert API. The identity and activity fields are required:
// DuckBrain's reader serves grade=unknown/integrity=inconsistent whenever
// chat_id, thread_id, last_receipt_turn or last_activity_at is unusable.
type memoryFabricBindingRow struct {
	SessionID       string  `json:"session_id"`
	Profile         string  `json:"profile"`
	Platform        string  `json:"platform"`
	ChatID          string  `json:"chat_id"`
	ThreadID        string  `json:"thread_id"`
	Project         string  `json:"project"`
	TaskID          *string `json:"task_id"`
	Mode            string  `json:"mode"`
	Grade           string  `json:"grade"`
	LastReceiptTurn string  `json:"last_receipt_turn"`
	LastActivityAt  string  `json:"last_activity_at"`
}

// MemoryFabricTags returns the literal born-tag set for a scheduler lane.
func MemoryFabricTags(project string) string {
	return "project=" + project + ",mode=lane,grade=declared"
}

// WriteLaneBinding declares a lane's fabric binding before its session starts.
// It tries the forward-compatible fabric write verb first, then falls back once
// to DuckBrain's key-addressed row upsert only for ROUTE_NOT_FOUND. Every error
// path fails closed to an untagged session and never fails the lane spawn.
func WriteLaneBinding(ctx context.Context, project, tickID string) bool {
	// SCHED-TAG-001 hermeticity (belt and braces over the TestMain token
	// clear): a test binary — including hook-guard and child re-exec contexts
	// the package guard cannot reach — must never write live fabric state
	// unless the run explicitly opts in.
	if testing.Testing() && os.Getenv("SCHEDTAG_ALLOW_LIVE_FABRIC") != "1" {
		log.Printf("FABRIC-BINDING: decision=skip reason=test_binary project=%q tick=%q", project, tickID)
		return false
	}
	token := os.Getenv("DUCKBRAIN_FABRIC_BINDING_TOKEN")
	if token == "" {
		log.Printf("FABRIC-BINDING: decision=skip reason=missing_token project=%q tick=%q", project, tickID)
		return false
	}
	if !memoryFabricSessionIDPattern.MatchString(tickID) {
		log.Printf("FABRIC-BINDING: decision=skip reason=invalid_session_id project=%q tick=%q", project, tickID)
		return false
	}

	payload, err := json.Marshal(memoryFabricBindingRow{
		SessionID:       tickID,
		Profile:         "coding",
		Platform:        "scheduler",
		ChatID:          "api_server",
		ThreadID:        tickID,
		Project:         project,
		TaskID:          nil,
		Mode:            "lane",
		Grade:           "declared",
		LastReceiptTurn: "0",
		LastActivityAt:  clock.Real().Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		log.Printf("FABRIC-BINDING: decision=skip reason=encode project=%q tick=%q error=%v", project, tickID, err)
		return false
	}

	ctx, cancel := context.WithTimeout(ctx, memoryFabricTimeout)
	defer cancel()
	client := &http.Client{
		Timeout: memoryFabricTimeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	baseURL := memoryFabricBaseURL()

	postStatus, postBody, err := memoryFabricRequest(ctx, client, http.MethodPost,
		baseURL+"/api/fabric/v1/binding", token, payload, true)
	if err != nil {
		log.Printf("FABRIC-BINDING: decision=skip reason=post_transport project=%q tick=%q error=%v", project, tickID, err)
		return false
	}
	if postStatus >= 200 && postStatus < 300 {
		log.Printf("FABRIC-BINDING: decision=success transport=post status=%d project=%q tick=%q", postStatus, project, tickID)
		return true
	}
	if postStatus != http.StatusNotFound {
		log.Printf("FABRIC-BINDING: decision=skip reason=post_status status=%d project=%q tick=%q", postStatus, project, tickID)
		return false
	}
	var routeError struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(postBody, &routeError); err != nil || routeError.Code != "ROUTE_NOT_FOUND" {
		log.Printf("FABRIC-BINDING: decision=skip reason=post_404_other project=%q tick=%q", project, tickID)
		return false
	}

	log.Printf("FABRIC-BINDING: decision=fallback transport=put project=%q tick=%q", project, tickID)
	putURL := baseURL + "/api/ns/fabric/tables/fabric_binding/" + url.PathEscape(tickID)
	putStatus, _, err := memoryFabricRequest(ctx, client, http.MethodPut, putURL, token, payload, false)
	if err != nil {
		log.Printf("FABRIC-BINDING: decision=skip reason=put_transport project=%q tick=%q error=%v", project, tickID, err)
		return false
	}
	if putStatus >= 200 && putStatus < 300 {
		log.Printf("FABRIC-BINDING: decision=success transport=put status=%d project=%q tick=%q", putStatus, project, tickID)
		return true
	}
	log.Printf("FABRIC-BINDING: decision=skip reason=put_status status=%d project=%q tick=%q", putStatus, project, tickID)
	return false
}

func memoryFabricBaseURL() string {
	baseURL := os.Getenv("DUCKBRAIN_FABRIC_URL")
	if baseURL == "" {
		baseURL = memoryFabricDefaultURL
	}
	return strings.TrimRight(baseURL, "/")
}

func memoryFabricRequest(ctx context.Context, client *http.Client, method, requestURL, token string, payload []byte, fabricVersion bool) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, requestURL, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", token)
	if fabricVersion {
		req.Header.Set("X-Fabric-Version", "1")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, fmt.Errorf("read response: %w", err)
	}
	return resp.StatusCode, body, nil
}
