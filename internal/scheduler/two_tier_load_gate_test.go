package scheduler

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/coding-hermes/scheduler/internal/database"
)

func TestSCHEDGAP17035Spawn(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("inspect child niceness with Linux ps")
	}
	for _, tc := range []struct {
		name  string
		load  float64
		batch bool
	}{
		{"example-docs", 21, true}, {"example-sync", 24, true}, {"example", 21, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, l, _, _ := schedGap171Fixture(t, tc.name)
			orig := currentLoad1m
			currentLoad1m = func() (float64, bool) { return tc.load, true }
			SetLoadGateThreshold(21)
			SetLoadGateHardThreshold(25)
			t.Cleanup(func() { SetLoadGateHardThreshold(0) })
			t.Cleanup(func() { currentLoad1m = orig; SetLoadGateThreshold(0) })
			p, err := database.GetProject(context.Background(), db, tc.name)
			if err != nil {
				t.Fatal(err)
			}
			output := filepath.Join(p.Workdir, "child-nice")
			p.Command = "bash -c 'ps -o ni= -p $$ > child-nice'"

			id, err := l.SpawnNow(*p)
			if err != nil {
				t.Fatal(err)
			}
			waitForPool(t, 10*time.Second, "tick reservation to clear", func() bool {
				return !l.slotPool.RunningSet()[tc.name]
			})
			if !tc.batch {
				if s := gap146TickStatus(t, db, id); s != "queued" {
					t.Fatalf("interactive status %s", s)
				}
				return
			}
			b, err := os.ReadFile(output)
			if err != nil || strings.TrimSpace(string(b)) != "19" {
				t.Fatalf("load %v: child nice = %q, err=%v; tick status %s", tc.load, b, err, gap146TickStatus(t, db, id))
			}
			var tier string
			err = db.QueryRow("SELECT json_extract(details,'$.spawn_tier') FROM events WHERE component='load_gate' AND json_extract(details,'$.tick_id')=?", id).Scan(&tier)
			if err != nil || tier != "batch" {
				t.Fatalf("tick %s receipt tier=%q err=%v", id, tier, err)
			}
		})
	}
}

func TestSCHEDGAP17035Policy(t *testing.T) {
	for _, tc := range []struct {
		load, soft        float64
		batch, off, allow bool
		tier              string
		nice              int
	}{
		{20, 21, true, false, true, "normal", 0}, {20, 21, false, false, true, "normal", 0},
		{21, 21, true, false, true, "batch", 19}, {21, 21, false, false, false, "interactive_blocked", 0},
		{24, 21, true, false, true, "batch", 19}, {25, 21, true, false, false, "hard_blocked", 0},
		{25, 21, false, false, false, "hard_blocked", 0}, {26, 21, true, false, false, "hard_blocked", 0},
		{26, 0, false, false, true, "normal", 0}, {26, 21, true, true, true, "normal", 0},
	} {
		d := decideLoad(tc.load, tc.soft, 25, tc.batch, tc.off)
		if d.allow != tc.allow || d.tier != tc.tier || d.nice != tc.nice || d.reason == "" {
			t.Errorf("%+v yielded %+v", tc, d)
		}
	}
	orig := currentLoad1m
	currentLoad1m = func() (float64, bool) { return 0, false }
	SetLoadGateThreshold(21)
	defer func() { currentLoad1m = orig; SetLoadGateThreshold(0) }()
	if d := projectLoadDecision(nil, "", "example-docs"); !d.allow || d.tier != "normal" || d.nice != 0 {
		t.Errorf("missing telemetry: %+v", d)
	}
}
