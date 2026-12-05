package dashboard

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coding-hermes/scheduler/internal/database"
)

// DOGFOOD-035 — the degraded fleet-overview render (refresh in progress, or
// the still-collecting partial page) must never ship an EMPTY "Filter by
// lane" dropdown without saying so.
//
// Root cause: GenerateParamsFrom bounds the post-collect reads with the SAME
// budget the snapshot wait uses. A degraded render spends that whole budget
// waiting on the collect, so the DistinctTickProjects vocabulary query runs
// with an already-expired context, fails, and TableState.ProjectOptions was
// left nil — the select rendered only "lane: all" while the banner said
// nothing about filtering (57 option tags on a full render vs 1 degraded).
//
// The fix has two halves, both pinned here:
//  1. the stale serve falls back to the lane list of the snapshot it is
//     serving, so the filter carries the SAME option set as a full render
//     (TestDogfood035_StaleServeKeepsLaneFilterOptions);
//  2. when no lanes exist at all (first render after boot, partial page),
//     the banner explicitly names the unavailable filter
//     (TestDogfood035_PartialRenderNamesUnavailableFilter).

// laneFilterOptions extracts the option values of the projects-table lane
// filter select (aria-label "Filter by lane") from a rendered overview page.
func laneFilterOptions(t *testing.T, page string) []string {
	t.Helper()
	const anchor = `aria-label="Filter by lane"`
	i := strings.Index(page, anchor)
	if i < 0 {
		t.Fatalf("lane filter select not found in page; got %s", r3r2Snippet(page, "tick-filter"))
	}
	rest := page[i:]
	j := strings.Index(rest, "</select>")
	if j < 0 {
		t.Fatalf("lane filter select not closed in page; got %s", r3r2Snippet(page, anchor))
	}
	var opts []string
	if n := strings.Count(rest[:j], `<option value="`); n > 0 {
		opts = make([]string, 0, n)
	}
	for _, m := range strings.Split(rest[:j], `<option value="`)[1:] {
		end := strings.Index(m, `"`)
		if end < 0 {
			t.Fatalf("unterminated option value in lane filter select; got %s", r3r2Snippet(rest[:j], "<option"))
		}
		opts = append(opts, m[:end])
	}
	return opts
}

// TestDogfood035_StaleServeKeepsLaneFilterOptions is the refresh-in-progress
// half: a stale serve must carry the same lane option set as the full render
// it degrades from — never a silently empty dropdown.
func TestDogfood035_StaleServeKeepsLaneFilterOptions(t *testing.T) {
	db := r3r2DB(t)
	r3r2CreateProject(t, db, "alpha", t.TempDir())
	r3r2CreateProject(t, db, "beta", t.TempDir())
	now := time.Now()
	for i, name := range []string{"alpha", "beta"} {
		if err := database.CreateTick(context.Background(), db, &database.Tick{
			ID:          name + "-tick",
			ProjectName: name,
			Status:      database.StatusCompleted,
			SpawnedAt:   now.Add(-time.Duration(i+1) * time.Hour).UTC().Format(time.RFC3339),
		}); err != nil {
			t.Fatalf("CreateTick %s: %v", name, err)
		}
	}

	g := NewGenerator(db, nil)
	g.snapTTL = 40 * time.Millisecond
	g.ciTTL = 60 * time.Second
	g.ciRunner = func(string) string { return "success" }
	g.SetRenderBudget(60 * time.Millisecond)

	// Full render: the reference option set.
	var full strings.Builder
	if err := g.GenerateParams(&full, nil); err != nil {
		t.Fatalf("full render: %v", err)
	}
	if strings.Contains(full.String(), `id="refreshPending"`) {
		t.Fatalf("a fresh render must not claim a pending refresh")
	}
	fullOpts := laneFilterOptions(t, full.String())
	for _, lane := range []string{"alpha", "beta"} {
		if !slices.Contains(fullOpts, lane) {
			t.Fatalf("full render lane filter missing %q; options: %v", lane, fullOpts)
		}
	}

	// Make the next collect overrun the budget and let the snapshot expire —
	// the TestPerfR3R2_StaleServedWithinBudget shape.
	g.ciRunner = func(string) string { time.Sleep(400 * time.Millisecond); return "success" }
	g.ciMu.Lock()
	g.ciCache = map[string]ciCacheEntry{}
	g.ciMu.Unlock()
	time.Sleep(60 * time.Millisecond)

	var stale strings.Builder
	if err := g.GenerateParams(&stale, nil); err != nil {
		t.Fatalf("stale render: %v", err)
	}
	page := stale.String()
	if !strings.Contains(page, `id="refreshPending"`) {
		t.Fatalf("stale serve must carry the refresh-pending notice; got %s", r3r2Snippet(page, "Generated "))
	}
	staleOpts := laneFilterOptions(t, page)
	if !slices.Equal(staleOpts, fullOpts) {
		t.Errorf("degraded render lane options = %v, want the full render's %v — never an empty dropdown", staleOpts, fullOpts)
	}
	if strings.Contains(page, "Lane filtering is unavailable") {
		t.Errorf("stale serve fell back to the snapshot lane list; it must not claim filtering is unavailable")
	}
	waitForSnapshot(t, g)
}

// TestDogfood035_PartialRenderNamesUnavailableFilter is the no-snapshot half:
// a first render after boot has no lanes to offer, so the banner must SAY
// lane filtering is unavailable instead of leaving a silent empty dropdown.
func TestDogfood035_PartialRenderNamesUnavailableFilter(t *testing.T) {
	g, _, _ := slowProjectGen(t, 400*time.Millisecond)
	g.SetRenderBudget(60 * time.Millisecond)

	var buf strings.Builder
	if err := g.GenerateParams(&buf, nil); err != nil {
		t.Fatalf("GenerateParams: %v", err)
	}
	page := buf.String()
	if !strings.Contains(page, `id="partialRender"`) {
		t.Fatalf("degraded first render must carry the partial notice; got %s", r3r2Snippet(page, "Generated "))
	}
	if !strings.Contains(page, "Lane filtering is unavailable in this render.") {
		t.Errorf("partial banner must name the unavailable lane filter; got %s", r3r2Snippet(page, "overview still collecting"))
	}
	if opts := laneFilterOptions(t, page); len(opts) != 1 || opts[0] != "" {
		t.Errorf("partial render with no lanes must offer only \"lane: all\"; got %v", opts)
	}
	waitForSnapshot(t, g)
}
