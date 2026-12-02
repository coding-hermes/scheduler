package main

// DOGFOOD-041 — `--verify-board` must refuse a torn or malformed JSONL board.
//
// The defect: the CI board gate ran only BoardClosureViolations, whose
// lenient reader deliberately skips malformed lines (the live tick gate must
// not fail a tick over a legacy bad line — SCHED-GAP-085/-163). A torn final
// record or an injected non-JSON line therefore fell through the skip and the
// gate exited 0: a damaged board PASSED CI.
//
// The fix adds scheduler.VerifyBoardJSONL, a strict structural pass the CLI
// gate runs first. Two layers of control live here:
//
//   - TestVerifyBoardJSONL — table-driven, in-process: every acceptance
//     shape (valid fixture, torn copy, malformed line, blank interior line,
//     unterminated final record) plus the boundary cases that define the
//     strictness contract.
//   - TestVerifyBoardCLIRefusesDamagedBoards — builds the real binary and
//     runs the three acceptance invocations, asserting EXIT CODES and the
//     line-numbered refusal text. Under the pre-fix wiring both damaged
//     copies exited 0, so this test's first failing assertion is the exit
//     code (the refusal is what fails the run — not a compile error).

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/coding-hermes/scheduler/internal/scheduler"
)

// fixtureBoardPath is the board CI verifies (ops/ci-fixture-board.jsonl).
// Tests run with cwd = cmd/schedulerd, so the repo root is two levels up.
func fixtureBoardPath(t *testing.T) string {
	t.Helper()
	path := filepath.Join("..", "..", "ops", "ci-fixture-board.jsonl")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("fixture board missing at %s: %v", path, err)
	}
	return path
}

// TestVerifyBoardJSONL drives the strict verifier over the acceptance
// shapes and the boundary cases that define its contract.
func TestVerifyBoardJSONL(t *testing.T) {
	const (
		rowA = `{"id":"A","status":"pending"}`
		rowB = `{"id":"B","status":"complete","worker_status":"complete","completed_at":"2026-09-18 12:00:00","commit_hash":"deadbeef"}`
	)

	// Torn copy of the real CI fixture: exactly the acceptance recipe
	// (`head -c 120 ops/ci-fixture-board.jsonl`) — line 1 is 285 bytes, so
	// byte 120 lands mid-record with no trailing newline.
	fixture, err := os.ReadFile(fixtureBoardPath(t))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	if len(fixture) <= 120 {
		t.Fatalf("premise failed: fixture is %d bytes; the 120-byte cut must land inside it", len(fixture))
	}
	torn := fixture[:120]
	if torn[len(torn)-1] == '\n' {
		t.Fatalf("premise failed: the 120-byte cut ends on a newline; it must cut a record mid-way")
	}

	cases := []struct {
		name    string
		content string // written to a temp tasks.jsonl; unused when path != ""
		path    string // optional explicit path (fixture / missing file)
		wantErr []string
	}{
		{
			name:    "valid fixture passes",
			path:    fixtureBoardPath(t),
			wantErr: nil,
		},
		{
			name:    "valid records with trailing newline pass",
			content: rowA + "\n" + rowB + "\n",
			wantErr: nil,
		},
		{
			name:    "empty file is a valid empty board",
			content: "",
			wantErr: nil,
		},
		{
			name:    "torn copy of the CI fixture is refused with line and truncation",
			content: string(torn),
			wantErr: []string{"line 1", "unterminated final record", "torn or truncated write", "unexpected end of JSON input"},
		},
		{
			name:    "malformed injected line is refused with its line number",
			content: rowA + "\n" + rowB + "\n" + "{not json\n",
			wantErr: []string{"line 3", "invalid JSON", "invalid character 'n'"},
		},
		{
			name:    "malformed line at position one is refused",
			content: "this is not json\n",
			wantErr: []string{"line 1", "invalid JSON"},
		},
		{
			name:    "blank interior line is refused",
			content: rowA + "\n\n" + rowB + "\n",
			wantErr: []string{"line 2", "blank line inside board records"},
		},
		{
			name:    "whitespace-only interior line is refused",
			content: rowA + "\n   \n" + rowB + "\n",
			wantErr: []string{"line 2", "blank line inside board records"},
		},
		{
			name:    "two trailing newlines are refused",
			content: rowA + "\n\n",
			wantErr: []string{"line 2", "blank line inside board records"},
		},
		{
			name:    "lone newline is one blank record",
			content: "\n",
			wantErr: []string{"line 1", "blank line inside board records"},
		},
		{
			name:    "complete final record without trailing newline is refused as unterminated",
			content: rowA + "\n" + rowB, // parses, but the write was not terminated
			wantErr: []string{"line 2", "unterminated final record"},
		},
		{
			name:    "json array is not a board record",
			content: "[1,2]\n",
			wantErr: []string{"line 1", "invalid JSON"},
		},
		{
			name:    "json null is not a board record",
			content: "null\n",
			wantErr: []string{"line 1", "invalid JSON", "not a JSON object"},
		},
		{
			name:    "missing file errors",
			path:    filepath.Join(t.TempDir(), "missing.jsonl"),
			wantErr: []string{"missing.jsonl"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.path
			if path == "" {
				path = filepath.Join(t.TempDir(), "tasks.jsonl")
				if err := os.WriteFile(path, []byte(tc.content), 0o644); err != nil {
					t.Fatalf("WriteFile: %v", err)
				}
			}
			err := scheduler.VerifyBoardJSONL(path)
			if len(tc.wantErr) == 0 {
				if err != nil {
					t.Fatalf("VerifyBoardJSONL(%s) = %v, want nil", tc.name, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("VerifyBoardJSONL(%s) = nil, want a refusal — a damaged board must never pass the gate", tc.name)
			}
			for _, want := range tc.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("refusal for %s = %q, want it to contain %q", tc.name, err.Error(), want)
				}
			}
		})
	}
}

// verifyBoardChildEnv builds the subprocess environment: SCHEDULER_* knobs
// dropped (the gate reads nothing from them, and an ambient bad value — e.g.
// an unparseable SCHEDULER_TIME_MODE — would fail the child before the
// verify-board branch runs) and HOME pointed at a scratch dir so no run can
// touch the real ~/.hermes tree.
func verifyBoardChildEnv(t *testing.T, fakeHome string) []string {
	t.Helper()
	env := make([]string, 0, len(os.Environ())+1)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "SCHEDULER_") || strings.HasPrefix(kv, "HOME=") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "HOME="+fakeHome)
}

// runVerifyBoard executes the built binary's --verify-board gate and returns
// the exit code plus combined stdout/stderr.
func runVerifyBoard(t *testing.T, bin, boardPath string) (int, string) {
	t.Helper()
	cmd := exec.Command(bin, "--verify-board", boardPath)
	cmd.Env = verifyBoardChildEnv(t, t.TempDir())
	out, err := cmd.CombinedOutput()
	if err == nil {
		return 0, string(out)
	}
	if exitErr, ok := err.(*exec.ExitError); ok {
		return exitErr.ExitCode(), string(out)
	}
	t.Fatalf("run %s --verify-board %s: %v\n%s", bin, boardPath, err, out)
	return -1, ""
}

// TestVerifyBoardCLIRefusesDamagedBoards is the end-to-end gate contract:
// the acceptance invocations from DOGFOOD-041, on the real binary.
//
// Negative control: against the pre-fix wiring (no VerifyBoardJSONL call in
// main.go) the torn and malformed copies both exit 0, so the assertions
// below fail on the exit code with the child's output attached — the refusal
// is what makes this red, not a compile error.
func TestVerifyBoardCLIRefusesDamagedBoards(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the real binary; skipped in -short")
	}

	dir := t.TempDir()
	bin := filepath.Join(dir, "schedulerd-under-test")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	valid := fixtureBoardPath(t)

	// Torn copy — the acceptance recipe: cp fixture; head -c 120.
	fixture, err := os.ReadFile(valid)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	torn := filepath.Join(dir, "torn.jsonl")
	if err := os.WriteFile(torn, fixture[:120], 0o644); err != nil {
		t.Fatalf("write torn copy: %v", err)
	}

	// Malformed copy — cp fixture; printf '{not json\n' >>.
	malformed := filepath.Join(dir, "malformed.jsonl")
	if err := os.WriteFile(malformed, append(append([]byte(nil), fixture...), []byte("{not json\n")...), 0o644); err != nil {
		t.Fatalf("write malformed copy: %v", err)
	}

	t.Run("valid fixture exits 0", func(t *testing.T) {
		code, out := runVerifyBoard(t, bin, valid)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 for the CI fixture\n%s", code, out)
		}
		if !strings.Contains(out, "VERIFY-BOARD OK") {
			t.Fatalf("output = %q, want the VERIFY-BOARD OK line", out)
		}
	})

	t.Run("torn copy is refused with line and truncation", func(t *testing.T) {
		code, out := runVerifyBoard(t, bin, torn)
		if code == 0 {
			t.Fatalf("exit code = 0 for the TORN copy — a damaged board passed the gate (pre-DOGFOOD-041 behaviour)\n%s", out)
		}
		for _, want := range []string{"VERIFY-BOARD FAILED", "line 1", "unterminated final record", "unexpected end of JSON input"} {
			if !strings.Contains(out, want) {
				t.Errorf("refusal output = %q, want it to contain %q", out, want)
			}
		}
	})

	t.Run("malformed copy is refused with its line number", func(t *testing.T) {
		code, out := runVerifyBoard(t, bin, malformed)
		if code == 0 {
			t.Fatalf("exit code = 0 for the MALFORMED copy — a damaged board passed the gate (pre-DOGFOOD-041 behaviour)\n%s", out)
		}
		for _, want := range []string{"VERIFY-BOARD FAILED", "line 3", "invalid JSON"} {
			if !strings.Contains(out, want) {
				t.Errorf("refusal output = %q, want it to contain %q", out, want)
			}
		}
	})
}
