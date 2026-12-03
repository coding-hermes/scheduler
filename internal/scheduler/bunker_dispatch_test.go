package scheduler

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSCHEDGAP16943BunkerDispatch(t *testing.T) {
	db := newTestDBGap060(t)
	if _, err := db.Exec(`INSERT INTO projects (name, repo_url, workdir, created_at, updated_at) VALUES ('bunker-test', 'local:test', '/tmp', datetime('now'), datetime('now'))`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO ticks (id, project_name, status, created_at) VALUES ('tick-bunker','bunker-test','running',datetime('now'))`); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	args := filepath.Join(dir, "args")
	fake := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$ARGS_FILE\"\nprintf '%s\\n' '{\"model\":\"test-model\",\"provider\":\"test-provider\",\"prompt_tokens\":13,\"completion_tokens\":7,\"model_http\":200,\"build_exit\":0,\"run_exit\":0,\"command_exit\":0}'\n"
	if err := os.WriteFile(filepath.Join(dir, "bunker"), []byte(fake), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("ARGS_FILE", args)
	sp := NewSpawner(db, 1, time.Minute)
	pool := NewSlotPool(1, sp, nil)
	st, err := pool.dispatchBunker(context.Background(), PackedProject{Name: "bunker-test"}, "tick-bunker", DispatchTarget{Agent: "agent1", BunkerServer: "server1", BunkerScript: "runner.py"}, db)
	if err != nil {
		t.Fatal(err)
	}
	out := st.Wait()
	if out.Status != TickCompleted || out.TokensIn != 13 || out.TokensOut != 7 {
		t.Fatalf("unexpected outcome: %+v", out)
	}
	b, err := os.ReadFile(args)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "exec\n--server\nserver1\nagent1\n--script\nrunner.py\n" {
		t.Fatalf("unexpected argv %q", b)
	}
	var executor, model, provider string
	var http, build, run int
	if err := db.QueryRow(`SELECT executor,executor_model,executor_provider,model_http,build_exit,run_exit FROM ticks WHERE id='tick-bunker'`).Scan(&executor, &model, &provider, &http, &build, &run); err != nil {
		t.Fatal(err)
	}
	if executor != "bunker:agent1" || model != "test-model" || provider != "test-provider" || http != 200 || build != 0 || run != 0 {
		t.Fatal("incorrect recorded accounting")
	}
}

func TestSCHEDGAP16943RunnerResultValidation(t *testing.T) {
	cases := []string{`{}`, `{"model":"m","provider":"p","prompt_tokens":-1,"completion_tokens":1,"model_http":200}`, `{"model":"m","provider":"p","prompt_tokens":0,"completion_tokens":1,"model_http":200} {}`, strings.Repeat("x", 100)}
	for _, c := range cases {
		if _, err := parseBunkerResult([]byte(c)); err == nil {
			t.Fatalf("accepted %q", c)
		}
	}
}
