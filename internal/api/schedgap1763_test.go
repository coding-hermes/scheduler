package api_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/coding-hermes/scheduler/internal/database"
)

func TestSchedGap1763_OpsAdmission(t *testing.T) {
	a := newAPITestServer(t)
	seed1696(t, a)
	ns := "coding-hermes"
	gap138SeedLane(t, a.db, database.Project{Name: "warpfs", Parent: "parent", NamespaceID: &ns})
	for _, name := range []string{"warpfs-ops", "task-router-ops"} {
		gap138SeedLane(t, a.db, database.Project{Name: name, NamespaceID: &ns})
		t.Run(name, func(t *testing.T) {
			code, body := a.do(t, "PUT", "/api/v1/projects/"+name, map[string]any{"admission_mode": "cooldown"})
			if code != http.StatusOK {
				t.Fatalf("cooldown PUT: got %d, want 200: %v", code, body)
			}
			p, err := database.GetProject(context.Background(), a.db, name)
			if err != nil || p.AdmissionMode != database.AdmissionModeCooldown {
				t.Fatalf("stored project = %+v, error = %v; want cooldown", p, err)
			}
			code, body = a.do(t, "PUT", "/api/v1/projects/"+name, map[string]any{"admission_mode": "tasks"})
			msg, _ := body["error"].(string)
			if code != http.StatusBadRequest || !strings.Contains(msg, "admission law") {
				t.Fatalf("tasks PUT: got %d, %v; want admission-law 400", code, body)
			}
		})
	}
	for _, name := range []string{"a1", "warpfs"} {
		for _, mode := range []string{"", "cooldown"} {
			code, body := a.do(t, "PUT", "/api/v1/projects/"+name, map[string]any{"admission_mode": mode})
			if code != http.StatusBadRequest {
				t.Errorf("foreman %s admission %q: got %d, %v; want 400", name, mode, code, body)
			}
		}
	}
}
