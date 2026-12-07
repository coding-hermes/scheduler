package main

// QA-CHS-195 AC 3 — the binary-level regression:
//
//   1. corrupt a b-tree page in a SCRATCH COPY of a seeded DB;
//   2. boot the real schedulerd binary against the copy;
//   3. the boot log carries the loud WARN (DB-INTEGRITY FAIL, naming the
//      db path and the damaged page) and the daemon STILL boots and serves
//      (/api/v1/live 200, /api/v1/health 200 with db_integrity failed and
//      status degraded);
//   4. a healthy control DB boots with db_integrity ok / status ok — so the
//      corruption, not the fixture, decided the verdict.
//
// In-process counterparts: internal/database/integrity_test.go and
// internal/api/schedqa195_db_integrity_test.go.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coding-hermes/scheduler/internal/database"
)

type schedChild struct {
	cmd    *exec.Cmd
	log    string
	addr   string
	waitCh chan error
}

func buildQA195Binary(t *testing.T, dir string) string {
	t.Helper()
	bin := filepath.Join(dir, "schedulerd-under-test")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

// bootQA195 starts a child on a freshly-released port and returns only after
// the derived log file carries "schedulerd ready" (the HTTP handler is
// installed; QA-CHS-195 asserts a SERVING daemon, not a spawned process).
func bootQA195(t *testing.T, bin, dbPath string) *schedChild {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close() // brief TOCTOU window; a collision fails loudly below

	c := &schedChild{log: dbPath + ".log", addr: addr}
	c.cmd = exec.Command(bin, "-db", dbPath, "-listen", addr)
	c.cmd.Env = schedulerdChildEnv(t, filepath.Join(filepath.Dir(dbPath), "fakehome"))
	var stdout bytes.Buffer
	c.cmd.Stdout = &stdout
	c.cmd.Stderr = &stdout
	if err := c.cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	c.waitCh = make(chan error, 1)
	go func() { c.waitCh <- c.cmd.Wait() }()

	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case werr := <-c.waitCh:
			t.Fatalf("child exited before readiness: %v\nstdout/stderr:\n%s", werr, stdout.String())
		default:
		}
		if b, rerr := os.ReadFile(c.log); rerr == nil && bytes.Contains(b, []byte("schedulerd ready")) {
			return c
		}
		time.Sleep(100 * time.Millisecond)
	}
	_ = c.cmd.Process.Kill()
	<-c.waitCh
	t.Fatalf("child never became ready within 90s\nstdout/stderr:\n%s", stdout.String())
	return nil
}

func (c *schedChild) shutdown(t *testing.T) {
	t.Helper()
	_ = c.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-c.waitCh:
	case <-time.After(30 * time.Second):
		_ = c.cmd.Process.Kill()
		<-c.waitCh
	}
}

func getQA195JSON(t *testing.T, url string) map[string]interface{} {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	var body map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode %s: %v", url, err)
	}
	return body
}

// seedQA195DB creates a healthy scratch DB via the real InitDB path and
// closes it (no -wal sidecar must remain — otherwise the raw page edit could
// be masked by a close-time checkpoint).
func seedQA195DB(t *testing.T, path string) {
	t.Helper()
	db, err := database.InitDB(path)
	if err != nil {
		t.Fatalf("seed InitDB: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close seed db: %v", err)
	}
	if _, statErr := os.Stat(path + "-wal"); statErr == nil {
		t.Fatalf("leftover -wal at %s-wal — copy both files or the edit is masked", path)
	}
}

func TestQA195_BootDBIntegrity_HealthyOKCorruptFailsStillServing(t *testing.T) {
	if testing.Short() {
		t.Skip("subprocess boot test (real daemon boots); skipped in -short")
	}
	dir := t.TempDir()
	bin := buildQA195Binary(t, dir)

	healthy := filepath.Join(dir, "healthy.db")
	seedQA195DB(t, healthy)

	// ── Healthy control: db_integrity ok, status ok. ──
	c := bootQA195(t, bin, healthy)
	// /api/v1/health on a HEALTHY db must report ok (AC 3, healthy arm).
	health := getQA195JSON(t, fmt.Sprintf("http://%s/api/v1/health", c.addr))
	if got := health["db_integrity"]; got != "ok" {
		t.Fatalf("healthy /api/v1/health db_integrity = %v, want ok: %v", got, health)
	}
	if got := health["status"]; got != "ok" {
		t.Fatalf("healthy /api/v1/health status = %v, want ok: %v", got, health)
	}
	c.shutdown(t)
	logBody, err := os.ReadFile(c.log)
	if err != nil {
		t.Fatalf("read healthy boot log: %v", err)
	}
	if !strings.Contains(string(logBody), "DB-INTEGRITY: ok") {
		t.Fatalf("healthy boot log missing the ok integrity line:\n%s", logBody)
	}

	// ── Corrupt arm: damage a b-tree page in a SCRATCH COPY. ──
	corrupt := filepath.Join(dir, "corrupt-copy.db")
	if err := copyFileQA195(healthy, corrupt); err != nil {
		t.Fatalf("copy scratch db: %v", err)
	}
	corruptQA195LeafPage(t, corrupt, "projects")

	child := bootQA195(t, bin, corrupt)

	// AC 1: the boot WARN names the db path AND the failing page.
	logBody, err = os.ReadFile(child.log)
	if err != nil {
		t.Fatalf("read corrupt boot log: %v", err)
	}
	out := string(logBody)
	if !strings.Contains(out, "WARN: DB-INTEGRITY FAIL") {
		t.Fatalf("corrupt boot log missing the loud WARN:\n%s", out)
	}
	if !strings.Contains(out, corrupt) || !strings.Contains(out, "Page") {
		t.Fatalf("corrupt boot WARN must name the db path (%s) and the failing page:\n%s", corrupt, out)
	}

	// AC 3 + availability: still serving, and health carries the failed
	// verdict with the degraded overall status.
	if resp, lerr := http.Get(fmt.Sprintf("http://%s/api/v1/live", child.addr)); lerr != nil || resp.StatusCode != 200 {
		code := 0
		if resp != nil {
			code = resp.StatusCode
			resp.Body.Close()
		}
		t.Fatalf("/api/v1/live failed on the corrupted boot: code=%d err=%v", code, lerr)
	}
	body := getQA195JSON(t, fmt.Sprintf("http://%s/api/v1/health", child.addr))
	if got := body["db_integrity"]; got != "failed" {
		t.Fatalf("/api/v1/health db_integrity = %v, want failed: %v", got, body)
	}
	if got := body["status"]; got != "degraded" {
		t.Fatalf("/api/v1/health status = %v, want degraded: %v", got, body)
	}
	dbField, _ := body["db"].(string)
	if dbField != "connected" {
		t.Fatalf("db = %q — the probe must report failed WITHOUT the ping needing to fail", dbField)
	}
	child.shutdown(t)
}

// corruptQA195LeafPage damages a b-tree leaf page the way a torn write would:
// read the table's root page + page_size through a read-only handle, CLOSE
// that handle, then overwrite the first 100 bytes of that page with 0xFF.
// (Local copy of the internal/database test corruptor — the helper lives in a
// different package's _test.go and cannot be imported.)
func corruptQA195LeafPage(t *testing.T, path, table string) {
	t.Helper()
	ro, err := database.OpenReadOnly(path)
	if err != nil {
		t.Fatalf("open read-only %s: %v", path, err)
	}
	var pageSize, rootPage int64
	if err := ro.QueryRow("PRAGMA page_size").Scan(&pageSize); err != nil {
		t.Fatalf("page_size: %v", err)
	}
	if err := ro.QueryRow(
		`SELECT rootpage FROM sqlite_master WHERE type='table' AND name=?`, table,
	).Scan(&rootPage); err != nil {
		t.Fatalf("rootpage of %s: %v", table, err)
	}
	if err := ro.Close(); err != nil {
		t.Fatalf("close ro handle before corrupting: %v", err)
	}
	if pageSize <= 0 || rootPage <= 0 {
		t.Fatalf("bad geometry: page_size=%d rootpage=%d", pageSize, rootPage)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open for corruption: %v", err)
	}
	if _, err := f.WriteAt(make([]byte, 100), (rootPage-1)*pageSize); err != nil {
		t.Fatalf("corrupt page %d of %s: %v", rootPage, table, err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close corrupted db: %v", err)
	}
}

func copyFileQA195(src, dst string) error {
	in, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, in, 0o600)
}
