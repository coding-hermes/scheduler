package scheduler

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SCHED-GAP-17042 — capture-first gateway-hang diagnostics.
//
// The counterexample this row fixes: the 2026-11-24 18:14-18:17 gateway hang
// produced ZERO artifacts — no gateway log excerpt, no process snapshot, no
// record of what the in-flight /v1/responses request even was — because every
// existing watchdog (turn deadline, session silence) tears the tick down and
// the evidence window closes with it. Diagnosis after the fact is then a
// guessing game against a log that has moved on.
//
// Contract (the three acceptance artifacts, captured AT hang time — the
// no-progress detector snapshots BEFORE any restart/cancel, never after):
//
//  1. gateway-hang-<epoch>.log — the gateway log excerpt for the hang window
//     at >=DEBUG (every level is included; DEBUG is the lowest the gateway
//     emits), read from the gateway.log* family. The grep-on-the-window
//     acceptance runs against the SOURCE files (the artifact preserves the
//     window's lines verbatim).
//  2. gateway-hang-<epoch>.mem — a snapshot of the gateway process: RSS,
//     thread count, and (best-effort, Go gateways exposing pprof) goroutine
//     count. The file name embeds epoch seconds exactly as the row requires.
//  3. gateway-hang-<epoch>.req — the in-flight /v1/responses request dump:
//     route, lane/project, session key (the durable linkage id), gateway
//     session id when the header arrived, model/provider, and elapsed
//     seconds at hang onset.
//
// Capture is strictly best-effort: any failure inside is a WARN and can
// never mask the original tick failure (the capture sites run before a
// cancel/abort whose outcome the tick row records; a failed artifact write
// changes nothing about that verdict).
//
// Knob convention (the sibling-watchdog rule): OFF in the library —
// gatewayHangCaptureAfter() returns 0 until the daemon arms it
// (SetGatewayHangCaptureAfter, wired from env/TOML with a 3m default) — so
// embedding tests and unit suites keep byte-identical behavior and never
// write into the operator's real ~/.hermes/logs.
//
// The negative control (a slow-but-eventually-successful request must NOT
// capture) falls out of the detector's definition: the capture timer is
// reset by the SAME real-activity signal the SCHED-GAP-119 idle deadline
// uses — every real SSE event. Keepalive comments are deliberately not
// activity. A request showing progress inside every threshold window never
// trips; and a trip itself is only a snapshot — it never cancels, kills, or
// slows the request.

const (
	// DefaultGatewayHangCaptureAfter is the daemon-armed no-progress
	// threshold (the row's ">=3 minutes"): a gateway POST with no real
	// activity for this long snapshots the three artifacts before any
	// restart. The default turn deadline (30m) aborts 27m later, so the
	// capture always lands inside the hang window.
	DefaultGatewayHangCaptureAfter = 3 * time.Minute

	// envGatewayHangDir overrides the artifact directory (scratch drills:
	// point it at a temp dir so a drill never writes the live logs dir).
	// Default: $HOME/.hermes/logs (beside gateway.log).
	envGatewayHangDir = "SCHEDULER_GATEWAY_HANG_DIR"

	// envGatewayHangLog overrides the gateway log path whose gateway.log*
	// family the excerpt reads. Default: $HOME/.hermes/logs/gateway.log.
	envGatewayHangLog = "SCHEDULER_GATEWAY_LOG"

	// envGatewayHangPID overrides the gateway pid the .mem snapshot reads
	// (scratch drills on a scratch gateway process). Default: resolve the
	// pid listening on the gateway port via /proc (Linux).
	envGatewayHangPID = "SCHEDULER_GATEWAY_PID"

	// Artifact bounds. maxGatewayHangExcerptBytes caps one excerpt (the
	// head is dropped, the tail kept — the freshest lines are the hang
	// evidence); maxGatewayHangFallbackLines is the no-timestamp fallback
	// tail; gatewayHangArtifactKeep bounds the per-kind artifact count so
	// a hang storm cannot fill the disk.
	maxGatewayHangExcerptBytes   = 2 << 20 // 2 MiB
	maxGatewayHangFallbackLines  = 200
	gatewayHangArtifactKeep      = 50
	gatewayHangPprofProbeTimeout = time.Second
)

var (
	gatewayHangMu           sync.RWMutex
	gatewayHangAfterD       time.Duration // 0 = off (the library default)
	gatewayHangProjectByKey = make(map[string]string)
	// gatewayHangClk is the capture module's clock seam (SCHED-GAP-169):
	// the zero value reads as the wall clock, and the anti-rot guard's
	// single time choke point holds (no direct time.Now outside
	// internal/clock). Artifact timestamps are forensic wall-clock
	// records by design.
	gatewayHangClk clockSeam
)

// SetGatewayHangCaptureAfter arms the no-progress capture threshold (0 =
// off — the library default). Called once from main/loop wiring; last
// writer wins. Negative values are ignored as nonsensical.
func SetGatewayHangCaptureAfter(d time.Duration) {
	if d < 0 {
		return
	}
	gatewayHangMu.Lock()
	defer gatewayHangMu.Unlock()
	gatewayHangAfterD = d
}

// gatewayHangCaptureAfter returns the armed threshold (0 = capture off).
func gatewayHangCaptureAfter() time.Duration {
	gatewayHangMu.RLock()
	defer gatewayHangMu.RUnlock()
	return gatewayHangAfterD
}

// GatewayHangCaptureAfter returns the armed capture threshold (0 = off).
// Exported for the daemon's /api/v1/config snapshot so the ARMED value is
// introspectable like its sibling watchdog knobs.
func GatewayHangCaptureAfter() time.Duration {
	return gatewayHangCaptureAfter()
}

// registerGatewayHangContext records the lane/project owning an in-flight
// gateway tick so the stream-level detector (which only knows the session
// key) can name the project in the artifact. Called by sendTurn around the
// supervised POST; removed on every return path.
func registerGatewayHangContext(tickID, project string) {
	if tickID == "" {
		return
	}
	gatewayHangMu.Lock()
	defer gatewayHangMu.Unlock()
	gatewayHangProjectByKey[tickID] = project
}

// unregisterGatewayHangContext drops the in-flight registration.
func unregisterGatewayHangContext(tickID string) {
	if tickID == "" {
		return
	}
	gatewayHangMu.Lock()
	defer gatewayHangMu.Unlock()
	delete(gatewayHangProjectByKey, tickID)
}

// gatewayHangProjectFor resolves the registered project for one in-flight
// tick (empty when none — the artifact still ships).
func gatewayHangProjectFor(tickID string) string {
	gatewayHangMu.RLock()
	defer gatewayHangMu.RUnlock()
	return gatewayHangProjectByKey[tickID]
}

// gatewayHangSnapshot is one hang detector's observation of the in-flight
// request, at hang onset.
type gatewayHangSnapshot struct {
	Route       string // e.g. "/v1/responses"
	GatewayAddr string // client base URL (port → pid resolution)
	Project     string // lane/project
	TickID      string // the tick id = X-Hermes-Session-Key
	SessionKey  string // same value, named for the artifact
	SessionID   string // gateway X-Hermes-Session-Id when it arrived
	Model       string // last attempt's pair
	Provider    string
	StartedAt   time.Time     // POST start (or spawn instant)
	Elapsed     time.Duration // >0 overrides now-StartedAt (sim-clock sites)
	Events      int           // real SSE events observed so far
	Detector    string        // which no-progress detector tripped
}

// reportGatewayHang captures the three artifacts for one tripped no-progress
// window. Best-effort by contract: armed-off is a silent no-op, every write
// failure is a WARN, a panic is contained, and the caller's own failure path
// (the restart/cancel that follows) is never masked.
func reportGatewayHang(snap gatewayHangSnapshot) {
	if gatewayHangCaptureAfter() <= 0 {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("WARN: gateway-hang capture panicked (%v) — tick failure path unaffected", r)
		}
	}()

	dir := gatewayHangDir()
	if dir == "" {
		log.Printf("WARN: gateway-hang capture skipped: no artifact directory (HOME unset?)")
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Printf("WARN: gateway-hang capture: mkdir %s: %v", dir, err)
		return
	}
	now := gatewayHangClk.Get().Now()
	epoch := now.Unix()
	if snap.Elapsed <= 0 && !snap.StartedAt.IsZero() {
		snap.Elapsed = now.Sub(snap.StartedAt)
	}
	if snap.SessionKey == "" {
		snap.SessionKey = snap.TickID
	}

	written := 0
	// Order: the request dump first (cheapest, most diagnostic — the
	// artifact the restart forensics key on), then the log excerpt, then
	// the process snapshot LAST (its /proc scan and the optional pprof
	// probe are the slow steps and must never delay the other artifacts).
	reqPath, err := writeGatewayHangReqDump(dir, epoch, snap, now)
	if err != nil {
		log.Printf("WARN: gateway-hang request dump failed: %v", err)
	} else {
		written++
	}
	if _, err := writeGatewayHangLogExcerpt(dir, epoch, snap, now); err != nil {
		log.Printf("WARN: gateway-hang log excerpt failed: %v", err)
	} else {
		written++
	}
	memPath, err := writeGatewayHangMem(dir, epoch, snap)
	if err != nil {
		log.Printf("WARN: gateway-hang mem snapshot failed: %v", err)
	} else {
		written++
	}
	pruneGatewayHangArtifacts(dir)
	log.Printf("GATEWAY-HANG-CAPTURE: detector=%s project=%s tick=%s route=%s elapsed=%v events=%d epoch=%d artifacts=%d/3 mem=%s req=%s",
		snap.Detector, snap.Project, snap.TickID, snap.Route, snap.Elapsed.Round(time.Second),
		snap.Events, epoch, written, memPath, reqPath)
}

// gatewayHangDir resolves the artifact directory (scratch-drill env first).
func gatewayHangDir() string {
	if v := os.Getenv(envGatewayHangDir); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".hermes", "logs")
}

// gatewayHangLogBase resolves the gateway log path whose family the excerpt
// reads (scratch-drill env first).
func gatewayHangLogBase() string {
	if v := os.Getenv(envGatewayHangLog); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".hermes", "logs", "gateway.log")
}

// gatewayHangArtifactPath picks the artifact file name for one capture:
// gateway-hang-<epoch><suffix>, with a -N disambiguator when a previous
// capture landed in the same second.
func gatewayHangArtifactPath(dir string, epoch int64, suffix string) string {
	p := filepath.Join(dir, fmt.Sprintf("gateway-hang-%d%s", epoch, suffix))
	for n := 2; ; n++ {
		if _, err := os.Stat(p); err != nil {
			return p
		}
		p = filepath.Join(dir, fmt.Sprintf("gateway-hang-%d-%d%s", epoch, n, suffix))
	}
}

// ── Artifact 1: the gateway log excerpt ─────────────────────────────────────

// gatewayLogTimestampRe recognizes the leading timestamp of the gateway log
// family: Python logging ("2026-11-29 15:15:33,631"), Go log
// ("2026/11/29 15:15:33"), and RFC3339. Everything after is preserved
// verbatim, levels included (DEBUG is the lowest level — ">=DEBUG" means
// nothing is filtered out).
var (
	gatewayLogTimestampRe = regexp.MustCompile(`^(\d{4}[-/]\d{2}[-/]\d{2})[ T](\d{2}:\d{2}:\d{2})(?:[.,](\d{1,6}))?`)
	gatewayLogRFC3339Re   = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}`)
)

// gatewayLogLineTime parses one log line's leading timestamp. The gateway
// (Python logging) and scheduler (Go log) stamp LOCAL time without a zone,
// so parsed times are resolved in time.Local to compare against the window
// honestly. ok=false for unparseable lines (they are preserved by the
// fallback tail, never silently dropped on their own).
func gatewayLogLineTime(line string) (time.Time, bool) {
	if m := gatewayLogTimestampRe.FindStringSubmatch(line); m != nil {
		date := strings.ReplaceAll(m[1], "/", "-")
		frac := m[3]
		for len(frac) < 6 { // normalize to microseconds
			frac += "0"
		}
		stamp := date + " " + m[2]
		layout := "2006-01-02 15:04:05"
		if frac != "" && m[3] != "" {
			stamp += "." + frac
			layout += ".000000"
		}
		t, err := time.ParseInLocation(layout, stamp, time.Local)
		if err != nil {
			return time.Time{}, false
		}
		return t, true
	}
	if gatewayLogRFC3339Re.MatchString(line) {
		// Take the token up to the first space (the zone may carry one).
		token := line
		if i := strings.IndexByte(line, ' '); i > 0 {
			token = line[:i]
		}
		t, err := time.Parse(time.RFC3339, token)
		if err != nil {
			return time.Time{}, false
		}
		return t, true
	}
	return time.Time{}, false
}

// gatewayHangLogPaths lists the gateway.log family to read, oldest first
// (mtime order), so the excerpt is chronological. The plain file and its
// rotated siblings (.N and .gz) are all read — a rotation mid-hang must not
// orphan the window's early lines.
func gatewayHangLogPaths() []string {
	base := gatewayHangLogBase()
	if base == "" {
		return nil
	}
	paths := []string{}
	if fi, err := os.Stat(base); err == nil && !fi.IsDir() {
		paths = append(paths, base)
	}
	matches, _ := filepath.Glob(base + ".*")
	sort.Slice(matches, func(i, j int) bool {
		fi, erri := os.Stat(matches[i])
		fj, errj := os.Stat(matches[j])
		if erri != nil || errj != nil {
			return matches[i] < matches[j]
		}
		return fi.ModTime().Before(fj.ModTime())
	})
	return append(paths, matches...)
}

// openMaybeGzip opens p, transparently decompressing a .gz sibling.
func openMaybeGzip(p string) (io.ReadCloser, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(p, ".gz") {
		gz, gerr := gzip.NewReader(bufio.NewReaderSize(f, 64<<10))
		if gerr != nil {
			f.Close()
			return nil, gerr
		}
		return readCloserPair{gz, f}, nil
	}
	return f, nil
}

type readCloserPair struct {
	r io.ReadCloser
	c io.Closer
}

func (p readCloserPair) Read(b []byte) (int, error) { return p.r.Read(b) }
func (p readCloserPair) Close() error {
	cerr := p.r.Close()
	if err := p.c.Close(); err != nil && cerr == nil {
		cerr = err
	}
	return cerr
}

// writeGatewayHangLogExcerpt writes artifact 1: the in-window gateway log
// lines (all levels — DEBUG included), bounded, chronological. The window
// opens at the POST start (or one threshold before the capture instant,
// whichever is earlier) and closes at the capture instant. When NO line in
// the family parses into the window (an unexpected log format), the newest
// file's tail ships with a loud NOTE header instead of an empty artifact —
// the excerpt must never be vacuous.
func writeGatewayHangLogExcerpt(dir string, epoch int64, snap gatewayHangSnapshot, now time.Time) (string, error) {
	windowStart := now.Add(-gatewayHangCaptureAfter())
	if !snap.StartedAt.IsZero() && snap.StartedAt.Before(windowStart) {
		windowStart = snap.StartedAt
	}
	windowEnd := now

	var buf bytes.Buffer
	fmt.Fprintf(&buf, "GATEWAY-HANG LOG EXCERPT (SCHED-GAP-17042 artifact 1)\n")
	fmt.Fprintf(&buf, "captured_at=%s epoch=%d\n", now.Format(time.RFC3339Nano), epoch)
	fmt.Fprintf(&buf, "window_start=%s window_end=%s (local time)\n", windowStart.Format(time.RFC3339Nano), windowEnd.Format(time.RFC3339Nano))
	fmt.Fprintf(&buf, "level_filter=none (DEBUG and above included)\n")
	fmt.Fprintf(&buf, "detector=%s tick=%s project=%s\n", snap.Detector, snap.TickID, snap.Project)
	fmt.Fprintf(&buf, "source_family=%s\n", gatewayHangLogBase())

	linesIn := 0
	var window bytes.Buffer
	for _, p := range gatewayHangLogPaths() {
		rc, err := openMaybeGzip(p)
		if err != nil {
			fmt.Fprintf(&buf, "NOTE: unreadable source %s: %v\n", p, err)
			continue
		}
		scanner := bufio.NewScanner(rc)
		scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for scanner.Scan() {
			line := scanner.Text()
			t, ok := gatewayLogLineTime(line)
			if !ok {
				continue
			}
			if t.Before(windowStart) || t.After(windowEnd) {
				continue
			}
			fmt.Fprintln(&window, line)
			linesIn++
		}
		scannerErr := scanner.Err()
		_ = rc.Close()
		if scannerErr != nil {
			fmt.Fprintf(&buf, "NOTE: read error on %s: %v\n", p, scannerErr)
		}
	}
	if linesIn == 0 {
		fmt.Fprintf(&buf, "NOTE: no timestamped line parsed into the window from the gateway.log* family — shipping the newest file's last %d lines verbatim\n", maxGatewayHangFallbackLines)
		buf.Write(tailLines(gatewayHangLogPaths(), maxGatewayHangFallbackLines))
	} else {
		fmt.Fprintf(&buf, "lines_in_window=%d\n\n", linesIn)
		buf.Write(boundedTail(&window, maxGatewayHangExcerptBytes))
	}

	path := gatewayHangArtifactPath(dir, epoch, ".log")
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		return "", err
	}
	return path, nil
}

// tailLines returns the last n lines of the NEWEST file in paths (the
// fallback keeps evidence when timestamps are unparseable).
func tailLines(paths []string, n int) []byte {
	if len(paths) == 0 {
		return []byte("(no gateway log source found)\n")
	}
	newest := paths[len(paths)-1]
	rc, err := openMaybeGzip(newest)
	if err != nil {
		return []byte(fmt.Sprintf("(unreadable %s: %v)\n", newest, err))
	}
	defer func() { _ = rc.Close() }()
	var all bytes.Buffer
	scanner := bufio.NewScanner(rc)
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for scanner.Scan() {
		fmt.Fprintln(&all, scanner.Text())
	}
	return boundedTail(&all, maxGatewayHangExcerptBytes)
}

// boundedTail keeps the LAST max bytes of buf (the freshest evidence),
// resuming at a line boundary.
func boundedTail(buf *bytes.Buffer, max int) []byte {
	s := buf.String()
	if len(s) <= max {
		return []byte(s)
	}
	tail := s[len(s)-max:]
	if i := strings.IndexByte(tail, '\n'); i >= 0 {
		tail = tail[i+1:]
	}
	return []byte("(head truncated to the last " + strconv.Itoa(max) + " bytes)\n" + tail)
}

// ── Artifact 2: the gateway process memory snapshot ─────────────────────────

// gatewayHangPID resolves the gateway process id: the env override first
// (scratch drills), else the pid LISTENING on the gateway port via /proc
// (Linux). 0 = unresolved (the artifact still ships, with the reason).
func gatewayHangPID(gatewayAddr string) int {
	if v := os.Getenv(envGatewayHangPID); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
		log.Printf("WARN: %s=%q unparseable — falling back to port resolution", envGatewayHangPID, v)
	}
	return pidListeningOnAddr(gatewayAddr)
}

// pidListeningOnAddr finds the process with a LISTEN socket on addr's port
// by walking /proc/net/tcp{,6} inodes → /proc/*/fd links. Linux-only;
// anything else (or a non-tcp addr) returns 0.
func pidListeningOnAddr(gatewayAddr string) int {
	if runtime.GOOS != "linux" || gatewayAddr == "" {
		return 0
	}
	u, err := url.Parse(gatewayAddr)
	if err != nil {
		return 0
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port <= 0 || port > 65535 {
		return 0
	}
	inode := listeningInodeForPort(port)
	if inode == "" {
		return 0
	}
	return pidForSocketInode(inode)
}

// listeningInodeForPort reads /proc/net/tcp and /proc/net/tcp6 for the
// socket inode of a LISTENING (state 0A) socket on the given port.
func listeningInodeForPort(port int) string {
	for _, table := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		data, err := os.ReadFile(table)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(data), "\n")[1:] {
			f := strings.Fields(line)
			if len(f) < 10 {
				continue
			}
			if f[3] != "0A" { // TCP_LISTEN
				continue
			}
			local := strings.Split(f[1], ":")
			if len(local) != 2 {
				continue
			}
			p, err := strconv.ParseInt(local[1], 16, 32)
			if err != nil || int(p) != port {
				continue
			}
			return f[9]
		}
	}
	return ""
}

// pidForSocketInode scans /proc/<pid>/fd/* for a socket:[<inode>] link.
func pidForSocketInode(inode string) int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == 0 {
			continue // not a pid dir
		}
		fdDir := filepath.Join("/proc", e.Name(), "fd")
		fds, err := os.ReadDir(fdDir)
		if err != nil {
			continue
		}
		for _, fd := range fds {
			link, err := os.Readlink(filepath.Join(fdDir, fd.Name()))
			if err != nil {
				continue
			}
			if link == "socket:["+inode+"]" {
				return pid
			}
		}
	}
	return 0
}

// procStatusField reads one key from /proc/<pid>/status.
func procStatusField(pid int, key string) string {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		if v, ok := strings.CutPrefix(line, key+":"); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// parseKb parses a "/proc/status" size value like "1234 kB".
func parseKb(v string) int64 {
	f := strings.Fields(v)
	if len(f) == 0 {
		return 0
	}
	n, err := strconv.ParseInt(f[0], 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// goroutineCountFromPprof best-effort probes a Go gateway's pprof endpoint
// for the live goroutine count. Any failure is silent (the field ships as
// unknown) — the gateway may be Python, in which case threads is the count.
func goroutineCountFromPprof(gatewayAddr string) (int, bool) {
	if gatewayAddr == "" {
		return 0, false
	}
	client := &http.Client{Timeout: gatewayHangPprofProbeTimeout}
	resp, err := client.Get(strings.TrimRight(gatewayAddr, "/") + "/debug/pprof/goroutine/?debug=1")
	if err != nil {
		return 0, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return 0, false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return 0, false
	}
	m := regexp.MustCompile(`goroutine profile: total (\d+)`).FindSubmatch(body)
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(string(m[1]))
	if err != nil {
		return 0, false
	}
	return n, true
}

// writeGatewayHangMem writes artifact 2: the gateway process snapshot with
// RSS, thread count, and best-effort goroutine count. The name embeds epoch
// seconds exactly as the row requires (~/.hermes/logs/gateway-hang-EPOCH.mem).
func writeGatewayHangMem(dir string, epoch int64, snap gatewayHangSnapshot) (string, error) {
	pid := gatewayHangPID(snap.GatewayAddr)
	now := gatewayHangClk.Get().Now()

	var b strings.Builder
	fmt.Fprintf(&b, "GATEWAY-HANG MEMORY SNAPSHOT (SCHED-GAP-17042 artifact 2)\n")
	fmt.Fprintf(&b, "captured_at=%s epoch=%d\n", now.Format(time.RFC3339Nano), epoch)
	fmt.Fprintf(&b, "detector=%s\n", snap.Detector)
	fmt.Fprintf(&b, "gateway_addr=%s\n", snap.GatewayAddr)
	fmt.Fprintf(&b, "pid=%d\n", pid)
	if pid > 0 && runtime.GOOS == "linux" {
		rssKb := parseKb(procStatusField(pid, "VmRSS"))
		threads := procStatusField(pid, "Threads")
		fmt.Fprintf(&b, "source=/proc/%d/status\n", pid)
		fmt.Fprintf(&b, "rss_bytes=%d\n", rssKb*1024)
		fmt.Fprintf(&b, "rss_kb=%d\n", rssKb)
		fmt.Fprintf(&b, "threads=%s\n", orUnknown(threads))
		if n, ok := goroutineCountFromPprof(snap.GatewayAddr); ok {
			fmt.Fprintf(&b, "goroutines=%d\n", n)
		} else {
			fmt.Fprintf(&b, "goroutines=unknown (no /debug/pprof/goroutine on the gateway; threads is the process-level count)\n")
		}
	} else {
		fmt.Fprintf(&b, "source=unavailable (pid unresolved or non-Linux)\n")
		fmt.Fprintf(&b, "rss_bytes=unknown\n")
		fmt.Fprintf(&b, "rss_kb=unknown\n")
		fmt.Fprintf(&b, "threads=unknown\n")
		fmt.Fprintf(&b, "goroutines=unknown\n")
	}

	path := gatewayHangArtifactPath(dir, epoch, ".mem")
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		return "", err
	}
	return path, nil
}

func orUnknown(v string) string {
	if v == "" {
		return "unknown"
	}
	return v
}

// ── Artifact 3: the in-flight /v1/responses request dump ────────────────────

// gatewayHangRequestDump is the structured artifact 3 body.
type gatewayHangRequestDump struct {
	Route          string    `json:"route"`
	GatewayAddr    string    `json:"gateway_addr,omitempty"`
	Project        string    `json:"project"`
	Lane           string    `json:"lane"` // same value as project (the AC names lane/project)
	TickID         string    `json:"tick_id"`
	SessionKey     string    `json:"session_key"`
	SessionID      string    `json:"session_id,omitempty"`
	Model          string    `json:"model,omitempty"`
	Provider       string    `json:"provider,omitempty"`
	Detector       string    `json:"detector"`
	StartedAt      time.Time `json:"started_at"`
	CapturedAt     time.Time `json:"captured_at"`
	ElapsedSeconds float64   `json:"elapsed_seconds"`
	Events         int       `json:"events"`
	Note           string    `json:"note"`
}

// writeGatewayHangReqDump writes artifact 3: the in-flight request's
// identity at hang onset.
func writeGatewayHangReqDump(dir string, epoch int64, snap gatewayHangSnapshot, now time.Time) (string, error) {
	if snap.Project == "" {
		snap.Project = gatewayHangProjectFor(snap.TickID)
	}
	dump := gatewayHangRequestDump{
		Route:          orString(snap.Route, "/v1/responses"),
		GatewayAddr:    snap.GatewayAddr,
		Project:        snap.Project,
		Lane:           snap.Project,
		TickID:         snap.TickID,
		SessionKey:     snap.SessionKey,
		SessionID:      snap.SessionID,
		Model:          snap.Model,
		Provider:       snap.Provider,
		Detector:       snap.Detector,
		StartedAt:      snap.StartedAt,
		CapturedAt:     now,
		ElapsedSeconds: snap.Elapsed.Seconds(),
		Events:         snap.Events,
		Note:           "captured AT hang onset by the no-progress detector, BEFORE any restart/cancel; request was still in flight",
	}
	blob, err := json.MarshalIndent(dump, "", "  ")
	if err != nil {
		return "", err
	}
	path := gatewayHangArtifactPath(dir, epoch, ".req")
	if err := os.WriteFile(path, blob, 0o644); err != nil {
		return "", err
	}
	return path, nil
}

func orString(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

// ── Bounds ──────────────────────────────────────────────────────────────────

// pruneGatewayHangArtifacts keeps the newest gatewayHangArtifactKeep files
// per artifact kind. Names embed fixed-width epoch seconds, so a
// lexicographic sort IS the chronological sort.
func pruneGatewayHangArtifacts(dir string) {
	for _, suffix := range []string{".log", ".mem", ".req"} {
		matches, _ := filepath.Glob(filepath.Join(dir, "gateway-hang-*"+suffix))
		if len(matches) <= gatewayHangArtifactKeep {
			continue
		}
		sort.Strings(matches)
		for _, old := range matches[:len(matches)-gatewayHangArtifactKeep] {
			if err := os.Remove(old); err != nil {
				log.Printf("WARN: gateway-hang artifact prune %s: %v", old, err)
			}
		}
	}
}
