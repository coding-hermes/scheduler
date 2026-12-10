package bus

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// Set these to locally built Crier and node-bus-worker.py to exercise the real
// protocol. The subprocess uses an isolated in-memory store and fresh test key.
func TestDispatchRealCrierWorker(t *testing.T) {
	binary, worker := os.Getenv("TEST_CRIER_BINARY"), os.Getenv("TEST_CF_WORKER")
	if binary == "" || worker == "" {
		t.Skip("set TEST_CRIER_BINARY and TEST_CF_WORKER for real integration")
	}
	home := t.TempDir()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(home, "agent.key")
	if err := os.WriteFile(key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}
	pid := filepath.Join(home, "crier.pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	cmd := exec.CommandContext(ctx, binary, "-port", fmt.Sprint(port), "-pidfile", pid)
	cmd.Dir = home
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "CR_AUTH_TOKEN=integration-token", "CR_REQUIRE_AGENT_SIG=true", "CR_GUARD_ENABLED=true"}
	var logs bytes.Buffer
	cmd.Stdout = &logs
	cmd.Stderr = &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = cmd.Wait() }()
	var info struct {
		Port int `json:"port"`
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if b, e := os.ReadFile(pid); e == nil && json.Unmarshal(b, &info) == nil && info.Port > 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if info.Port == 0 {
		t.Fatalf("crier failed to start: %s", logs.String())
	}
	base := fmt.Sprintf("http://127.0.0.1:%d", info.Port)
	for _, id := range []string{"scheduler-test", "worker-test"} {
		body, _ := json.Marshal(map[string]any{"id": id, "public_key": hex.EncodeToString(pub), "capabilities": []string{}})
		req, _ := http.NewRequest("POST", base+"/agents", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer integration-token")
		req.Header.Set("Content-Type", "application/json")
		resp, e := http.DefaultClient.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != 201 {
			t.Fatalf("register %s: %s", id, resp.Status)
		}
	}
	// Negative controls run against the real server and must not enqueue work.
	postBody := []byte(`{"sender":"scheduler-test","payload":{"kind":"work.dispatch"},"idempotency_key":"negative"}`)
	_, wrongKey, e := ed25519.GenerateKey(rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	for _, mode := range []string{"missing", "wrong", "stale", "tampered"} {
		ts := fmt.Sprint(time.Now().Unix())
		if mode == "stale" {
			ts = fmt.Sprint(time.Now().Add(-time.Hour).Unix())
		}
		sum := sha256.Sum256(postBody)
		hash := hex.EncodeToString(sum[:])
		path := "/agents/worker-test/inbox"
		privKey := priv
		if mode == "wrong" {
			privKey = wrongKey
		}
		sig := ed25519.Sign(privKey, []byte("POST\n"+path+"\n"+ts+"\nsha256:"+hash))
		payload := postBody
		if mode == "tampered" {
			payload = append(append([]byte{}, postBody...), ' ')
		}
		req, _ := http.NewRequest("POST", base+path, bytes.NewReader(payload))
		req.Header.Set("Authorization", "Bearer integration-token")
		req.Header.Set("Content-Type", "application/json")
		if mode != "missing" {
			req.Header.Set("X-Agent-ID", "scheduler-test")
			req.Header.Set("X-Agent-Ts", ts)
			req.Header.Set("X-Agent-Sig", hex.EncodeToString(sig))
			req.Header.Set("X-Agent-Body-SHA256", hash)
		}
		resp, e := http.DefaultClient.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		_ = resp.Body.Close()
		if resp.StatusCode < 400 {
			t.Fatalf("%s signature unexpectedly accepted: %d", mode, resp.StatusCode)
		}
	}
	workerClient := NewClient(true, base, "integration-token", "test")
	workerClient.SetAgentIdentity("worker-test", priv)
	empty, err := workerClient.InboxRetrieve(context.Background(), 10, 30)
	if err != nil || len(empty.Messages) != 0 {
		t.Fatalf("negative controls enqueued work: %v %#v", err, empty.Messages)
	}
	scheduler := NewClient(true, base, "integration-token", "test")
	scheduler.SetAgentIdentity("scheduler-test", priv)
	const corr = "018f0000-0000-7000-8000-000000000001"
	item := WorkItem{Lane: "test", Workdir: home, CorrID: corr, ReplyTo: "scheduler-test", Text: "Return OK."}
	const concurrent = 8
	receipts := make([]DispatchReceipt, concurrent)
	errs := make([]error, concurrent)
	var wg sync.WaitGroup
	for i := range receipts {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			receipts[i], errs[i] = scheduler.Dispatch(context.Background(), "worker-test", item)
		}(i)
	}
	wg.Wait()
	receipt := receipts[0]
	for i, r := range receipts {
		if errs[i] != nil {
			t.Fatalf("dispatch %d: %v", i, errs[i])
		}
		if r.MessageID == "" || r.MessageID != receipt.MessageID || r.CorrID != corr {
			t.Fatalf("non-idempotent receipt %d: %+v", i, r)
		}
	}
	run := exec.Command("python3", worker, "--once", "--home", home, "--key", key, "--agent", "worker-test", "--project", "test", "--crier", base, "--workdir", home, "--harness-cmd", "/bin/true")
	run.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "CRIER_AUTH_TOKEN=integration-token"}
	output, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("real worker refused dispatch: %v\n%s", err, output)
	}
	lease, err := scheduler.InboxRetrieve(context.Background(), 10, 30)
	if err != nil {
		t.Fatal(err)
	}
	if len(lease.Messages) != 1 {
		t.Fatalf("expected one reply, got %d; worker: %s", len(lease.Messages), output)
	}
	result, err := lease.Messages[0].Payload()
	if err != nil {
		t.Fatal(err)
	}
	if result["corr_id"] != corr || result["run_id"] != corr || result["in_reply_to"] != receipt.MessageID {
		t.Fatalf("uncorrelated result: %#v", result)
	}
	if !regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(fmt.Sprint(result["run_id"])) {
		t.Fatalf("worker result missing UUIDv7 run_id: %#v", result)
	}
	if left, e := workerClient.InboxRetrieve(context.Background(), 10, 30); e != nil || len(left.Messages) != 0 {
		t.Fatalf("concurrent retries left extra work: %v %#v", e, left.Messages)
	}
	if strings.EqualFold(fmt.Sprint(result["status"]), "refused") {
		t.Fatalf("worker refused: %#v", result)
	}
}
