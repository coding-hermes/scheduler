package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/coding-hermes/scheduler/internal/database"
)

func TestChaosCorruptionProbe(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".hermes", "coding-hermes")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "scheduler.db")
	db, err := database.InitDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE probe_marker (value TEXT); INSERT INTO probe_marker VALUES ('wal-marker')"); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	probe := filepath.Join("..", "..", ".qa", "chaos-probes", "corruption.sh")
	for _, tc := range []struct {
		name, script string
		code         int
		output       string
	}{
		{"refusal", "echo 'FATAL: database init: database disk image is malformed'; exit 1", 0, "PROBE: PASS"},
		{"silent success", "exit 0", 1, "expected refusal"},
		{"unrelated error", "echo unrelated; exit 1", 1, "database-init refusal diagnostic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), "schedulerd")
			if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+tc.script+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", probe, bin)
			cmd.Env = append(os.Environ(), "HOME="+home)
			out, err := cmd.CombinedOutput()
			exit, ok := err.(*exec.ExitError)
			codeOK := false
			if tc.code == 0 {
				codeOK = err == nil
			} else {
				codeOK = ok && exit.ExitCode() == tc.code
			}
			if !codeOK || !strings.Contains(string(out), tc.output) || !strings.Contains(string(out), path) {
				t.Fatalf("exit=%v output=%s", err, out)
			}
		})
	}
	after, err := os.ReadFile(path)
	if err != nil || string(before) != string(after) {
		t.Fatalf("source database changed: %v", err)
	}
	var marker string
	if err := db.QueryRow("SELECT value FROM probe_marker").Scan(&marker); err != nil || marker != "wal-marker" {
		t.Fatalf("source marker=%q: %v", marker, err)
	}
}
