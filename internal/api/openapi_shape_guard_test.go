package api

// DOC-37 — guard the current-shape numbers the reader pages state against the
// exact document the handler serves. The numbers are derived from the
// openapiSpec byte constant (the same bytes GET /api/v1/openapi.json writes),
// never hand-counted, so a route landing without the pages moving fails here.

import (
	"encoding/json"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const (
	wantPaths        = 60
	wantOperations   = 79
	wantSecurity     = 40
	wantSecMutating  = 35
	wantSecGatedRead = 5
)

var (
	reOpenAPIPaths   = regexp.MustCompile(`\|\s+\S?paths\S?\s+\|\s+\*\*(\d+)\*\*`)
	reOpenAPIOps     = regexp.MustCompile(`\| operations \| \*\*(\d+)\*\*`)
	reOpenAPISec     = regexp.MustCompile(`credential markers \| \*\*(\d+)\*\* operations.*?\((\d+) mutating \+ the (\d+) gated`)
	reGeneratedTools = regexp.MustCompile(`Generated (\d+) MCP tools`)
	reConsumerHeader = regexp.MustCompile(`(\d+) paths /\s+(\d+)\s+operations`)
	reConsumerTools  = regexp.MustCompile(`\*\*(\d+) MCP tools / (\d+) CLI verbs\*\*`)
	reWithholdCount  = regexp.MustCompile(`\*\*(\d+) marker-gated operations\*\*`)
	reWithholdSplit  = regexp.MustCompile(`the\s+(\d+) mutating ops \+ these \*\*(\d+) gated reads\*\*`)
	reScopeLine      = regexp.MustCompile(`now \*\*(\d+) paths / (\d+) operations / (\d+) generated tools\*\*`)
	reReleasesPaths  = regexp.MustCompile(`— (\d+) paths`)
	reReleasesNow    = regexp.MustCompile(`GAP-057\S*, (\d+) now\)`)
	// Residual present-tense statements outside the stripped historical blocks
	// (DOC-37 judge run 12bd61ae found these as unguarded stale numbers).
	reConsumer29Visible = regexp.MustCompile(`All (\d+) are visible`)
	reConsumerCurrentN  = regexp.MustCompile(`of the current (\d+) markers`)
	reOpenAPIRenameN    = regexp.MustCompile(`rename of (\d+) ids`)
	reScopeMeasuredThen = regexp.MustCompile(`(\d+) measured at this row, (\d+) now`)
	reScopeNumberToday  = regexp.MustCompile(`the number is \*\*(\d+)\*\* today`)
	reScopeOpenOf       = regexp.MustCompile(`(\d+) of (\d+) served operations are open`)
)

type specShape struct {
	paths, operations, security, mutating, gatedGet int
}

func deriveShape(t *testing.T) specShape {
	t.Helper()
	var doc struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(openapiSpec, &doc); err != nil {
		t.Fatalf("openapiSpec does not parse as JSON: %v", err)
	}
	shape := specShape{paths: len(doc.Paths)}
	methods := map[string]bool{"get": true, "post": true, "put": true, "patch": true, "delete": true, "head": true, "options": true, "trace": true}
	for _, item := range doc.Paths {
		for method, raw := range item {
			if !methods[method] {
				continue
			}
			shape.operations++
			var op struct {
				Security []map[string][]string `json:"security"`
			}
			if err := json.Unmarshal(raw, &op); err != nil {
				t.Fatalf("operation %s does not parse: %v", method, err)
			}
			if len(op.Security) > 0 {
				shape.security++
				if method == "get" {
					shape.gatedGet++
				} else {
					shape.mutating++
				}
			}
		}
	}
	return shape
}

func readDoc(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v (run from internal/api)", path, err)
	}
	return string(b)
}

// stripLines removes 1-indexed inclusive line ranges so dated historical proof
// blocks are not scanned as current shape.
func stripLines(src string, ranges ...[2]int) string {
	lines := strings.Split(src, "\n")
	keep := make([]string, 0, len(lines))
	for i, line := range lines {
		n := i + 1
		drop := false
		for _, r := range ranges {
			if n >= r[0] && n <= r[1] {
				drop = true
				break
			}
		}
		if !drop {
			keep = append(keep, line)
		}
	}
	return strings.Join(keep, "\n")
}

func assertCapture(t *testing.T, page string, re *regexp.Regexp, src string, want ...int) {
	t.Helper()
	m := re.FindStringSubmatch(src)
	if m == nil {
		t.Fatalf("%s: current-shape statement not found (pattern %s) — the page wording changed; update this guard with the page", page, re.String())
	}
	for i, w := range want {
		got, err := strconv.Atoi(m[i+1])
		if err != nil {
			t.Fatalf("%s: capture %d not numeric: %v", page, i+1, err)
		}
		if got != w {
			t.Errorf("%s: states %d where the served openapiSpec derives %d (pattern %s) — update the page", page, got, w, re.String())
		}
	}
}

func TestServedOpenAPIShapeMatchesReaderPages(t *testing.T) {
	shape := deriveShape(t)

	if shape.paths != wantPaths {
		t.Fatalf("served openapiSpec has %d paths, guard expects %d — a route landed: update the pages AND these constants", shape.paths, wantPaths)
	}
	if shape.operations != wantOperations {
		t.Fatalf("served openapiSpec has %d operations, guard expects %d — update the pages AND these constants", shape.operations, wantOperations)
	}
	if shape.security != wantSecurity || shape.mutating != wantSecMutating || shape.gatedGet != wantSecGatedRead {
		t.Fatalf("served openapiSpec security shape = %d total (%d mutating + %d gated GET), guard expects %d (%d + %d)",
			shape.security, shape.mutating, shape.gatedGet, wantSecurity, wantSecMutating, wantSecGatedRead)
	}

	// docs/reference/openapi.md — the shape table
	openapiDoc := readDoc(t, "../../docs/reference/openapi.md")
	assertCapture(t, "docs/reference/openapi.md paths row", reOpenAPIPaths, openapiDoc, wantPaths)
	assertCapture(t, "docs/reference/openapi.md operations row", reOpenAPIOps, openapiDoc, wantOperations)
	assertCapture(t, "docs/reference/openapi.md credential markers row", reOpenAPISec,
		openapiDoc, wantSecurity, wantSecMutating, wantSecGatedRead)
	if !strings.Contains(openapiDoc, "openapiSpec") || !strings.Contains(openapiDoc, "derived from the") {
		t.Errorf("docs/reference/openapi.md: the 'Current shape' line must name its derivation (the openapiSpec byte constant), not a stale measurement date")
	}
	for _, m := range reGeneratedTools.FindAllStringSubmatch(openapiDoc, -1) {
		if m[1] != strconv.Itoa(wantOperations) {
			t.Errorf("docs/reference/openapi.md: verify block expects 'Generated %s MCP tools' where the spec has %d operations", m[1], wantOperations)
		}
	}

	// docs/reference/muster-consumer.md — strip the frozen 2026-10-16/17 proof block (lines 140-200)
	consumer := stripLines(readDoc(t, "../../docs/reference/muster-consumer.md"), [2]int{140, 200})
	assertCapture(t, "docs/reference/muster-consumer.md header", reConsumerHeader, consumer, wantPaths, wantOperations)
	assertCapture(t, "docs/reference/muster-consumer.md tool/verb count", reConsumerTools, consumer, wantOperations, wantOperations)
	assertCapture(t, "docs/reference/muster-consumer.md withholder count", reWithholdCount, consumer, wantSecurity)
	assertCapture(t, "docs/reference/muster-consumer.md withholder split", reWithholdSplit, consumer, wantSecMutating, wantSecGatedRead)
	for _, m := range reGeneratedTools.FindAllStringSubmatch(consumer, -1) {
		if m[1] != strconv.Itoa(wantOperations) {
			t.Errorf("docs/reference/muster-consumer.md: states 'Generated %s MCP tools' where the spec has %d operations", m[1], wantOperations)
		}
	}

	// docs/muster-scope.md — the "now ..." current-shape line
	scope := stripLines(readDoc(t, "../../docs/muster-scope.md"), [2]int{26, 37}, [2]int{516, 517})
	assertCapture(t, "docs/muster-scope.md update line", reScopeLine, scope, wantPaths, wantOperations, wantOperations)

	// docs/releases.md — semver policy reading (unique "— N paths" / "GAP-057 ... N now)" statements)
	releases := readDoc(t, "../../docs/releases.md")
	if ms := reReleasesPaths.FindAllStringSubmatch(releases, -1); len(ms) != 1 {
		t.Fatalf("docs/releases.md: expected exactly one current-shape path reading, found %d", len(ms))
	}
	assertCapture(t, "docs/releases.md semver path count", reReleasesPaths, releases, wantPaths)
	assertCapture(t, "docs/releases.md path-count reading", reReleasesNow, releases, wantPaths)

	// Residual present-tense statements the first pass missed (judge run 12bd61ae).
	assertCapture(t, "docs/reference/muster-consumer.md 'All N are visible'", reConsumer29Visible, consumer, wantSecurity)
	assertCapture(t, "docs/reference/muster-consumer.md 'of the current N markers'", reConsumerCurrentN, consumer, wantSecurity)
	assertCapture(t, "docs/reference/openapi.md 'rename of N ids'", reOpenAPIRenameN, openapiDoc, wantOperations)
	assertCapture(t, "docs/muster-scope.md measured-then/now", reScopeMeasuredThen, scope, 54, wantOperations)
	assertCapture(t, "docs/muster-scope.md 'the number is N today'", reScopeNumberToday, scope, wantOperations)
	openOps := wantOperations - wantSecurity
	for _, m := range reScopeOpenOf.FindAllStringSubmatch(scope, -1) {
		if m[1] != strconv.Itoa(openOps) || m[2] != strconv.Itoa(wantOperations) {
			t.Errorf("docs/muster-scope.md: states '%s of %s served operations are open' where the served spec has %d open of %d", m[1], m[2], openOps, wantOperations)
		}
	}
}
