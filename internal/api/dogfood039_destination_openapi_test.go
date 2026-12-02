package api_test

// DOGFOOD-039: the destination-policy feature is live at runtime and documented
// in docs/api.md, but the SERVED OpenAPI did not describe it. These two tests
// pin the contract the served document (GET /api/v1/openapi.json) must carry and
// the apply response shape docs/api.md promises:
//
//  1. TestDOGFOOD039ServedOpenAPIDeclaresDestinationPolicy — the served spec has
//     Group.properties.destination_policy plus the three destination_* keys on
//     DeployRequest, and template is required ONLY on the template-deploy branch
//     (not globally), so a destination-only body validates without it.
//  2. TestDOGFOOD039ApplyMovesCarryPriorAndNextRef — every moves[] entry on a
//     live apply response carries both prior_ref and next_ref, prior_ref being
//     the empty string (never omitted) for an unset lane.

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/coding-hermes/scheduler/internal/blocks"
)

func TestDOGFOOD039ServedOpenAPIDeclaresDestinationPolicy(t *testing.T) {
	b := newBlocksTestServer(t)
	resp, err := http.Get(b.ts.URL + "/api/v1/openapi.json")
	if err != nil {
		t.Fatalf("GET /api/v1/openapi.json: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/openapi.json status = %d, want 200", resp.StatusCode)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read openapi.json: %v", err)
	}

	type branch struct {
		Required []string `json:"required"`
	}
	type schema struct {
		Required   []string                   `json:"required"`
		Properties map[string]json.RawMessage `json:"properties"`
		OneOf      []branch                   `json:"oneOf"`
	}
	var doc struct {
		Components struct {
			Schemas map[string]schema `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("served openapi.json does not parse: %v", err)
	}

	group, ok := doc.Components.Schemas["Group"]
	if !ok {
		t.Fatal("served spec has no Group schema")
	}
	if _, ok := group.Properties["destination_policy"]; !ok {
		t.Fatal("served spec: components.schemas.Group.properties.destination_policy is missing (DOGFOOD-039)")
	}

	deploy, ok := doc.Components.Schemas["DeployRequest"]
	if !ok {
		t.Fatal("served spec has no DeployRequest schema")
	}
	destinationKeys := []string{"destination_preview", "destination_apply", "destination_rollback"}
	for _, key := range destinationKeys {
		if _, ok := deploy.Properties[key]; !ok {
			t.Fatalf("served spec: components.schemas.DeployRequest.properties.%s is missing (DOGFOOD-039)", key)
		}
	}

	// template must NOT be globally required: a destination-only body carries no
	// template and must validate.
	for _, name := range deploy.Required {
		if name == "template" {
			t.Fatal("served spec: DeployRequest.required globally requires template; it must be required only on the template-deploy branch")
		}
	}

	// The conditional requirement is expressed with oneOf: exactly one branch
	// requires template, and each destination verb has its own required branch.
	templateBranches := 0
	requiredByBranch := map[string]bool{}
	for _, br := range deploy.OneOf {
		for _, name := range br.Required {
			requiredByBranch[name] = true
			if name == "template" {
				templateBranches++
			}
		}
	}
	if templateBranches != 1 {
		t.Fatalf("served spec: DeployRequest.oneOf has %d branches requiring template, want exactly 1", templateBranches)
	}
	for _, key := range destinationKeys {
		if !requiredByBranch[key] {
			t.Fatalf("served spec: DeployRequest.oneOf has no branch requiring %s", key)
		}
	}
}

func TestDOGFOOD039ApplyMovesCarryPriorAndNextRef(t *testing.T) {
	b := applyFixture(t)
	status, response := b.do(t, http.MethodPost, "/api/v1/groups/"+apiMigrateGroup+"/deploy", applyBody())
	if status != http.StatusOK {
		t.Fatalf("apply: %d %v", status, response)
	}
	moves, ok := response["moves"].([]interface{})
	if !ok || len(moves) != 2 {
		t.Fatalf("moves = %v, want 2 entries", response["moves"])
	}

	// api-a had a prior target; api-b is an unset lane, so its prior_ref is the
	// empty string — present, never omitted. Both next_refs are the fingerprint
	// of the approved destination.
	wantPrior := map[string]string{
		"api-a": blocks.DestinationRef(apiOldTarget),
		"api-b": "",
	}
	seen := map[string]bool{}
	for _, entry := range moves {
		move, ok := entry.(map[string]interface{})
		if !ok {
			t.Fatalf("move entry is not an object: %v", entry)
		}
		project, _ := move["project"].(string)
		prior, hasPrior := move["prior_ref"]
		next, hasNext := move["next_ref"]
		if !hasPrior {
			t.Fatalf("move %q omits prior_ref: %v", project, move)
		}
		if !hasNext {
			t.Fatalf("move %q omits next_ref: %v", project, move)
		}
		want, known := wantPrior[project]
		if !known {
			t.Fatalf("unexpected move for project %q: %v", project, move)
		}
		priorStr, _ := prior.(string)
		if priorStr != want {
			t.Fatalf("move %q prior_ref = %v, want %q", project, prior, want)
		}
		nextStr, _ := next.(string)
		if nextStr != blocks.DestinationRef(apiNewTarget) {
			t.Fatalf("move %q next_ref = %v, want %q", project, next, blocks.DestinationRef(apiNewTarget))
		}
		seen[project] = true
	}
	if !seen["api-a"] || !seen["api-b"] {
		t.Fatalf("moves = %v, missing an applied lane", moves)
	}
}
