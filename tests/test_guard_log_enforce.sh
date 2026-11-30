#!/usr/bin/env bash
# test_guard_log_enforce.sh — RED/GREEN battery for scripts/guard-log-enforce.sh
# (SCHED-GAP-17021 ARM1).
#
# Builds a throwaway git repo in a scratch dir and runs the enforcement
# script against commit ranges shaped like real pushes:
#   1.  RED:  a product commit with NO evidence marker must exit non-zero,
#       naming the offending commit and the missing guard log.
#   2.  GREEN: the same shape WITH a Guard-Run: trailer must print PASS.
#   3.  Board-only commits (paths only under .coding-hermes/, .gitreins/,
#       docs/, *.md) are exempt without a marker.
#   4.  Merge commits are skipped (never failed), so a merge push carrying
#       marked product commits + a board-only commit stays green.
#   5.  Empty ranges (tag-only / no-op pushes) skip with exit 0.
#   6.  Malformed markers (non-hex or empty run id) fail.
#   7.  The Evidence-Run: alias is accepted.
#   8.  No-args auto-detect resolves origin/main..HEAD.
#   9.  A zero sentinel base (new-branch/tag push) falls back to
#       merge-base(head, origin/main).
#   10. GUARD_LOG_REQUIRE_LOCAL=1 additionally requires each marker's run id
#       to resolve to a stored artifact under .gitreins/history/; the
#       default (flag unset) is marker-only.
#   11. GUARD_LOG_BASE / GUARD_LOG_HEAD env override works.
#   12. Unresolvable explicit refs exit 2 (invocation error, not skip).
#   13. Guard-log timestamp ids (plain `gitreins guard` runs) are accepted.
#   14. GUARD_LOG_REQUIRE_LOCAL resolves timestamp ids against
#       .gitreins/logs/guard-<id>.log and fails when absent.
#   15. Body prose that merely mentions "Guard-Run:" cannot false-positive:
#       scanning is scoped to the commit's final paragraph (git trailer
#       semantics), so prose-only messages fail as MISSING while prose
#       plus a real trailer still pass.
#   16. RED (SCHED-GAP-17098): a merge push whose only non-merge commit is
#       an unguarded product commit FAILS and names it (reproduces CI run
#       46468454259 / commit 0faaccc2, which landed only via merge-skip).
#   17. GREEN (SCHED-GAP-17098 contract (b)): the same shape passes when a
#       verdict file under .gitreins/history/<date>/<run-id>/verdict.json
#       binds the product commit's sha to the run ("commit": "<sha>") —
#       judge-run evidence committed in-tree instead of a hand-edited
#       message trailer.
#   18. Contract (b) is fail-closed: a MALFORMED Guard-Run: trailer is NOT
#       rescued by a verdict file binding the same commit.
#   19. Contract (b) binds the EXACT sha: a verdict file naming a different
#       commit does not rescue an unguarded product commit.
#
# Hermetic by construction: the scratch repo is NOT the scheduler repo, so
# there are no side effects on the real tree and no interaction with the
# live .gitreins/ state.
#
# Requires: bash, git, coreutils. Runs in ~2s.

set -u

SCRIPT="$(cd "$(dirname "$0")/.." && pwd)/scripts/guard-log-enforce.sh"
if [ ! -x "$SCRIPT" ]; then
    echo "FAIL: $SCRIPT not executable" >&2
    exit 1
fi
if ! command -v git >/dev/null 2>&1; then
    echo "SKIP: git not on PATH; install it to run this test" >&2
    exit 0
fi

# The battery must exercise the documented default behavior, not whatever a
# caller's environment happens to export.
unset GUARD_LOG_BASE GUARD_LOG_HEAD GUARD_LOG_REQUIRE_LOCAL || true

TMP_ROOT="$(mktemp -d)"
trap 'rm -rf "$TMP_ROOT"' EXIT

PASS=0
FAIL=0

ok()  { PASS=$((PASS + 1)); printf 'PASS: %s\n' "$1"; }
bad() { FAIL=$((FAIL + 1)); printf 'FAIL: %s\n' "$1"; }

expect_rc() { # <name> <want-rc> <got-rc>
    if [ "$2" -eq "$3" ]; then
        ok "$1"
    else
        bad "$1 (want rc=$2, got rc=$3)"
    fi
}

expect_out() { # <name> <file> <ERE>
    if grep -qE "$3" "$2"; then
        ok "$1"
    else
        bad "$1 (pattern not found in output: $2)"
    fi
}

ZERO_SHA="0000000000000000000000000000000000000000"
GUARD_FIXTURE_ID="0be9bcccddee01"

setup_repo() {
    local dir="$1"
    mkdir -p "$dir"
    cd "$dir" || exit 1
    git init -q -b main
    git config user.email "guard-log-test@local"
    git config user.name "guard-log test"
    mkdir -p internal .coding-hermes/board docs
    printf 'package internal\n' > internal/base.go
    printf '{"rows":[]}\n' > .coding-hermes/board/tasks.jsonl
    printf '# docs\n' > docs/base.md
    printf 'all:\n\tgo build ./...\n' > Makefile
    git add -A
    git commit -q -m "initial: base tree"
}

add_commit() { # <file> <content> <message> [trailer] -> echoes new HEAD sha
    local file="$1" content="$2" msg="$3" trailer="${4:-}"
    printf '%s' "$content" > "$file"
    git add -- "$file"
    if [ -n "$trailer" ]; then
        git commit -q -m "$msg" -m "$trailer"
    else
        git commit -q -m "$msg"
    fi
    git rev-parse HEAD
}

REPO="$TMP_ROOT/repo"
setup_repo "$REPO"
BASE="$(git rev-parse HEAD)"
OUT="$TMP_ROOT/out.txt"

# Guard-history fixture so the GUARD_LOG_REQUIRE_LOCAL arm can resolve a
# marker against a stored artifact the way a landing checkout would.
mkdir -p ".gitreins/history/2026-11-29/$GUARD_FIXTURE_ID"

# ── Arm 1: RED — unguarded product commit must be rejected ──────────────
git checkout -q -b red
RED_SHA="$(add_commit internal/red.go 'package internal' 'feat: unguarded product change')"
bash "$SCRIPT" "$BASE" "$RED_SHA" >"$OUT" 2>&1
expect_rc "red arm: unguarded product commit rejected" 1 "$?"
expect_out "red arm: offending commit sha named"       "$OUT" "$RED_SHA"
expect_out "red arm: names the missing guard log"      "$OUT" "without guard-log evidence"
expect_out "red arm: tells the committer the fix"      "$OUT" 'Guard-Run: <run-id>'

# ── Arm 2: GREEN — same shape with a Guard-Run trailer passes ────────────
git checkout -q -b green main
GREEN_SHA="$(add_commit internal/green.go 'package internal' 'feat: guarded product change' "Guard-Run: $GUARD_FIXTURE_ID")"
bash "$SCRIPT" "$BASE" "$GREEN_SHA" >"$OUT" 2>&1
expect_rc "green arm: guarded product commit passes" 0 "$?"
expect_out "green arm: PASS printed"                 "$OUT" ": PASS"
expect_out "green arm: evidence echoed"              "$OUT" "$GUARD_FIXTURE_ID"

# ── Arm 3: board-only commits are exempt without a marker ────────────────
git checkout -q -b boardonly main
B1_SHA="$(add_commit .coding-hermes/board/tasks.jsonl '{"rows":["x"]}' 'board: tick 42')"
B2_SHA="$(add_commit docs/notes.md '# notes' 'docs: notes')"
bash "$SCRIPT" "$BASE" "$B2_SHA" >"$OUT" 2>&1
expect_rc "board-only arm: exempt without marker" 0 "$?"
expect_out "board-only arm: exemption reported"   "$OUT" "board-only"

# ── Arm 4: merge commits are skipped; mixed merge push stays green ───────
git checkout -q -b marked-product main
MP_SHA="$(add_commit internal/mp.go 'package internal' 'feat: marked product change' 'Evidence-Run: 0be9bcccddee02')"
git checkout -q -b side main
SB_SHA="$(add_commit .coding-hermes/board/events.jsonl '{"e":1}' 'board: event')"
git checkout -q marked-product
git merge -q --no-ff -m "merge: side into marked-product" side
MERGE_SHA="$(git rev-parse HEAD)"
bash "$SCRIPT" "$BASE" "$MERGE_SHA" >"$OUT" 2>&1
expect_rc "merge arm: merge commit skipped, push stays green" 0 "$?"
expect_out "merge arm: merge reported as skipped"             "$OUT" "\(merge commit\)"
expect_out "merge arm: marked product commit still checked"   "$OUT" "$MP_SHA"

# ── Arm 5: empty range (tag-only / no-op push) skips ─────────────────────
bash "$SCRIPT" "$BASE" "$BASE" >"$OUT" 2>&1
expect_rc "empty-range arm: tag-only push skipped" 0 "$?"
expect_out "empty-range arm: skip message"         "$OUT" "empty push range"

# ── Arm 6: malformed marker values fail ──────────────────────────────────
git checkout -q -b malformedval main
MV_SHA="$(add_commit internal/mv.go 'package internal' 'feat: bad marker' 'Guard-Run: not-a-run-id')"
bash "$SCRIPT" "$BASE" "$MV_SHA" >"$OUT" 2>&1
expect_rc "malformed arm: non-hex run id rejected" 1 "$?"
expect_out "malformed arm: malformed marker named" "$OUT" "malformed"

git checkout -q -b emptyval main
EV_SHA="$(add_commit internal/ev.go 'package internal' 'feat: empty marker' 'Guard-Run:')"
bash "$SCRIPT" "$BASE" "$EV_SHA" >"$OUT" 2>&1
expect_rc "malformed arm: empty run id rejected" 1 "$?"
expect_out "malformed arm: empty value named"    "$OUT" '<empty>'

# ── Arm 7: Evidence-Run alias accepted ───────────────────────────────────
git checkout -q -b alias main
AL_SHA="$(add_commit internal/al.go 'package internal' 'feat: alias marker' 'Evidence-Run: 0be9bcccddee03')"
bash "$SCRIPT" "$BASE" "$AL_SHA" >"$OUT" 2>&1
expect_rc "alias arm: Evidence-Run accepted" 0 "$?"

# ── Arm 8: no-args auto-detect resolves origin/main..HEAD ────────────────
git checkout -q green
git update-ref refs/remotes/origin/main "$BASE"
bash "$SCRIPT" >"$OUT" 2>&1
expect_rc "auto-detect arm: origin/main..HEAD resolved" 0 "$?"
expect_out "auto-detect arm: PASS printed"              "$OUT" ": PASS"

# ── Arm 9: zero sentinel base falls back to merge-base ──────────────────
bash "$SCRIPT" "$ZERO_SHA" "$GREEN_SHA" >"$OUT" 2>&1
expect_rc "sentinel arm: zero base falls back to merge-base" 0 "$?"

# ── Arm 10: GUARD_LOG_REQUIRE_LOCAL resolution ───────────────────────────
bash "$SCRIPT" "$BASE" "$GREEN_SHA" >"$OUT" 2>&1
expect_rc "local arm: default is marker-only (flag unset)" 0 "$?"
GUARD_LOG_REQUIRE_LOCAL=1 bash "$SCRIPT" "$BASE" "$GREEN_SHA" >"$OUT" 2>&1
expect_rc "local arm: marker resolving to a stored artifact passes" 0 "$?"
git checkout -q -b localmiss main
LM_SHA="$(add_commit internal/lm.go 'package internal' 'feat: unresolvable marker' 'Guard-Run: ffffffffffff00')"
GUARD_LOG_REQUIRE_LOCAL=1 bash "$SCRIPT" "$BASE" "$LM_SHA" >"$OUT" 2>&1
expect_rc "local arm: unresolvable run id fails with the flag" 1 "$?"
expect_out "local arm: names the missing stored artifact"      "$OUT" \
    "does not resolve to a stored guard artifact"
bash "$SCRIPT" "$BASE" "$LM_SHA" >"$OUT" 2>&1
expect_rc "local arm: default marker-only passes unresolvable id" 0 "$?"

# ── Arm 11: GUARD_LOG_BASE / GUARD_LOG_HEAD env override ─────────────────
GUARD_LOG_BASE="$BASE" GUARD_LOG_HEAD="$GREEN_SHA" bash "$SCRIPT" >"$OUT" 2>&1
expect_rc "env arm: GUARD_LOG_BASE/HEAD honored" 0 "$?"

# ── Arm 12: unresolvable explicit refs exit 2 ────────────────────────────
bash "$SCRIPT" "$BASE" "definitely-not-a-ref" >"$OUT" 2>&1
expect_rc "invocation arm: garbage head exits 2" 2 "$?"
bash "$SCRIPT" "definitely-not-a-ref" "$GREEN_SHA" >"$OUT" 2>&1
expect_rc "invocation arm: garbage base exits 2" 2 "$?"

# ── Arm 13: guard-log timestamp ids accepted ─────────────────────────────
git checkout -q -b tsmark main
TS_SHA="$(add_commit internal/ts.go 'package internal' 'feat: timestamp-id marker' 'Guard-Run: 20261129T120000.000001Z')"
bash "$SCRIPT" "$BASE" "$TS_SHA" >"$OUT" 2>&1
expect_rc "timestamp arm: guard-log timestamp id accepted" 0 "$?"
git checkout -q -b tsprefixed main
TP_SHA="$(add_commit internal/tp.go 'package internal' 'feat: prefixed timestamp id' 'Guard-Run: guard-20261129T120000.000001Z')"
bash "$SCRIPT" "$BASE" "$TP_SHA" >"$OUT" 2>&1
expect_rc "timestamp arm: guard- prefix stripped and accepted" 0 "$?"

# ── Arm 14: REQUIRE_LOCAL resolves timestamp ids against guard logs ──────
mkdir -p .gitreins/logs
printf 'guard run fixture\n' > .gitreins/logs/guard-20261129T120000.000001Z.log
GUARD_LOG_REQUIRE_LOCAL=1 bash "$SCRIPT" "$BASE" "$TS_SHA" >"$OUT" 2>&1
expect_rc "local-log arm: timestamp id resolving to a guard log passes" 0 "$?"
git checkout -q -b tsmiss main
TM_SHA="$(add_commit internal/tm.go 'package internal' 'feat: unresolvable timestamp id' 'Guard-Run: 20261129T235959.999999Z')"
GUARD_LOG_REQUIRE_LOCAL=1 bash "$SCRIPT" "$BASE" "$TM_SHA" >"$OUT" 2>&1
expect_rc "local-log arm: missing guard log fails with the flag" 1 "$?"
expect_out "local-log arm: names the missing stored artifact" "$OUT" \
    "does not resolve to a stored guard artifact"
bash "$SCRIPT" "$BASE" "$TM_SHA" >"$OUT" 2>&1
expect_rc "local-log arm: default marker-only passes missing log" 0 "$?"

# ── Arm 15: body prose mentioning "Guard-Run:" is not a trailer ──────────
git checkout -q -b prosearm main
printf 'feat: prose collision\n\nGuard-Run:/Evidence-Run: trailer with a plausible run id is documented in the body.\n' \
    > "$TMP_ROOT/msg-prose.txt"
printf 'package internal\n' > internal/pa.go
git add -- internal/pa.go
git commit -q -F "$TMP_ROOT/msg-prose.txt"
PA_SHA="$(git rev-parse HEAD)"
bash "$SCRIPT" "$BASE" "$PA_SHA" >"$OUT" 2>&1
expect_rc "prose arm: prose-only mention fails" 1 "$?"
# A final-paragraph line starting "Guard-Run:" is trailer-SHAPED (git
# semantics), so the honest verdict is MALFORMED naming the bogus value —
# not "missing". Either way the push is rejected and the commit named.
expect_out "prose arm: trailer-shaped line reported malformed" "$OUT" "malformed"

# ── Arm 16: RED (SCHED-GAP-17098) — merge push, only non-merge commit is an
# unguarded product commit: reproduces merge-push 46468454259 (commit
# 0faaccc2). Merge commits are skipped, so without a trailer the push FAILS.
git checkout -q -b gap17098-red main
RED2_SHA="$(add_commit internal/gr.go 'package internal' 'feat: born-tag scheduler lanes (SCHED-TAG-001 shape)')"
git checkout -q main
B3_SHA="$(add_commit .coding-hermes/board/tasks.jsonl '{"rows":["b3"]}' 'board: tick while side works')"
git checkout -q gap17098-red
git merge -q --no-ff -m "merge: branch 'align-20261130' into main" main
RED2_MERGE="$(git rev-parse HEAD)"
bash "$SCRIPT" "$BASE" "$RED2_MERGE" >"$OUT" 2>&1
expect_rc "gap17098 red arm: merge push with unguarded product commit rejected" 1 "$?"
expect_out "gap17098 red arm: product commit named"     "$OUT" "$RED2_SHA"
expect_out "gap17098 red arm: merge commit skipped"     "$OUT" "(merge commit)"
expect_out "gap17098 red arm: names the missing evidence" "$OUT" "without guard-log evidence"

# ── Arm 17: GREEN (SCHED-GAP-17098 contract (b)) — same shape, but the
# judge run's verdict.json is committed in-tree and binds the product sha
# to the run id; the push passes without hand-editing the message.
git checkout -q -b gap17098-green main
GG_RUN="17098aaa0001"
GG_SHA="$(add_commit internal/gg.go 'package internal' 'feat: unguarded message, judge-graded commit')"
mkdir -p ".gitreins/history/2026-11-30/$GG_RUN"
printf '{\n  "task_id": "SCHED-TAG-001",\n  "commit": "%s",\n  "passed": true\n}\n' "$GG_SHA" \
    > ".gitreins/history/2026-11-30/$GG_RUN/verdict.json"
git add ".gitreins/history/2026-11-30/$GG_RUN/verdict.json"
git commit -q -m "verdict: fixture run graded at the product commit"
git checkout -q main
git checkout -q gap17098-green
git merge -q --no-ff -m "merge: branch 'align-20261130' into main" main
GG_MERGE="$(git rev-parse HEAD)"
bash "$SCRIPT" "$BASE" "$GG_MERGE" >"$OUT" 2>&1
expect_rc "gap17098 green arm: verdict-file binding passes the merge push" 0 "$?"
expect_out "gap17098 green arm: evidence file reported with the run id" "$OUT" \
    "evidence file: verdict binds run $GG_RUN to this commit"
expect_out "gap17098 green arm: PASS printed" "$OUT" ": PASS"

# ── Arm 18: contract (b) is fail-closed — a MALFORMED trailer is not
# rescued even when a verdict file binds the same commit.
git checkout -q -b gap17098-malformed main
MM_SHA="$(add_commit internal/mm.go 'package internal' 'feat: malformed trailer plus verdict binding' 'Guard-Run: not-a-run-id')"
mkdir -p ".gitreins/history/2026-11-30/17098aaa0002"
printf '{\n  "commit": "%s",\n  "passed": true\n}\n' "$MM_SHA" \
    > ".gitreins/history/2026-11-30/17098aaa0002/verdict.json"
bash "$SCRIPT" "$BASE" "$MM_SHA" >"$OUT" 2>&1
expect_rc "gap17098 malformed arm: malformed trailer not rescued by verdict file" 1 "$?"
expect_out "gap17098 malformed arm: malformed marker named" "$OUT" "malformed"

# ── Arm 19: contract (b) binds the EXACT sha — a verdict file naming a
# different commit does not rescue an unguarded product commit.
git checkout -q -b gap17098-wrongsha main
WS_SHA="$(add_commit internal/ws.go 'package internal' 'feat: unguarded, verdict names another commit')"
mkdir -p ".gitreins/history/2026-11-30/17098aaa0003"
printf '{\n  "commit": "%s",\n  "passed": true\n}\n' "$RED2_SHA" \
    > ".gitreins/history/2026-11-30/17098aaa0003/verdict.json"
bash "$SCRIPT" "$BASE" "$WS_SHA" >"$OUT" 2>&1
expect_rc "gap17098 wrong-sha arm: binding to another commit does not rescue" 1 "$?"
expect_out "gap17098 wrong-sha arm: no-binding failure named" "$OUT" \
    "no .gitreins/history verdict file binds this commit"

git checkout -q -b prosegreen main
printf 'feat: prose plus real trailer\n\nGuard-Run:/Evidence-Run: trailer mention in prose.\n\nGuard-Run: 0be9bcccddee09\n' \
    > "$TMP_ROOT/msg-prose-green.txt"
printf 'package internal\n' > internal/pg.go
git add -- internal/pg.go
git commit -q -F "$TMP_ROOT/msg-prose-green.txt"
PG_SHA="$(git rev-parse HEAD)"
bash "$SCRIPT" "$BASE" "$PG_SHA" >"$OUT" 2>&1
expect_rc "prose arm: prose body plus real trailer passes" 0 "$?"
expect_out "prose arm: real trailer echoed" "$OUT" "0be9bcccddee09"

printf '\n%d passed, %d failed\n' "$PASS" "$FAIL"
if [ "$FAIL" -ne 0 ]; then
    exit 1
fi
exit 0
