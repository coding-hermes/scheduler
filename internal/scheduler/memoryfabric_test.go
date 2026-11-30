package scheduler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMemoryFabricTags(t *testing.T) {
	const project = "coding-hermes-scheduler"
	const want = "project=coding-hermes-scheduler,mode=lane,grade=declared"
	if got := MemoryFabricTags(project); got != want {
		t.Fatalf("MemoryFabricTags(%q) = %q, want %q", project, got, want)
	}
}

func TestWriteLaneBindingPost(t *testing.T) {
	// SCHED-TAG-001: opt this arm into the writer under test (httptest only —
	// never the live URL).
	t.Setenv("SCHEDTAG_ALLOW_LIVE_FABRIC", "1")
	const (
		project = "post-lane"
		tickID  = "post-lane-2026-11-30-01-02-03"
		token   = "post-test-token"
	)
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/api/fabric/v1/binding" {
			t.Errorf("request = %s %s, want POST /api/fabric/v1/binding", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("X-Fabric-Version"); got != "1" {
			t.Errorf("X-Fabric-Version = %q, want 1", got)
		}
		if got := r.Header.Get("x-api-key"); got != token {
			t.Errorf("x-api-key = %q, want %q", got, token)
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", got)
		}
		assertMemoryFabricBindingBody(t, r, project, tickID)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	setMemoryFabricTestConfig(t, srv.URL, token)

	if ok := WriteLaneBinding(context.Background(), project, tickID); !ok {
		t.Fatal("WriteLaneBinding returned false after a 200 POST, want true")
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("request count = %d, want exactly one successful POST", got)
	}
}

func TestWriteLaneBindingRouteMissingFallsBackToRowUpsert(t *testing.T) {
	// SCHED-TAG-001: opt this arm into the writer under test (httptest only —
	// never the live URL).
	t.Setenv("SCHEDTAG_ALLOW_LIVE_FABRIC", "1")
	const (
		project = "fallback-lane"
		tickID  = "fallback-lane-2026-11-30-04-05-06"
		token   = "fallback-test-token"
	)
	var mu sync.Mutex
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		mu.Unlock()
		if got := r.Header.Get("x-api-key"); got != token {
			t.Errorf("x-api-key = %q, want %q", got, token)
		}
		assertMemoryFabricBindingBody(t, r, project, tickID)
		switch r.Method {
		case http.MethodPost:
			if r.URL.Path != "/api/fabric/v1/binding" {
				t.Errorf("POST path = %q, want /api/fabric/v1/binding", r.URL.Path)
			}
			if got := r.Header.Get("X-Fabric-Version"); got != "1" {
				t.Errorf("POST X-Fabric-Version = %q, want 1", got)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"route not found","code":"ROUTE_NOT_FOUND"}`)
		case http.MethodPut:
			wantPath := "/api/ns/fabric/tables/fabric_binding/" + tickID
			if r.URL.Path != wantPath {
				t.Errorf("PUT path = %q, want %q", r.URL.Path, wantPath)
			}
			w.WriteHeader(http.StatusCreated)
		default:
			t.Errorf("unexpected method %s", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()
	setMemoryFabricTestConfig(t, srv.URL, token)

	if ok := WriteLaneBinding(context.Background(), project, tickID); !ok {
		t.Fatal("WriteLaneBinding returned false after a 201 fallback PUT, want true")
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{
		"POST /api/fabric/v1/binding",
		"PUT /api/ns/fabric/tables/fabric_binding/" + tickID,
	}
	if !reflect.DeepEqual(requests, want) {
		t.Fatalf("request sequence = %v, want %v", requests, want)
	}
}

func TestWriteLaneBindingSkipsWithoutHTTP(t *testing.T) {
	// SCHED-TAG-001: opt this arm into the writer under test (httptest only —
	// never the live URL).
	t.Setenv("SCHEDTAG_ALLOW_LIVE_FABRIC", "1")
	for _, tc := range []struct {
		name   string
		token  string
		tickID string
	}{
		{name: "missing token", token: "", tickID: "valid-tick"},
		{name: "session id pattern mismatch", token: "test-token", tickID: "bad/tick"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				t.Errorf("unexpected HTTP request: %s %s", r.Method, r.URL.String())
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer srv.Close()
			setMemoryFabricTestConfig(t, srv.URL, tc.token)

			if ok := WriteLaneBinding(context.Background(), "no-http-lane", tc.tickID); ok {
				t.Fatal("WriteLaneBinding returned true, want fail-closed false")
			}
			if got := requests.Load(); got != 0 {
				t.Fatalf("HTTP request count = %d, want zero", got)
			}
		})
	}
}

func TestWriteLaneBindingHTTPFailuresFailClosed(t *testing.T) {
	// SCHED-TAG-001: opt this arm into the writer under test (httptest only —
	// never the live URL).
	t.Setenv("SCHEDTAG_ALLOW_LIVE_FABRIC", "1")
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusInternalServerError} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(status)
			}))
			defer srv.Close()
			setMemoryFabricTestConfig(t, srv.URL, "rejected-test-token")

			if ok := WriteLaneBinding(context.Background(), "failure-lane", "failure-lane-tick"); ok {
				t.Fatalf("WriteLaneBinding returned true after HTTP %d, want false", status)
			}
			if got := requests.Load(); got != 1 {
				t.Fatalf("request count = %d, want one rejected POST and no fallback", got)
			}
		})
	}
}

func TestWriteLaneBindingOther404DoesNotFallBack(t *testing.T) {
	// SCHED-TAG-001: opt this arm into the writer under test (httptest only —
	// never the live URL).
	t.Setenv("SCHEDTAG_ALLOW_LIVE_FABRIC", "1")
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":"row not found","code":"ROW_NOT_FOUND"}`)
	}))
	defer srv.Close()
	setMemoryFabricTestConfig(t, srv.URL, "test-token")

	if ok := WriteLaneBinding(context.Background(), "other-404-lane", "other-404-tick"); ok {
		t.Fatal("WriteLaneBinding returned true for a non-route 404, want false")
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("request count = %d, want one POST and no fallback PUT", got)
	}
}

func TestWriteLaneBindingSlowServerTimesOut(t *testing.T) {
	// SCHED-TAG-001: opt this arm into the writer under test (httptest only —
	// never the live URL).
	t.Setenv("SCHEDTAG_ALLOW_LIVE_FABRIC", "1")
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release)
	setMemoryFabricTestConfig(t, srv.URL, "timeout-test-token")

	started := time.Now()
	if ok := WriteLaneBinding(context.Background(), "slow-lane", "slow-lane-tick"); ok {
		t.Fatal("WriteLaneBinding returned true for a timed-out server, want false")
	}
	elapsed := time.Since(started)
	if elapsed < memoryFabricTimeout-500*time.Millisecond {
		t.Fatalf("binding returned after %s, before the %s timeout", elapsed, memoryFabricTimeout)
	}
	if elapsed > memoryFabricTimeout+3*time.Second {
		t.Fatalf("binding took %s, beyond the bounded timeout allowance", elapsed)
	}
}

func TestSpawnCommandLaneMemoryFabricEnv(t *testing.T) {
	// SCHED-TAG-001: opt this arm into the writer under test (httptest only —
	// never the live URL).
	t.Setenv("SCHEDTAG_ALLOW_LIVE_FABRIC", "1")
	for _, tc := range []struct {
		name        string
		withBinding bool
	}{
		{name: "binding success injects tags", withBinding: true},
		{name: "missing token leaves tags absent", withBinding: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			unsetMemoryFabricEnvForTest(t)
			project := "env-lane-bound"
			if !tc.withBinding {
				project = "env-lane-unbound"
			}
			if tc.withBinding {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodPost || r.URL.Path != "/api/fabric/v1/binding" {
						t.Errorf("binding request = %s %s, want POST /api/fabric/v1/binding", r.Method, r.URL.Path)
					}
					w.WriteHeader(http.StatusOK)
				}))
				defer srv.Close()
				setMemoryFabricTestConfig(t, srv.URL, "env-test-token")
			} else {
				setMemoryFabricTestConfig(t, "http://127.0.0.1:1", "")
			}

			db := newTestDB(t)
			mustCreateProjectINFRA012(t, db, project)
			spawner := NewSpawner(db, 1)
			spawner.SetNoExecFallback(false)
			tick, err := spawner.Spawn(PackedProject{
				Name:    project,
				Workdir: t.TempDir(),
				Command: "env",
			}, project+"-2026-11-30-07-08-09")
			if err != nil {
				t.Fatalf("Spawn: %v", err)
			}
			if outcome := tick.Wait(); outcome.Status != TickCompleted {
				t.Fatalf("tick outcome = %s, want %s", outcome.Status, TickCompleted)
			}
			value, present := memoryFabricEnvValue(tick.Output.String())
			if present != tc.withBinding {
				t.Fatalf("MEMORY_FABRIC_TAGS present = %v, want %v; child output:\n%s", present, tc.withBinding, tick.Output.String())
			}
			if tc.withBinding && value != MemoryFabricTags(project) {
				t.Fatalf("MEMORY_FABRIC_TAGS = %q, want %q", value, MemoryFabricTags(project))
			}
		})
	}
}

func setMemoryFabricTestConfig(t *testing.T, baseURL, token string) {
	t.Helper()
	t.Setenv("DUCKBRAIN_FABRIC_URL", baseURL)
	t.Setenv("DUCKBRAIN_FABRIC_BINDING_TOKEN", token)
}

func assertMemoryFabricBindingBody(t *testing.T, r *http.Request, project, tickID string) {
	t.Helper()
	var got map[string]any
	if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
		t.Errorf("decode binding body: %v", err)
		return
	}
	activity, ok := got["last_activity_at"].(string)
	if !ok {
		t.Errorf("last_activity_at = %#v, want RFC3339 UTC string", got["last_activity_at"])
		return
	}
	parsed, err := time.Parse(time.RFC3339, activity)
	if err != nil {
		t.Errorf("last_activity_at = %q is not an RFC3339 instant: %v", activity, err)
		return
	}
	if !strings.HasSuffix(activity, "Z") || parsed.UTC().Format(time.RFC3339) != activity {
		t.Errorf("last_activity_at = %q, want a canonical UTC RFC3339 instant", activity)
	}
	want := map[string]any{
		"session_id":        tickID,
		"profile":           "coding",
		"platform":          "scheduler",
		"chat_id":           "api_server",
		"thread_id":         tickID,
		"project":           project,
		"task_id":           nil,
		"mode":              "lane",
		"grade":             "declared",
		"last_receipt_turn": "0",
		"last_activity_at":  activity,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("binding body = %#v, want exact declared key set and values %#v", got, want)
	}
}

func memoryFabricEnvValue(output string) (string, bool) {
	const prefix = "MEMORY_FABRIC_TAGS="
	for line := range strings.Lines(output) {
		line = strings.TrimSuffix(line, "\n")
		if strings.HasPrefix(line, prefix) {
			return strings.TrimPrefix(line, prefix), true
		}
	}
	return "", false
}

func unsetMemoryFabricEnvForTest(t *testing.T) {
	t.Helper()
	old, present := os.LookupEnv("MEMORY_FABRIC_TAGS")
	if err := os.Unsetenv("MEMORY_FABRIC_TAGS"); err != nil {
		t.Fatalf("unset ambient MEMORY_FABRIC_TAGS: %v", err)
	}
	t.Cleanup(func() {
		if present {
			_ = os.Setenv("MEMORY_FABRIC_TAGS", old)
		} else {
			_ = os.Unsetenv("MEMORY_FABRIC_TAGS")
		}
	})
}
