package bus

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sync/atomic"
	"testing"
	"time"
)

func TestDispatchRejectsUnsafeRunIdentity(t *testing.T) {
	const a = "018f0000-0000-7000-8000-000000000001"
	const b = "018f0000-0000-7000-8000-000000000002"
	for _, item := range []WorkItem{
		{Lane: "test", Workdir: "/test", CorrID: "legacy-correlation"},
		{Lane: "test", Workdir: "/test", CorrID: a, RunID: b},
		{Lane: "test", Workdir: "/test", RunID: a},
	} {
		if _, _, _, err := BuildDispatch("http://localhost", "test", "worker", item, time.Now()); err == nil {
			t.Errorf("accepted inconsistent identity: %+v", item)
		}
	}
}

func TestDispatchEnvelopeCarriesWorkerRunAndBriefDigest(t *testing.T) {
	_, raw, _, err := BuildDispatch("http://localhost", "test", "worker", WorkItem{Lane: "test", Workdir: "/test", CorrID: "018f0000-0000-7000-8000-000000000001", Text: "Return OK."}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var request struct {
		Payload map[string]any `json:"payload"`
	}
	if err := json.Unmarshal(raw, &request); err != nil {
		t.Fatal(err)
	}
	run, _ := request.Payload["run_id"].(string)
	if !regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(run) {
		t.Errorf("run_id = %q, want UUIDv7", run)
	}
	brief, _ := request.Payload["brief"].(map[string]any)
	digest, _ := brief["digest"].(string)
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(digest) {
		t.Errorf("brief.digest = %q, want SHA-256 hex", digest)
	}
}

// A fresh test key is used; no fleet identity or external service is touched.
func TestDispatchRequiresSigningIdentityBeforeNetwork(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	c := NewClient(true, srv.URL, "", "signing-test")
	receipt, err := c.Dispatch(context.Background(), "worker", WorkItem{Lane: "test", Workdir: "/test", CorrID: "018f0000-0000-7000-8000-000000000001"})
	if !errors.Is(err, ErrAgentIdentityMissing) {
		t.Errorf("error = %v, want ErrAgentIdentityMissing", err)
	}
	if receipt != (DispatchReceipt{}) {
		t.Errorf("receipt = %+v, want zero receipt", receipt)
	}
	if got := requests.Load(); got != 0 {
		t.Errorf("unsigned request reached server: %d", got)
	}
}

func TestDispatchSignatureAndSenderMatchConfiguredIdentity(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	problems := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Sender string `json:"sender"`
		}
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			problems <- err.Error()
			w.WriteHeader(400)
			return
		}
		id, ts, sigText := r.Header.Get("X-Agent-ID"), r.Header.Get("X-Agent-Ts"), r.Header.Get("X-Agent-Sig")
		sig, e := hex.DecodeString(sigText)
		digest := sha256.Sum256(raw)
		hash := hex.EncodeToString(digest[:])
		transcript := fmt.Sprintf("%s\n%s\n%s\nsha256:%s", r.Method, r.URL.Path, ts, hash)
		valid := e == nil && r.Header.Get("X-Agent-Body-SHA256") == hash && ed25519.Verify(pub, []byte(transcript), sig)
		if id != "scheduler-real-identity" || body.Sender != id || ts == "" || !valid {
			problems <- fmt.Sprintf("sender=%q agent=%q timestamp=%q valid_signature=%v", body.Sender, id, ts, valid)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		problems <- ""
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"message-1","transport":"inbox"}`))
	}))
	defer srv.Close()
	c := NewClient(true, srv.URL, "", "different-scheduler-id")
	c.SetAgentIdentity("scheduler-real-identity", priv)
	receipt, err := c.Dispatch(context.Background(), "worker", WorkItem{Lane: "test", Workdir: "/test", CorrID: "018f0000-0000-7000-8000-000000000001"})
	if err != nil {
		t.Errorf("dispatch: %v", err)
	}
	select {
	case p := <-problems:
		if p != "" {
			t.Error(p)
		}
	default:
		t.Error("signed dispatch did not reach server")
	}
	if receipt.MessageID != "message-1" {
		t.Errorf("receipt = %+v", receipt)
	}
}
