package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/coding-hermes/scheduler/internal/database"
)

// ── Owner ruling 2026-11-30: waves are DEFAULT-ON ──────────────────────────
// A namespace created without an explicit wave_enabled must come out
// wave_enabled=true with a cap of 4. An explicit false must still win.
// These tests drive createNamespace / getNamespace directly (auth is not the
// subject here; the operator gate is covered elsewhere).

func waveDefaultTestDB(t *testing.T) *Server {
	t.Helper()
	db, err := database.InitDB(filepath.Join(t.TempDir(), "scheduler.db"))
	if err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return NewServer(db, nil)
}

func postNamespaceDirect(t *testing.T, s *Server, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	s.createNamespace(rec, httptest.NewRequest(http.MethodPost, "/api/v1/namespaces", strings.NewReader(body)))
	return rec
}

func TestCreateNamespaceWaveDefaultOn(t *testing.T) {
	s := waveDefaultTestDB(t)
	rec := postNamespaceDirect(t, s, `{"id":"wave-default","weight":10,"reserved":1,"hard_cap":10}`)
	if rec.Code != 201 {
		t.Fatalf("create: code %d body %s", rec.Code, rec.Body.String())
	}
	var created database.Namespace
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create body: %v (%s)", err, rec.Body.String())
	}
	if !created.WaveEnabled {
		t.Fatalf("omitted wave_enabled must default to true, got false")
	}
	if created.WaveWorkersCap != 4 {
		t.Fatalf("omitted wave_workers_cap must default to 4, got %d", created.WaveWorkersCap)
	}
}

func TestCreateNamespaceExplicitFalseWins(t *testing.T) {
	s := waveDefaultTestDB(t)
	rec := postNamespaceDirect(t, s, `{"id":"wave-off","weight":10,"reserved":1,"hard_cap":10,"wave_enabled":false}`)
	if rec.Code != 201 {
		t.Fatalf("create: code %d body %s", rec.Code, rec.Body.String())
	}
	var created database.Namespace
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if created.WaveEnabled {
		t.Fatalf("explicit wave_enabled=false must be honored")
	}
}

func TestCreateNamespaceExplicitCapKept(t *testing.T) {
	s := waveDefaultTestDB(t)
	rec := postNamespaceDirect(t, s, `{"id":"wave-cap9","weight":10,"reserved":1,"hard_cap":10,"wave_workers_cap":9}`)
	if rec.Code != 201 {
		t.Fatalf("create: code %d body %s", rec.Code, rec.Body.String())
	}
	var created database.Namespace
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !created.WaveEnabled {
		t.Fatalf("omitted wave_enabled must default to true")
	}
	if created.WaveWorkersCap != 9 {
		t.Fatalf("explicit cap 9 must be kept, got %d", created.WaveWorkersCap)
	}
}
