package main

// DOGFOOD-043 — regression guard pinning docs/reference/cli-tools.md's
// `cmd/scheduler-dispatch` section to the binary's own surface.
//
// The page drifts exactly when the CLI changes and the reference update does
// not land with it. These tests make that a suite failure instead of a
// follow-up doc bug:
//
//   1. TestDocsPageMatchesSchedulerDispatchHelp — the quoted usage stanza must
//      equal the binary's usage() output byte-for-byte (modulo the
//      host-specific --scheduler-id default both sides normalize), and every
//      flag/env name the binary registers must appear in the page's Flags and
//      Environment tables — in both directions.
//   2. TestDocsValidationTablePinsMeasuredOrderAndMessages — every refusal the
//      validation table documents must be produced by the real run() with the
//      documented exit code, and the table must keep the reply-target refusal
//      BEFORE lane-required / board-or-workdir-required / JSON-blob.
//   3. TestDocsDryRunExampleRunsCleanRC0 — the page's "Evidence before
//      action" command, extracted from the markdown itself, must build and run
//      rc=0 in a clean environment (no config file, no CRIER_*/SCHEDULER_*
//      variables): the fresh-checkout followability contract.
//
// Hermetic: no network, no relay, no bus, no database.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

const docsPath = "../../docs/reference/cli-tools.md"

// docsSchedulerDispatchSection returns the page's scheduler-dispatch section
// (from its "## " heading to the next "## " heading).
func docsSchedulerDispatchSection(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(docsPath)
	if err != nil {
		t.Fatalf("read docs page: %v", err)
	}
	page := string(raw)
	start := strings.Index(page, "## `cmd/scheduler-dispatch`")
	if start < 0 {
		t.Fatalf("%s no longer has a `cmd/scheduler-dispatch` section — update the guard", docsPath)
	}
	rest := page[start+len("## `cmd/scheduler-dispatch`"):]
	end := strings.Index(rest, "\n## `")
	if end < 0 {
		t.Fatalf("%s scheduler-dispatch section has no successor section", docsPath)
	}
	return page[start : start+len("## `cmd/scheduler-dispatch`")+end]
}

// binaryUsage renders the exact usage block the binary prints (same bytes as
// `scheduler-dispatch --help` on stderr, per the help path in run).
func binaryUsage() string {
	var buf bytes.Buffer
	usage(&buf)
	return buf.String()
}

// normalizeHostDefault masks the host-derived default on the --scheduler-id
// line (the only host-specific bytes in the block — disagreement item 2) so
// the comparison is stable across machines.
func normalizeHostDefault(block string) string {
	lines := strings.Split(block, "\n")
	out := make([]string, len(lines))
	re := regexp.MustCompile(`default [^)]*\)`)
	for i, line := range lines {
		if strings.Contains(line, "--scheduler-id") {
			line = re.ReplaceAllString(line, "default <host>)")
		}
		out[i] = line
	}
	return strings.Join(out, "\n")
}

// TestDocsPageMatchesSchedulerDispatchHelp pins the quoted usage stanza and
// the flags/env tables to the binary surface.
func TestDocsPageMatchesSchedulerDispatchHelp(t *testing.T) {
	section := docsSchedulerDispatchSection(t)
	got := normalizeHostDefault(binaryUsage())

	stanzaStart := strings.Index(section, "The usage stanza of that probe")
	if stanzaStart < 0 {
		t.Fatal("page no longer introduces the usage stanza — update the guard")
	}
	fence := strings.Index(section[stanzaStart:], "```")
	if fence < 0 {
		t.Fatal("usage stanza has no opening code fence")
	}
	rest := section[stanzaStart+fence+len("```"):]
	closeFence := strings.Index(rest, "\n```")
	if closeFence < 0 {
		t.Fatal("usage stanza has no closing code fence")
	}
	stanza := normalizeHostDefault(strings.TrimSpace(rest[:closeFence]))

	if stanza != strings.TrimSpace(got) {
		t.Fatalf("quoted usage stanza drifted from the binary's --help output:\n--- page ---\n%s\n--- binary ---\n%s", stanza, strings.TrimSpace(got))
	}

	// Flags: the binary's registered set must equal the page's flags-table set.
	wantFlags := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^  --([a-z][a-z0-9-]*)`).FindAllStringSubmatch(got, -1) {
		wantFlags[m[1]] = true
	}
	flagsTable := section[strings.Index(section, "### Flags"):strings.Index(section, "### Environment")]
	gotFlags := map[string]bool{}
	for _, m := range regexp.MustCompile("\\| `--([a-z][a-z0-9-]*)").FindAllStringSubmatch(flagsTable, -1) {
		gotFlags[m[1]] = true
	}
	for name := range wantFlags {
		if !gotFlags[name] {
			t.Errorf("binary registers --%s but the page's flags table does not document it", name)
		}
	}
	for name := range gotFlags {
		if !wantFlags[name] {
			t.Errorf("page documents --%s but the binary no longer registers it (stale reference row)", name)
		}
	}

	// Env: the help's env: line must equal the page's env table set.
	envLine := regexp.MustCompile(`(?m)^env: (.*)$`).FindStringSubmatch(got)
	if envLine == nil {
		t.Fatal("usage block has no env: line")
	}
	stripParens := regexp.MustCompile(`\([^)]*\)`)
	wantEnv := map[string]bool{}
	for _, name := range strings.Split(stripParens.ReplaceAllString(envLine[1], ""), ",") {
		if name = strings.TrimSpace(name); name != "" {
			wantEnv[name] = true
		}
	}
	envTable := section[strings.Index(section, "### Environment"):strings.Index(section, "### Config file")]
	gotEnv := map[string]bool{}
	for _, m := range regexp.MustCompile("\\| `([A-Z][A-Z0-9_]*)` \\|").FindAllStringSubmatch(envTable, -1) {
		gotEnv[m[1]] = true
	}
	for name := range wantEnv {
		if !gotEnv[name] {
			t.Errorf("help's env line lists %s but the page's environment table does not document it", name)
		}
	}
	for name := range gotEnv {
		if !wantEnv[name] {
			t.Errorf("page documents %s but the help's env line no longer lists it (stale reference row)", name)
		}
	}
}

// TestDocsValidationTablePinsMeasuredOrderAndMessages drives run() through
// every refusal the validation table documents and asserts the documented
// message and exit code, plus the measured ordering: the reply-target refusal
// precedes lane-required, board-or-workdir-required and the JSON-blob
// refusal, and the text-file checks precede the reply-target check.
func TestDocsValidationTablePinsMeasuredOrderAndMessages(t *testing.T) {
	section := docsSchedulerDispatchSection(t)
	table := section[strings.Index(section, "### Validation"):strings.Index(section, "### The `--dry-run` contract")]

	// The test process must not carry ambient configuration into the probe.
	t.Setenv("CRIER_REPLY_TO", "")
	t.Setenv("SCHEDULER_CONFIG", "")
	t.Setenv("CRIER_URL", "")

	const (
		replyMsg  = "scheduler-dispatch: reply target is required (--reply-to, CRIER_REPLY_TO, or [crier].reply_to)"
		laneMsg   = "scheduler-dispatch: bus: dispatch: lane is required"
		boardMsg  = "scheduler-dispatch: bus: dispatch: a board or workdir reference is required"
		jsonMsg   = "scheduler-dispatch: bus: dispatch: text is a JSON blob, not a directive"
		textMsg   = "scheduler-dispatch: --text and --text-file are mutually exclusive"
		configMsg = "scheduler-dispatch: config "
	)

	cases := []struct {
		name string
		env  string // CRIER_REPLY_TO value; "" = unset
		args []string
		want string
	}{
		{"no reply target", "", []string{"agent-7", "--lane", "docs", "--board", "b", "--dry-run"}, replyMsg},
		{"reply target precedes lane-required", "", []string{"agent-7", "--dry-run"}, replyMsg},
		{"lane required", "sched-inbox", []string{"agent-7", "--workdir", "/w", "--dry-run"}, laneMsg},
		{"board-or-workdir required", "sched-inbox", []string{"agent-7", "--lane", "docs", "--dry-run"}, boardMsg},
		{"JSON-blob directive", "sched-inbox", []string{"agent-7", "--lane", "docs", "--board", "b", "--text", `{"x":1}`, "--dry-run"}, jsonMsg},
		{"text checks precede the reply-target check", "", []string{"agent-7", "--lane", "docs", "--board", "b", "--text", "a", "--text-file", "/etc/hostname", "--dry-run"}, textMsg},
		{"broken config file", "", []string{"agent-7", "--lane", "docs", "--board", "b", "--config", "/tmp/dogfood-043-absent.toml", "--dry-run"}, configMsg},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CRIER_REPLY_TO", tc.env)
			var stdout, stderr bytes.Buffer
			if code := run(tc.args, &stdout, &stderr); code != 2 {
				t.Fatalf("exit %d, want 2\nstdout=%s\nstderr=%s", code, stdout.String(), stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.want) {
				t.Fatalf("stderr %q does not carry the documented message %q", stderr.String(), tc.want)
			}
			if !strings.Contains(table, tc.want) {
				t.Errorf("validation table does not document the measured message %q", tc.want)
			}
		})
	}

	// The table's documented ORDER must match the measured order: reply
	// target before lane, board-or-workdir and JSON blob; text checks before
	// the reply target.
	order := []string{textMsg, replyMsg, laneMsg, boardMsg, jsonMsg}
	last := -1
	for _, msg := range order {
		idx := strings.Index(table, msg)
		if idx < 0 {
			t.Fatalf("validation table lost the message %q", msg)
		}
		if idx <= last {
			t.Errorf("validation table order is wrong: %q must come after the previous row (documented order must match the measured order)", msg)
		}
		last = idx
	}
}

// TestDocsSynthesizedDirectivePinnedToMeasuredDryRun pins DOGFOOD-044: an
// absent directive is not an absent member. It reads the exact rendered form
// the page quotes, drives the CLI with CRIER_REPLY_TO set and neither
// directive flag, and requires the dry-run body's text_b64 to decode to that
// same string. It also asserts the page and the binary's --help both state the
// synthesis and neither repeats the old directive-less claim.
func TestDocsSynthesizedDirectivePinnedToMeasuredDryRun(t *testing.T) {
	section := docsSchedulerDispatchSection(t)
	usageText := binaryUsage()

	const want = `[Scheduler dispatch] Carry out lane "docs" using board "/srv/b" and workdir "".`
	if !strings.Contains(section, want) {
		t.Fatalf("page does not quote the synthesized directive %q", want)
	}

	for _, doc := range []struct {
		name string
		text string
	}{
		{"page", section},
		{"help", usageText},
	} {
		for _, stale := range []string{"no directive member", "bare envelope"} {
			if strings.Contains(doc.text, stale) {
				t.Errorf("%s still repeats the measured-false claim %q", doc.name, stale)
			}
		}
		for _, needed := range []string{
			"synthesizes",
			`[Scheduler dispatch] Carry out lane "<lane>" using`,
		} {
			if !strings.Contains(doc.text, needed) {
				t.Errorf("%s no longer states %q", doc.name, needed)
			}
		}
	}

	t.Setenv("CRIER_REPLY_TO", "sched-inbox")
	t.Setenv("SCHEDULER_CONFIG", "")
	t.Setenv("CRIER_URL", "")
	t.Setenv("SCHEDULER_ID", "")

	var stdout, stderr bytes.Buffer
	code := runAt([]string{
		"auger", "--lane", "docs", "--board", "/srv/b",
		"--corr-id", "0190a000-0000-7000-8000-000000000004", "--scheduler-id", "sched-docs", "--dry-run",
	}, &stdout, &stderr, func() time.Time { return time.Unix(0, 0) })
	if code != 0 {
		t.Fatalf("synthesized-directive dry run exit %d, want 0\nstderr=%s", code, stderr.String())
	}

	const marker = "body: "
	idx := strings.Index(stdout.String(), marker)
	if idx < 0 {
		t.Fatalf("dry-run output has no body: %q", stdout.String())
	}
	body := strings.TrimSpace(stdout.String()[idx+len(marker):])
	var req struct {
		Payload map[string]any `json:"payload"`
	}
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatalf("dry-run body is not JSON: %v (%s)", err, body)
	}
	if got := req.Payload["reply_to"]; got != "sched-inbox" {
		t.Fatalf("payload.reply_to = %v, want the CRIER_REPLY_TO value", got)
	}
	enc, ok := req.Payload["text_b64"].(string)
	if !ok {
		t.Fatalf("payload carries no text_b64 member: %v", req.Payload)
	}
	decoded, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		t.Fatalf("text_b64 is not base64: %v", err)
	}
	if string(decoded) != want {
		t.Errorf("decoded synthesized directive = %q, want the page's quoted %q", decoded, want)
	}
	if _, leaked := req.Payload["text"]; leaked {
		t.Errorf("payload carries a plaintext text member alongside text_b64: %v", req.Payload)
	}
}

// TestDocsDryRunExampleRunsCleanRC0 is the fresh-checkout probe: it extracts
// the "Evidence before action" command from the page's own markdown, builds
// the binary, and runs that exact command with a clean environment (no HOME,
// no config, no CRIER_*/SCHEDULER_* variables), asserting rc=0. If the page's
// quoted command stops being followable, this fails.
func TestDocsDryRunExampleRunsCleanRC0(t *testing.T) {
	section := docsSchedulerDispatchSection(t)
	lines := strings.Split(section, "\n")
	marker := -1
	for i, line := range lines {
		if strings.HasPrefix(line, "# 1. Evidence before action") {
			marker = i
			break
		}
	}
	if marker < 0 {
		t.Fatal("page no longer has the '# 1. Evidence before action' probe — update the guard")
	}
	var cmdLines []string
	for _, line := range lines[marker+1:] {
		if strings.TrimSpace(line) == "" {
			break
		}
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		// Strip the shell's continuation marker before joining, or it rides
		// into argv as a positional token.
		cmdLines = append(cmdLines, strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(line), "\\")))
	}
	if len(cmdLines) == 0 {
		t.Fatal("evidence-before-action comment is not followed by a command")
	}
	quoted := strings.Join(cmdLines, " ")
	for _, token := range []string{"--dry-run", "--reply-to", "--lane", "--board"} {
		if !strings.Contains(quoted, token) {
			t.Fatalf("quoted probe command %q lost %s (a mandatory reply target and a dry run are the fresh-checkout contract)", quoted, token)
		}
	}

	// Build the binary the page tells the reader to build.
	bin := filepath.Join(t.TempDir(), "scheduler-dispatch")
	build := exec.Command("go", "build", "-o", bin, "./cmd/scheduler-dispatch")
	build.Dir = "../.."
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build the page's binary: %v\n%s", err, out)
	}

	// The directive file the page references, at a path this test owns.
	directive := filepath.Join(t.TempDir(), "directive.txt")
	if err := os.WriteFile(directive, []byte("read the board, pick the top open row, work it\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	argv := strings.Fields(quoted)
	for i, token := range argv {
		switch token {
		case "/tmp/scheduler-dispatch":
			argv[i] = bin
		case "/tmp/directive.txt":
			argv[i] = directive
		}
	}

	probe := exec.Command(argv[0], argv[1:]...)
	probe.Env = []string{"PATH=" + os.Getenv("PATH")} // clean: no HOME, no config, no CRIER_*/SCHEDULER_*
	out, err := probe.Output()
	if err != nil {
		t.Fatalf("the page's quoted dry-run command failed in a clean environment: %v\n%s", err, out)
	}
	stdout := string(out)
	if !strings.Contains(stdout, "DRY RUN (nothing sent)") {
		t.Errorf("probe stdout misses the dry-run banner:\n%s", stdout)
	}
	if !strings.Contains(stdout, `"reply_to":"sched-inbox"`) {
		t.Errorf("probe body misses the reply target from --reply-to:\n%s", stdout)
	}
}
