#!/usr/bin/env bash
# test_pre_push_guard.sh — RED/GREEN battery for the SCHED-GAP-17021 local
# push-time gate: githooks/pre-push + scripts/pre-push-guard.sh.
#
# Builds a throwaway clone + bare "origin" and exercises the real `git push`
# path (not just the script in isolation), so the hook wiring itself is under
# test:
#   1.  RED:    a product commit with NO guard evidence => push REFUSED
#               (exit non-zero), the offending sha is named, the recovery
#               hint mentions `gitreins guard`, and the remote branch is
#               never created.
#   2.  GREEN:  the same shape WITH a Guard-Run: trailer => push allowed and
#               the remote branch exists.
#   3.  UPDATE: a second, unguarded commit on an already-pushed branch is
#               refused (remote tip resolved from the pre-push protocol) and
#               the remote tip is unchanged.
#   4.  BOARD:  board-only paths are exempt without evidence => allowed.
#   5.  OVERRIDE EMPTY: CODING_HERMES_SKIP_PUSH_GUARD="" is refused and says
#               a reason is required.
#   6.  OVERRIDE NAMED: a non-empty reason lets the push through, is echoed,
#               and is appended to .gitreins/logs/push-guard-override.log
#               with the timestamp, ref and offending commit.
#   7.  DELETE: a ref deletion uploads no commits => allowed.
#   8.  CHAIN:  when the git common dir has an installed pre-push hook, the
#               tracked hook runs it after a passing gate (opt-in enablement
#               never silently disables an existing hook).
#
# Hermetic by construction: everything happens under a scratch mktemp dir;
# the real repo, its hooks config and its .gitreins state are untouched.
#
# Requires: bash, git, coreutils. Runs in a few seconds.

set -u

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
HOOK="$REPO_ROOT/githooks/pre-push"
GATE="$REPO_ROOT/scripts/pre-push-guard.sh"
CLASSIFIER="$REPO_ROOT/scripts/guard-log-enforce.sh"

for f in "$HOOK" "$GATE" "$CLASSIFIER"; do
    if [ ! -f "$f" ]; then
        echo "FAIL: required file missing: $f" >&2
        exit 1
    fi
done
if ! command -v git >/dev/null 2>&1; then
    echo "SKIP: git not on PATH; install it to run this test" >&2
    exit 0
fi

# The battery must exercise the documented default behavior, not whatever a
# caller's environment happens to export.
unset CODING_HERMES_SKIP_PUSH_GUARD CODING_HERMES_PUSH_GUARD_LOG || true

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
        bad "$1 (pattern not found in $2: $3)"
    fi
}

expect_absent() { # <name> <file> <ERE>
    if grep -qE "$3" "$2"; then
        bad "$1 (unexpected match in $2: $3)"
    else
        ok "$1"
    fi
}

remote_has_branch() { # <branch> -> 0 when origin has it
    git --git-dir="$ORIGIN" rev-parse --verify --quiet "refs/heads/$1" >/dev/null 2>&1
}

add_commit() { # <file> <content> <message> [trailer] -> echoes new HEAD sha
    local file="$1" content="$2" msg="$3" trailer="${4:-}"
    mkdir -p "$(dirname "$file")"
    printf '%s' "$content" >"$file"
    git add -- "$file"
    if [ -n "$trailer" ]; then
        git commit -q -m "$msg" -m "$trailer"
    else
        git commit -q -m "$msg"
    fi
    git rev-parse HEAD
}

ORIGIN="$TMP_ROOT/origin.git"
REPO="$TMP_ROOT/repo"
OUT="$TMP_ROOT/out.txt"

git init -q --bare "$ORIGIN"
mkdir -p "$REPO"
cd "$REPO" || exit 1
git init -q -b main
git config user.email "pre-push-guard-test@local"
git config user.name "pre-push guard test"

# Ship the tracked hook + its scripts exactly as a clone would have them.
mkdir -p githooks scripts internal .coding-hermes/board docs
cp "$HOOK" githooks/pre-push
cp "$GATE" scripts/pre-push-guard.sh
cp "$CLASSIFIER" scripts/guard-log-enforce.sh
chmod +x githooks/pre-push scripts/pre-push-guard.sh
printf 'package internal\n' >internal/base.go
printf '{"rows":[]}\n' >.coding-hermes/board/tasks.jsonl
printf '# docs\n' >docs/base.md
git add -A
git commit -q -m "initial: base tree"

git remote add origin "$ORIGIN"
# Seed origin/main without the new gate, then enable the gate per clone —
# exactly the documented opt-in (`git config --local core.hooksPath githooks`).
git -c core.hooksPath=/dev/null push -q origin main
git fetch -q origin
git config --local core.hooksPath "$REPO/githooks"

# ── Arm 1: RED — unguarded product commit is refused at push time ────────
git checkout -q -b red main
RED_SHA="$(add_commit internal/red.go 'package internal' 'feat: unguarded product change')"
start_ns="$(date +%s%N)"
git push origin red >"$OUT" 2>&1
rc=$?
end_ns="$(date +%s%N)"
elapsed_ms=$(((end_ns - start_ns) / 1000000))
expect_rc "red arm: push refused" 1 "$rc"
expect_out "red arm: offending commit named" "$OUT" "$RED_SHA"
expect_out "red arm: says guard evidence is missing" "$OUT" "without guard-log evidence"
expect_out "red arm: names the recovery command" "$OUT" "gitreins guard"
expect_out "red arm: names the named-override escape hatch" "$OUT" "CODING_HERMES_SKIP_PUSH_GUARD"
if remote_has_branch red; then
    bad "red arm: refused branch must not exist on origin"
else
    ok "red arm: refused branch never created on origin"
fi
if [ "$elapsed_ms" -lt 5000 ]; then
    ok "red arm: gate is cheap (${elapsed_ms}ms for a 1-commit push)"
else
    bad "red arm: gate took ${elapsed_ms}ms (expected well under 5s; it must not run the suite)"
fi

# ── Arm 2: GREEN — a Guard-Run: trailer lets the same shape through ──────
git checkout -q -b green main
GREEN_SHA="$(add_commit internal/green.go 'package internal' 'feat: guarded product change' 'Guard-Run: 0be9bcccddee21')"
git push origin green >"$OUT" 2>&1
expect_rc "green arm: guarded push allowed" 0 "$?"
expect_out "green arm: gate reports PASS" "$OUT" "PASS"
if remote_has_branch green; then
    ok "green arm: guarded branch exists on origin"
else
    bad "green arm: guarded branch missing on origin"
fi

# ── Arm 3: UPDATE — unguarded commit on an existing branch is refused ────
git checkout -q green
UPD_SHA="$(add_commit internal/update.go 'package internal' 'feat: unguarded update')"
git push origin green >"$OUT" 2>&1
expect_rc "update arm: unguarded update push refused" 1 "$?"
expect_out "update arm: offending update commit named" "$OUT" "$UPD_SHA"
if [ "$(git --git-dir="$ORIGIN" rev-parse refs/heads/green)" = "$GREEN_SHA" ]; then
    ok "update arm: remote tip unchanged after refusal"
else
    bad "update arm: remote tip moved despite refusal"
fi

# ── Arm 4: BOARD-ONLY — exempt without any evidence ──────────────────────
git checkout -q -b board main
add_commit .coding-hermes/board/tasks.jsonl '{"rows":["b1"]}' 'board: tick bookkeeping' >/dev/null
git push origin board >"$OUT" 2>&1
expect_rc "board arm: board-only push allowed" 0 "$?"
expect_out "board arm: exemption reported" "$OUT" "board-only"
if remote_has_branch board; then
    ok "board arm: board branch exists on origin"
else
    bad "board arm: board branch missing on origin"
fi

# ── Arm 5: OVERRIDE with an EMPTY reason is refused ──────────────────────
git checkout -q -b override main
OE_SHA="$(add_commit internal/override.go 'package internal' 'feat: unguarded override candidate')"
CODING_HERMES_SKIP_PUSH_GUARD="" git push origin override >"$OUT" 2>&1
expect_rc "override-empty arm: empty reason refused" 1 "$?"
expect_out "override-empty arm: says a reason is required" "$OUT" "reason"
expect_out "override-empty arm: refusal names the override" "$OUT" "CODING_HERMES_SKIP_PUSH_GUARD"
if remote_has_branch override; then
    bad "override-empty arm: branch must not exist on origin"
else
    ok "override-empty arm: branch never created on origin"
fi

# ── Arm 6: OVERRIDE with a NAMED reason is allowed and logged ────────────
CODING_HERMES_SKIP_PUSH_GUARD="board bookkeeping handoff" git push origin override >"$OUT" 2>&1
expect_rc "override-named arm: named reason allowed" 0 "$?"
expect_out "override-named arm: override echoed with reason" "$OUT" "OVERRIDE ACCEPTED"
expect_out "override-named arm: reason echoed" "$OUT" "board bookkeeping handoff"
OVERRIDE_LOG="$REPO/.gitreins/logs/push-guard-override.log"
if [ -f "$OVERRIDE_LOG" ]; then
    ok "override-named arm: override log written"
else
    bad "override-named arm: override log missing at $OVERRIDE_LOG"
fi
expect_out "override-named arm: log records the reason" "$OVERRIDE_LOG" "board bookkeeping handoff"
expect_out "override-named arm: log records the offending commit" "$OVERRIDE_LOG" "$OE_SHA"
expect_out "override-named arm: log records a UTC timestamp" "$OVERRIDE_LOG" 'ts=[0-9]{4}-[0-9]{2}-[0-9]{2}T'
if remote_has_branch override; then
    ok "override-named arm: branch exists on origin after override"
else
    bad "override-named arm: branch missing on origin after override"
fi

# ── Arm 7: DELETE — ref deletion uploads no commits ──────────────────────
git push origin --delete board >"$OUT" 2>&1
expect_rc "delete arm: deletion allowed" 0 "$?"
expect_out "delete arm: deletion reported as skipped" "$OUT" "ref deletion"
if remote_has_branch board; then
    bad "delete arm: branch still present on origin"
else
    ok "delete arm: branch removed from origin"
fi

# ── Arm 8: CHAIN — an installed common-dir pre-push hook still runs ──────
mkdir -p .git/hooks
cat >.git/hooks/pre-push <<EOF
#!/bin/sh
cat >/dev/null
printf 'chained\\n' >"$TMP_ROOT/chained.txt"
exit 0
EOF
chmod +x .git/hooks/pre-push
git checkout -q -b chained main
add_commit internal/chained.go 'package internal' 'feat: guarded chain probe' 'Guard-Run: 0be9bcccddee22' >/dev/null
git push origin chained >"$OUT" 2>&1
expect_rc "chain arm: push allowed with chained hook present" 0 "$?"
if [ -f "$TMP_ROOT/chained.txt" ]; then
    ok "chain arm: installed common-dir pre-push hook executed"
else
    bad "chain arm: installed common-dir pre-push hook was skipped"
fi

printf '\n%d passed, %d failed\n' "$PASS" "$FAIL"
if [ "$FAIL" -ne 0 ]; then
    exit 1
fi
exit 0
