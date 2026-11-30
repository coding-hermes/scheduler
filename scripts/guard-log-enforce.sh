#!/usr/bin/env bash
# SCHED-GAP-17021 (ARM1) — push-time guard-log evidence enforcement.
#
# Background (board row SCHED-GAP-17021): commit 837005ef landed on main via
# `git commit --no-verify` with ZERO guard logs, and nothing downstream could
# tell. The pre-commit guard chain is the fleet's audit trail; a commit that
# bypasses it lands unaudited. This script is the CI-side backstop: on every
# push to main it classifies the pushed commits and FAILS the push (non-zero
# exit, offending commits named) when a non-board commit carries no
# guard-log evidence marker.
#
# What CI can and cannot see
# --------------------------
# gitreins guard history (.gitreins/history/<date>/<run-id>/) lives in the
# checkout that ran the guard — a GitHub-hosted runner cannot consult it for
# an arbitrary push. The enforceable-from-CI form of "this commit was
# guard-checked" is therefore the commit-message evidence trailer the
# committer adds after a guard run:
#
#     Guard-Run: <run-id>      (gitreins guard-history run id, bare hex —
#                               the .gitreins/history/<date>/<run-id> dir name)
#     Evidence-Run: <run-id>   (accepted alias)
#
# Evidence-file binding (SCHED-GAP-17098, contract (b))
# -----------------------------------------------------
# A trailer is not the only auditable form: when the guard/judge pipeline's
# run history is committed in-tree (gitreins writes verdict.json files under
# .gitreins/history/<date>/<run-id>/, and the fleet commits those dirs), the
# verdict file itself binds the run id to the exact graded commit sha
# ("commit": "<sha>"). A product commit with NO message trailer is therefore
# accepted when a committed (or present-in-checkout) verdict file under
# .gitreins/history/ binds that run id to the commit's full sha — this is
# the path that let merge-push 46468454259 (commit 0faaccc2, judge runs
# 1f8b6fe0/22a534db) land only after hand-editing the message. The binding
# is inherently local evidence (it is resolved against THIS checkout's
# .gitreins/history/, so it is always "require_local"-grade).
#
# A MALFORMED trailer (a Guard-Run: value that matches neither id form)
# is still a violation even when a verdict file binds the commit: the
# message asserts evidence in a form that cannot be audited, and the file
# fallback is only for commits that assert nothing.
#
# A "guarded" commit is one whose message carries such a trailer with a
# plausible run id. Two id forms are accepted, matching what gitreins
# actually mints:
#   - bare-hex history ids:    .gitreins/history/<date>/<run-id>/ (judge /
#                              evidence runs)
#   - guard-log timestamp ids: .gitreins/logs/guard-<id>.log, stamped
#                              <YYYYMMDDTHHMMSS[.ffffff]Z> (plain
#                              `gitreins guard` runs — a non-Go diff gets a
#                              DEGRADED PASS but still leaves this log)
# The timestamped-guard-artifact-within-5-minutes form of the board AC
# stays auditable post-hoc by resolving the run id against those paths in
# the landing checkout; set GUARD_LOG_REQUIRE_LOCAL=1 to make this script
# perform that resolution and fail when a marker's run id does not resolve
# (off by default: CI checkouts have no committer-side history).
#
# Classification (conservative — a commit that cannot be classified is
# SKIPPED, never failed):
#   merge commits        -> skipped (the merge itself ran no new code)
#   commits with an      -> skipped (defensive: nothing to classify)
#   empty diff
#   board-only commits   -> exempt: changed paths are ONLY under
#                           .coding-hermes/, .gitreins/, docs/, or *.md
#                           (the fleet lands board commits without product
#                           guard runs)
#   everything else      -> product commit; requires the evidence marker
#   empty push ranges    -> skipped (tag-only or no-op pushes)
#
# Usage:
#   scripts/guard-log-enforce.sh [<base-ref> <head-ref>]
#     Two args: check the commit range <base>..<head>. The CI step passes
#     "${{ github.event.before }}" and "${{ github.sha }}"; a zero or
#     unresolvable <base> (new-branch/tag pushes) falls back to
#     merge-base(<head>, origin/main) and skips when even that yields an
#     empty range.
#   scripts/guard-log-enforce.sh
#     No args: GUARD_LOG_BASE / GUARD_LOG_HEAD env if both set, else
#     origin/main..HEAD when origin/main resolves, else SKIP with a loud
#     message (the pushed range cannot be determined).
#
# Exit codes: 0 pass or skip; 1 unguarded/malformed non-board commits
#             (each is named); 2 invocation error (bad explicit refs).
#
# Regression battery: tests/test_guard_log_enforce.sh (run by
# scripts/check-invariants.sh in CI).

set -u

prog="guard-log-enforce"

# ── helpers ──────────────────────────────────────────────────────────────

is_all_zero() {
    # Empty string counts as "unset sentinel" too — GitHub sends 40 zeros for
    # new-branch/tag pushes and omits the field entirely on some events.
    case "${1:-}" in
        ''|*[!0]*) return 1 ;;
        *) return 0 ;;
    esac
}

ref_commit() {
    git rev-parse --verify --quiet "${1:-}^{commit}" 2>/dev/null
}

commit_is_merge() {
    git rev-parse --verify --quiet "$1^2" >/dev/null 2>&1
}

changed_paths() {
    git diff-tree --no-commit-id --name-only -r --root "$1"
}

is_board_path() {
    case "$1" in
        .coding-hermes/*|.gitreins/*|docs/*|*.md) return 0 ;;
        *) return 1 ;;
    esac
}

hex_ok() {
    printf '%s' "$1" | grep -qE '^[0-9a-fA-F]{6,64}$'
}

# valid_run_id <value> — a marker must reference SOMETHING verifiable:
# a bare-hex gitreins history/evidence run id, or the timestamp stem of a
# plain `gitreins guard` log (guard-<YYYYMMDDTHHMMSS[.ffffff]Z.log).
# An optional "guard-" prefix is stripped before matching.
run_id_norm() {
    case "$1" in
        guard-*) printf '%s' "${1#guard-}" ;;
        *) printf '%s' "$1" ;;
    esac
}

valid_run_id() {
    local v
    v="$(run_id_norm "$1")"
    if hex_ok "$v"; then
        return 0
    fi
    printf '%s' "$v" | grep -qE '^[0-9]{8}T[0-9]{6}(\.[0-9]{1,9})?Z$'
}

# extract_marker <sha>
# Echoes one of: "ok <run-id>", "malformed <value-or-<empty>>", "missing".
# Scanning is scoped to the commit's FINAL paragraph (git trailer
# semantics — `git interpret-trailers` ignores earlier paragraphs too), so
# body prose that merely mentions "Guard-Run:" cannot be mistaken for a
# trailer.
extract_marker() {
    local sha="$1" block value
    block="$(git log -1 --format=%B "$sha" \
        | awk 'BEGIN{RS=""} {last=$0} END{print last}')"
    value="$(printf '%s\n' "$block" \
        | sed -nE 's/^(Guard-Run|Evidence-Run):[[:space:]]*([^[:space:]]+).*/\2/p' \
        | head -n 1)"
    if [ -n "$value" ]; then
        if valid_run_id "$value"; then
            printf 'ok %s\n' "$value"
        else
            printf 'malformed %s\n' "$value"
        fi
        return 0
    fi
    if printf '%s\n' "$block" | grep -qE '^(Guard-Run|Evidence-Run):[[:space:]]*$'; then
        printf 'malformed <empty>\n'
    else
        printf 'missing\n'
    fi
}

# evidence_file_run_id <sha>
# Contract (b) SCHED-GAP-17098: echo the run id of the verdict file under
# .gitreins/history/<date>/<run-id>/verdict.json whose "commit" field binds
# the run to <sha>'s full hex; rc 1 when nothing binds. Presence of a graded
# run at the exact sha is the evidence (any pass_class); the run id is
# validated against the same id grammar as trailer markers.
evidence_file_run_id() {
    local sha="$1" hit runid
    hit="$(grep -rlE "\"commit\"[[:space:]]*:[[:space:]]*\"$sha\"" \
        .gitreins/history 2>/dev/null \
        | grep '/verdict\.json$' | sort | head -n 1)"
    if [ -z "$hit" ]; then
        return 1
    fi
    runid="$(basename "$(dirname "$hit")")"
    if valid_run_id "$runid"; then
        printf '%s\n' "$runid"
    else
        return 1
    fi
}

local_artifact_exists() {
    # The stamped run id must resolve to stored guard evidence in this
    # checkout: hex ids to .gitreins/history/<date>/<run-id>/, timestamp
    # ids to .gitreins/logs/guard-<id>.log.
    local v
    v="$(run_id_norm "$1")"
    if printf '%s' "$v" | grep -qE '^[0-9]{8}T'; then
        [ -f ".gitreins/logs/guard-$v.log" ]
    else
        [ -n "$(ls -d .gitreins/history/*/"$v" 2>/dev/null | head -n 1)" ]
    fi
}

# ── range resolution ─────────────────────────────────────────────────────

base_arg=""
head_arg=""
case $# in
    0)
        if [ -n "${GUARD_LOG_BASE:-}" ] && [ -n "${GUARD_LOG_HEAD:-}" ]; then
            base_arg="$GUARD_LOG_BASE"
            head_arg="$GUARD_LOG_HEAD"
        else
            head_arg="HEAD"
        fi
        ;;
    2)
        base_arg="$1"
        head_arg="$2"
        ;;
    *)
        printf '%s: usage: %s [<base-ref> <head-ref>]\n' "$prog" "$0" >&2
        exit 2
        ;;
esac

head_sha="$(ref_commit "$head_arg")"
if [ -z "$head_sha" ]; then
    printf '%s: FAIL — head ref does not resolve to a commit: %s\n' "$prog" "$head_arg" >&2
    exit 2
fi

base_sha=""
if is_all_zero "$base_arg"; then
    : # sentinel (new-branch/tag push) — fall through to the fallback below
else
    base_sha="$(ref_commit "$base_arg")"
    if [ -z "$base_sha" ] && [ $# -eq 2 ] && [ -n "$base_arg" ]; then
        # An explicit, non-sentinel base that does not resolve is a caller
        # bug, not an unclassifiable push.
        printf '%s: FAIL — base ref does not resolve to a commit: %s\n' "$prog" "$base_arg" >&2
        exit 2
    fi
fi

if [ -z "$base_sha" ]; then
    origin_main="$(git rev-parse --verify --quiet origin/main 2>/dev/null || true)"
    if [ -n "$origin_main" ]; then
        mb="$(git merge-base "$head_sha" "$origin_main" 2>/dev/null || true)"
        if [ -n "$mb" ]; then
            base_sha="$mb"
            printf '%s: base sentinel/unresolvable — using merge-base(%s, origin/main) = %s\n' \
                "$prog" "$head_arg" "$mb"
        fi
    fi
fi

if [ -z "$base_sha" ]; then
    printf '%s: SKIP — cannot determine the pushed commit range (no resolvable base); nothing enforced\n' "$prog"
    exit 0
fi

if [ "$base_sha" = "$head_sha" ]; then
    printf '%s: SKIP — empty push range (tag-only or no-op push): %s..%s\n' "$prog" "$base_sha" "$head_sha"
    exit 0
fi

require_local="${GUARD_LOG_REQUIRE_LOCAL:-0}"

# ── classification loop ──────────────────────────────────────────────────

n_product=0
n_board=0
n_merge=0
n_skip=0
violations=""

while IFS= read -r sha; do
    [ -n "$sha" ] || continue

    subject="$(git log -1 --format=%s "$sha")"

    if commit_is_merge "$sha"; then
        n_merge=$((n_merge + 1))
        printf '%s: skip  %s (merge commit) "%s"\n' "$prog" "$sha" "$subject"
        continue
    fi

    board_only=1
    has_paths=0
    while IFS= read -r path; do
        [ -n "$path" ] || continue
        has_paths=1
        if ! is_board_path "$path"; then
            board_only=0
            break
        fi
    done < <(changed_paths "$sha")

    if [ "$has_paths" -eq 0 ]; then
        n_skip=$((n_skip + 1))
        printf '%s: skip  %s (empty diff) "%s"\n' "$prog" "$sha" "$subject"
        continue
    fi

    if [ "$board_only" -eq 1 ]; then
        n_board=$((n_board + 1))
        printf '%s: exempt %s (board-only paths) "%s"\n' "$prog" "$sha" "$subject"
        continue
    fi

    n_product=$((n_product + 1))

    marker="$(extract_marker "$sha")"
    case "$marker" in
        ok\ *)
            run_id="${marker#ok }"
            if [ "$require_local" = "1" ] && ! local_artifact_exists "$run_id"; then
                violations="${violations}${sha}
"
                printf '%s: FAIL  %s "%s" — Guard-Run %s does not resolve to a stored guard artifact under .gitreins/history/ in this checkout\n' \
                    "$prog" "$sha" "$subject" "$run_id"
            else
                printf '%s: ok    %s (Guard-Run: %s) "%s"\n' "$prog" "$sha" "$run_id" "$subject"
            fi
            ;;
        malformed\ *)
            value="${marker#malformed }"
            violations="${violations}${sha}
"
            printf '%s: FAIL  %s "%s" — malformed guard-log evidence marker (Guard-Run/Evidence-Run value "%s" is neither a bare-hex gitreins run id nor a guard-log timestamp id)\n' \
                "$prog" "$sha" "$subject" "$value"
            ;;
        missing)
            # Contract (b) SCHED-GAP-17098: no trailer at all — fall back to
            # an evidence file under .gitreins/history/ binding the commit to
            # a graded run. A MALFORMED trailer never takes this path.
            ev_run="$(evidence_file_run_id "$sha")"
            if [ -n "$ev_run" ]; then
                printf '%s: ok    %s (evidence file: verdict binds run %s to this commit) "%s"\n' \
                    "$prog" "$sha" "$ev_run" "$subject"
            else
                violations="${violations}${sha}
"
                printf '%s: FAIL  %s "%s" — non-board commit without guard-log evidence: no Guard-Run:/Evidence-Run: trailer and no .gitreins/history verdict file binds this commit to a run\n' \
                    "$prog" "$sha" "$subject"
            fi
            ;;
    esac
done < <(git rev-list "$base_sha..$head_sha")

# ── verdict ──────────────────────────────────────────────────────────────

n_violations="$(printf '%s' "$violations" | grep -c . )"
if [ -z "$violations" ]; then
    n_violations=0
fi

printf '%s: summary — %d product commit(s) checked, %d board-only exempt, %d merge skipped, %d empty-diff skipped\n' \
    "$prog" "$n_product" "$n_board" "$n_merge" "$n_skip"

if [ "$n_violations" -gt 0 ]; then
    printf '%s: FAIL — %d non-board commit(s) lack valid guard-log evidence:\n' "$prog" "$n_violations"
    printf '%s' "$violations" | while IFS= read -r sha; do
        [ -n "$sha" ] || continue
        printf '  - %s (%s)\n' "$sha" "$(git log -1 --format=%s "$sha")"
    done
    printf '%s: add the trailer "Guard-Run: <run-id>" (or "Evidence-Run: <run-id>") from the gitreins guard run that checked the commit — or commit the run'"'"'s .gitreins/history/<date>/<run-id>/verdict.json so its "commit" binding names the sha (SCHED-GAP-17098) — a --no-verify push is exactly what this gate exists to catch (SCHED-GAP-17021).\n' "$prog"
    exit 1
fi

printf '%s: PASS — every non-board commit in %s..%s carries guard-log evidence\n' "$prog" "$base_sha" "$head_sha"
exit 0
