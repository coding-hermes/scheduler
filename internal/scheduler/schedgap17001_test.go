package scheduler

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// SCHED-GAP-17001: a board row longer than the scanner's per-line cap used to
// stop the scan early. The partial count then read as open==0, which maps onto
// DryReasonEmptyBoard — an IDLE tick over real pending work.
//
// Two arms:
//
//	RED   — one pass at the old 1 MiB cap reports a token-too-long error and an
//	        incomplete count (the shape that produced the false IDLE).
//	GREEN — scanBoardDryEvidence retries with a larger cap, counts every row,
//	        and the dry reason is no longer EMPTY_BOARD.
func TestSCHEDGAP17001_TruncatedBoardReadNeverReportsIdle(t *testing.T) {
	dir := t.TempDir()
	boardDir := filepath.Join(dir, ".coding-hermes", "board")
	if err := os.MkdirAll(boardDir, 0o755); err != nil {
		t.Fatalf("mkdir board dir: %v", err)
	}

	// One structurally valid row whose single line is 2 MiB, plus two ordinary
	// pending rows after it. The oversized row is FIRST, so a scan that dies on
	// it reports zero rows at all — the worst case for an IDLE verdict.
	oversized := `{"id":"BIG-1","status":"pending","reasoning":"` + strings.Repeat("x", 2<<20) + `"}`
	rows := []string{
		oversized,
		`{"id":"REAL-1","status":"pending"}`,
		`{"id":"REAL-2","status":"pending"}`,
	}
	board := filepath.Join(boardDir, "tasks.jsonl")
	if err := os.WriteFile(board, []byte(strings.Join(rows, "\n")+"\n"), 0o644); err != nil {
		t.Fatalf("write board: %v", err)
	}

	// RED ARM — the old single pass at 1 MiB cannot read the board in full.
	partial, err := scanBoardDryEvidenceOnce(board, 1024*1024)
	if err == nil {
		t.Fatalf("RED ARM FAIL: the 1 MiB pass reported no error over a 2 MiB line "+
			"(open=%d pending=%d) — the test fixture no longer exercises truncation", partial.open, partial.pending)
	}
	if partial.open != 0 || partial.pending != 0 {
		t.Fatalf("RED ARM FAIL: the truncated pass reported open=%d pending=%d, expected 0/0 "+
			"(a partial count is what turns into a false IDLE)", partial.open, partial.pending)
	}
	if got := dryReasonFromBoardEvidence(partial); got != DryReasonEmptyBoard {
		t.Fatalf("RED ARM FAIL: truncated evidence mapped to %q, expected %q — the false-IDLE shape is not reproduced",
			got, DryReasonEmptyBoard)
	}

	// GREEN ARM — the retrying scan reads every row and names real work.
	ev := boardDryEvidence(dir)
	if !ev.read {
		t.Fatalf("GREEN ARM FAIL: board reported as unread evidence gap")
	}
	if ev.open != len(rows) || ev.pending != len(rows) {
		t.Fatalf("GREEN ARM FAIL: open=%d pending=%d, want open=%d pending=%d — the scan truncated",
			ev.open, ev.pending, len(rows), len(rows))
	}
	if got := dryReasonFromBoardEvidence(ev); got == DryReasonEmptyBoard {
		t.Fatalf("GREEN ARM FAIL: complete evidence still mapped to %q", got)
	}
}

// SCHED-GAP-17001 (gap arm): when the board genuinely cannot be read in full at
// any cap, the result must be an evidence gap (ok=false / read=false), never a
// silent zero. A directory named as the board file makes every read pass fail
// the same way a real I/O fault would.
func TestSCHEDGAP17001_UnreadableBoardIsEvidenceGapNotEmpty(t *testing.T) {
	dir := t.TempDir()
	notAFile := filepath.Join(dir, "tasks.jsonl")
	if err := os.Mkdir(notAFile, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if _, ok := scanBoardDryEvidence(notAFile); ok {
		t.Fatalf("unreadable board reported ok=true — a partial/undecodable read must be an evidence gap")
	}
}
