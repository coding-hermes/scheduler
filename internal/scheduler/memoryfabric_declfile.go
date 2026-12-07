package scheduler

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// SCHED-GAP-17126 (pairs MFH-013 in get-h3/memory-fabric). Gateway-path
// spawns (SendResponse /v1/responses — the DEFAULT for foreman lanes) deliver
// no per-child environment, so the command-mode emit below (MEMORY_FABRIC_TAGS)
// never reaches these sessions and they grade unscoped. The lane's born tag
// therefore rides the memory-fabric plugin's sanctioned no-env transport: a
// LAYER-C DECLARATION FILE that the plugin resolves with a nearest-up
// directory walk from the runner cwd (memory_fabric.tag_arrival.
// DECLARATION_FILENAME, SFP-035/MFH-011; docs/tag-arrival.md §"Layer C").
//
// Contract, mirroring the plugin:
//   - one file per session, single use (the first initialize consumes it);
//   - 300 s TTL — a file the consumer finds older than the TTL grades the
//     session unscoped (fail closed), so the producer never leaves a stale
//     file in place: every write REFRESHES the file with the current tick's
//     nonce, which both honors TTL and keeps the write idempotent per tick;
//   - placed at the lane workdir root, where the nearest-up walk from the
//     runner cwd finds it WITHOUT being reachable from a sibling lane's
//     workdir (sibling workdirs are never on each other's upward walk);
//   - never a git-tracked path: the tracked-path probe refuses the write.
//
// Every failure path fails closed (the session stays untagged, the tick
// proceeds) and is logged for auditability.
const laneDeclarationFilename = ".memory-fabric.tags"

// gitTrackedProbeTimeout bounds the tracked-path refusal probe so a wedged
// git checkout can never delay a spawn; the write is best-effort by contract.
const gitTrackedProbeTimeout = 2 * time.Second

// WriteLaneDeclarationFile writes the per-session memory-fabric born tag for
// a gateway-spawned lane as a layer-C declaration file (see the file header
// for the full contract). project and workdir come from the packed project
// row, tickID from the spawn call. Returns true when the file was written;
// false is always best-effort and never blocks the spawn.
func WriteLaneDeclarationFile(workdir, project, tickID string) bool {
	// SCHED-TAG-001 hermeticity (belt and braces over the TestMain token
	// clear): a test binary — including hook-guard and re-exec contexts the
	// package guard cannot reach — must never write declaration files into
	// a real lane workdir unless the run explicitly opts in.
	if testing.Testing() && os.Getenv("SCHEDTAG_ALLOW_LIVE_FABRIC") != "1" {
		log.Printf("FABRIC-TAGFILE: decision=skip reason=test_binary project=%q tick=%q", project, tickID)
		return false
	}
	if reason := laneDeclarationSkipReason(workdir, project, tickID); reason != "" {
		log.Printf("FABRIC-TAGFILE: decision=skip reason=%s project=%q tick=%q", reason, project, tickID)
		return false
	}
	if laneDeclarationTracked(workdir) {
		// AC1: the declaration file must never live inside a git tracked
		// path of any repo. The probe checks the repo that contains workdir
		// (at any depth); refusing here also keeps a repo that TRACKS the
		// filename from having its committed content silently overwritten.
		log.Printf("FABRIC-TAGFILE: decision=skip reason=tracked_path project=%q tick=%q path=%q",
			project, tickID, filepath.Join(workdir, laneDeclarationFilename))
		return false
	}
	if err := writeLaneDeclarationFileAtomic(workdir, laneDeclarationContent(project, tickID)); err != nil {
		log.Printf("FABRIC-TAGFILE: decision=skip reason=write_error project=%q tick=%q error=%v", project, tickID, err)
		return false
	}
	log.Printf("FABRIC-TAGFILE: decision=success project=%q tick=%q path=%q",
		project, tickID, filepath.Join(workdir, laneDeclarationFilename))
	return true
}

// laneDeclarationSkipReason reports a fail-closed skip reason for the
// declaration-file write, or "" when the inputs are writable. A value must
// never split across file lines (newline characters would inject a second
// line) and the tick id doubles as the nonce.
func laneDeclarationSkipReason(workdir, project, tickID string) string {
	switch {
	case strings.TrimSpace(workdir) == "":
		return "missing_workdir"
	case strings.TrimSpace(project) == "" || strings.ContainsAny(project, "\n\r"):
		return "invalid_project"
	case !memoryFabricSessionIDPattern.MatchString(tickID):
		return "invalid_tick_id"
	}
	return ""
}

// laneDeclarationContent returns the declaration file body. Lines are
// KEY=VALUE (the declaration-file wire form; comma-joined segments are the
// MEMORY_FABRIC_TAGS env wire form). The first four keys are the lane born
// tag; nonce=<tickID> is the single-use keying the consumer dedupes on.
func laneDeclarationContent(project, tickID string) string {
	var b strings.Builder
	b.WriteString("project=" + project + "\n")
	b.WriteString("mode=lane\n")
	b.WriteString("grade=declared\n")
	b.WriteString("nonce=" + tickID + "\n")
	return b.String()
}

// laneDeclarationTracked reports whether the declaration filename is a
// TRACKED path of the repo containing workdir. Anything git cannot answer
// (no repo, no git binary, probe timeout) reads as untracked: writing an
// untracked dotfile is harmless, while refusing the write there would fail
// the feature everywhere git is simply absent.
func laneDeclarationTracked(workdir string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), gitTrackedProbeTimeout)
	defer cancel()
	return exec.CommandContext(ctx, "git", "-C", workdir,
		"ls-files", "--error-unmatch", "--", laneDeclarationFilename).Run() == nil
}

// writeLaneDeclarationFileAtomic replaces the declaration file in one rename
// so a consumer never reads a half-written body: the temp file is created
// 0600 (declaration material — same rule as the plugin's pending nonce),
// filled, closed, then renamed over the target.
func writeLaneDeclarationFileAtomic(workdir, content string) error {
	tmp, err := os.CreateTemp(workdir, laneDeclarationFilename+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp in %s: %w", workdir, err)
	}
	tmpName := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write declaration content: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close declaration temp: %w", err)
	}
	target := filepath.Join(workdir, laneDeclarationFilename)
	if err := os.Rename(tmpName, target); err != nil {
		return fmt.Errorf("rename declaration into place: %w", err)
	}
	renamed = true
	return nil
}
