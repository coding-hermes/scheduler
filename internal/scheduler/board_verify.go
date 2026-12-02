package scheduler

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// VerifyBoardJSONL is the STRICT structural reader behind the
// `schedulerd --verify-board` CI gate (DOGFOOD-041): a damaged board must
// fail the gate with a named refusal instead of silently passing.
//
// The contract, in full:
//
//   - Every record is exactly one line containing one JSON object,
//     terminated by a '\n'.
//   - A file that ends with a single '\n' after its last record is well
//     formed; a completely empty (0-byte) file is a valid empty board.
//   - A final record NOT terminated by '\n' is refused as a torn or
//     truncated write, even when its JSON happens to parse — a complete
//     board file always ends with a newline, so a missing one means the
//     write was cut short. When the cut also broke the JSON (the
//     `head -c N` shape) the refusal carries the underlying parse error.
//   - A blank (whitespace-only) line anywhere inside the records is
//     refused; only the single trailing newline at EOF is exempt. A lone
//     "\n" file is one blank record, not an empty board.
//   - A line whose JSON does not parse, or that is not a JSON object
//     (array, scalar, null), is refused with the underlying
//     encoding/json error.
//
// Refusals name the file path and the 1-based line number so a CI failure
// points at the exact damage:
//
//	<path>: line 1: unterminated final record (file does not end with a newline — torn or truncated write): unexpected end of JSON input
//	<path>: line 3: invalid JSON: invalid character 'n' looking for beginning of object key string
//	<path>: line 2: blank line inside board records (only a single trailing newline at EOF is allowed)
//
// This is deliberately stricter than BoardClosureViolations, the lenient
// reader the live tick gate uses (SpawnedTick.boardClosureGate): that gate
// must never fail a tick over a legacy malformed line, so it skips damage
// and flags via WARN events instead (SCHED-GAP-085/-163). The CI gate has
// no such constraint — its whole job is to refuse.
func VerifyBoardJSONL(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return nil // empty board: no records to verify
	}
	if data[len(data)-1] != '\n' {
		// Torn/truncated write: the final record was never terminated.
		// Parse it anyway so the refusal also carries the JSON error when
		// the cut landed mid-token.
		lineNo := 1 + strings.Count(string(data), "\n")
		last := data[bytes.LastIndexByte(data, '\n')+1:]
		if perr := parseBoardRecord(string(last)); perr != nil {
			return fmt.Errorf("%s: line %d: unterminated final record (file does not end with a newline — torn or truncated write): %v", path, lineNo, perr)
		}
		return fmt.Errorf("%s: line %d: unterminated final record (file does not end with a newline — torn or truncated write)", path, lineNo)
	}
	for i, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		lineNo := i + 1
		if strings.TrimSpace(line) == "" {
			return fmt.Errorf("%s: line %d: blank line inside board records (only a single trailing newline at EOF is allowed)", path, lineNo)
		}
		if perr := parseBoardRecord(line); perr != nil {
			return fmt.Errorf("%s: line %d: invalid JSON: %v", path, lineNo, perr)
		}
	}
	return nil
}

// parseBoardRecord verifies one board record parses as a JSON object. Board
// rows are objects; an array, scalar, or null record is refused the same as
// a syntax error.
func parseBoardRecord(line string) error {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(line), &obj); err != nil {
		return err
	}
	if obj == nil {
		return fmt.Errorf("record is not a JSON object (got null)")
	}
	return nil
}
