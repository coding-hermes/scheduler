package scheduler

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strings"
)

// bunkerResult is the deliberately narrow runner/scheduler wire contract. No
// command text, response body, stderr, credentials or artifact content is stored.
type bunkerResult struct {
	Model       string `json:"model"`
	Provider    string `json:"provider"`
	TokensIn    *int   `json:"prompt_tokens"`
	TokensOut   *int   `json:"completion_tokens"`
	CommandExit *int   `json:"command_exit"`
	ModelHTTP   *int   `json:"model_http"`
	BuildExit   *int   `json:"build_exit"`
	RunExit     *int   `json:"run_exit"`
}

var bunkerIdentifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)

func parseBunkerResult(raw []byte) (bunkerResult, error) {
	var r bunkerResult
	d := json.NewDecoder(bytes.NewReader(raw))
	if err := d.Decode(&r); err != nil {
		return r, errors.New("invalid runner result")
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		return r, errors.New("runner must emit exactly one JSON object")
	}
	if !bunkerIdentifier.MatchString(r.Model) || !bunkerIdentifier.MatchString(r.Provider) || r.TokensIn == nil || r.TokensOut == nil || *r.TokensIn < 0 || *r.TokensOut < 0 || r.ModelHTTP == nil || *r.ModelHTTP < 0 || *r.ModelHTTP > 599 {
		return r, errors.New("invalid runner accounting")
	}
	return r, nil
}

func (p *SlotPool) dispatchBunker(ctx context.Context, proj PackedProject, tickID string, target DispatchTarget, db *sql.DB) (*SpawnedTick, error) {
	if !bunkerIdentifier.MatchString(target.Agent) || !bunkerIdentifier.MatchString(target.BunkerServer) || strings.TrimSpace(target.BunkerScript) == "" {
		return nil, errors.New("invalid bunker dispatch configuration")
	}
	if db == nil {
		return nil, errors.New("bunker accounting database unavailable")
	}
	// Record the attempted executor before process launch. Never send job data or
	// secrets on argv or stdin; the runner obtains configuration on the agent.
	result, err := db.ExecContext(ctx, `UPDATE ticks SET executor=? WHERE id=?`, "bunker:"+target.Agent, tickID)
	if err != nil {
		return nil, errors.New("cannot record bunker executor")
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		return nil, errors.New("bunker tick not found")
	}
	started := p.clock().Now()
	timeout := p.spawner.effectiveTickTimeout(proj)
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	p.spawner.RegisterTickSessionContext(tickID, cancel)
	defer p.spawner.UnregisterTickSessionContext(tickID)
	cmd := exec.CommandContext(runCtx, "bunker", "exec", "--server", target.BunkerServer, target.Agent, "--script", target.BunkerScript)
	// Output is never logged. Bounded read prevents a misbehaving runner consuming
	// unlimited memory; stderr is discarded because it may contain credentials.
	var stdout bytes.Buffer
	cmd.Stdout = &limitedBunkerWriter{w: &stdout, remaining: 65536}
	cmd.Stderr = io.Discard
	runErr := cmd.Run()
	finished := p.clock().Now()
	out := TickOutcome{TickID: tickID, Project: proj.Name, Started: started, Finished: finished, Duration: finished.Sub(started), Status: TickFailed, ExitCode: -1, Error: "bunker execution failed", TokensOutUnavailable: "remote_dispatch"}
	if runCtx.Err() != nil {
		out.Status = TickTimeout
		out.Error = "bunker execution timed out or cancelled"
	}
	r, parseErr := parseBunkerResult(stdout.Bytes())
	if parseErr == nil {
		_, err = db.ExecContext(context.Background(), `UPDATE ticks SET executor_model=?, executor_provider=?, model_http=?, build_exit=?, run_exit=?, command_exit=? WHERE id=?`, r.Model, r.Provider, r.ModelHTTP, r.BuildExit, r.RunExit, r.CommandExit, tickID)
		if err != nil {
			return nil, errors.New("cannot record bunker accounting")
		}
		out.TokensIn, out.TokensOut = *r.TokensIn, *r.TokensOut
		out.TokensOutUnavailable = ""
		if runErr == nil && *r.ModelHTTP == 200 && r.CommandExit != nil && *r.CommandExit == 0 && (r.BuildExit == nil || *r.BuildExit == 0) && (r.RunExit == nil || *r.RunExit == 0) {
			out.Status = TickCompleted
			out.ExitCode = 0
			out.Error = ""
		} else if runCtx.Err() == nil {
			out.Error = "bunker runner reported failure"
		}
	}
	return &SpawnedTick{TickID: tickID, Project: proj.Name, Started: started, Deliver: proj.Deliver, DeliverMode: proj.DeliverMode, spawner: p.spawner, remoteOutcome: &out}, nil
}

type limitedBunkerWriter struct {
	w         io.Writer
	remaining int
}

func (w *limitedBunkerWriter) Write(p []byte) (int, error) {
	if len(p) > w.remaining {
		return 0, fmt.Errorf("bunker result exceeds limit")
	}
	n, err := w.w.Write(p)
	w.remaining -= n
	return n, err
}
