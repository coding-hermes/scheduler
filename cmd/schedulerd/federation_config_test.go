package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/coding-hermes/scheduler/internal/config"
)

func TestResolveFederationConfigPath(t *testing.T) {
	t.Setenv("HOME", "/home/sched17015")

	if got, explicit := resolveFederationConfigPath("/tmp/custom-fleet.toml"); got != "/tmp/custom-fleet.toml" || !explicit {
		t.Fatalf("explicit --config resolved to %q explicit=%t, want the flag value and explicit=true", got, explicit)
	}

	got, explicit := resolveFederationConfigPath("")
	want := filepath.Join("/home/sched17015", ".hermes", "fleet.toml")
	if got != want || explicit {
		t.Fatalf("empty --config resolved to %q explicit=%t, want %q explicit=false", got, explicit, want)
	}
	if got == "" {
		t.Fatal("bare-boot federation config path is empty — the boot diagnostic cannot name a real candidate")
	}
}

func TestFederationConfigUnavailableLine(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "fleet.toml")
	_, err := config.LoadRootConfig(missing)
	if err == nil {
		t.Fatalf("LoadRootConfig(%q) succeeded, want a missing-file error", missing)
	}
	if got := err.Error(); strings.Count(got, missing) != 1 || strings.Contains(got, "stat :") || strings.Contains(got, "stat config ") {
		t.Fatalf("LoadRootConfig error = %q, want one stat of the real path and no double wrap", got)
	}

	defaultLine := federationConfigUnavailableLine(missing, false, err)
	if !strings.Contains(defaultLine, "no config file at "+missing) {
		t.Errorf("default-missing line does not name the path: %q", defaultLine)
	}
	if !strings.Contains(defaultLine, "federation deny-all by default") {
		t.Errorf("default-missing line does not state the deny-all fallback: %q", defaultLine)
	}
	if strings.Contains(defaultLine, "read policy DENY-ALL (") {
		t.Errorf("default-missing line still reads as an error: %q", defaultLine)
	}
	if strings.Count(defaultLine, missing) != 1 {
		t.Errorf("default-missing line names the path %d times, want exactly once: %q", strings.Count(defaultLine, missing), defaultLine)
	}
	if strings.Contains(defaultLine, "stat : stat :") {
		t.Errorf("default-missing line carries the doubled-stat fragment: %q", defaultLine)
	}

	explicitLine := federationConfigUnavailableLine(missing, true, err)
	if !strings.Contains(explicitLine, "read policy DENY-ALL") {
		t.Errorf("explicit-missing line is not an error: %q", explicitLine)
	}
	if !strings.Contains(explicitLine, "stat "+missing+": no such file") {
		t.Errorf("explicit-missing line does not name the stat path: %q", explicitLine)
	}
	if strings.Count(explicitLine, missing) != 1 {
		t.Errorf("explicit-missing line names the path %d times, want exactly once: %q", strings.Count(explicitLine, missing), explicitLine)
	}
	if strings.Contains(explicitLine, "stat : stat :") {
		t.Errorf("explicit-missing line carries the doubled-stat fragment: %q", explicitLine)
	}
}
