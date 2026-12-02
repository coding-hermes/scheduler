#!/usr/bin/env bash
# SCHED-GAP-17021 — local push-time guard-evidence gate.
#
# Background: commit 837005ef reached main through `git commit --no-verify`
# with zero guard logs, and nothing downstream could tell. The pre-commit
# guard chain (gitreins guard + lint-guard + board guard) is the fleet's
# audit trail, but it is skippable. scripts/guard-log-enforce.sh is the
# authoritative CI backstop; THIS script is the local pre-push wiring that
# runs the same classifier against exactly the commits a `git push` is about
# to upload, so an ordinary push cannot silently carry an unaudited product
# commit.
#
# Input: the git pre-push protocol on stdin, one line per ref:
#
#     <local-ref> <local-sha> <remote-ref> <remote-sha>
#
# githooks/pre-push (installed per clone via `git config core.hooksPath
# githooks`) feeds the protocol here.
#
# Classification is delegated to scripts/guard-log-enforce.sh — the exact
# classifier CI runs — so the local gate and the CI gate cannot drift:
#   - merge commits, empty diffs and empty push ranges are skipped;
#   - board-only paths (.coding-hermes/, .gitreins/, docs/, *.md) are exempt;
#   - every other commit needs a `Guard-Run: <run-id>` / `Evidence-Run:
#     <run-id>` trailer, or an in-tree .gitreins/history/<date>/<run-id>/
#     verdict.json whose "commit" field binds the sha.
# Nothing here runs the test suite: the work is git plumbing over the pushed
# range (well under a second for a normal push).
#
# Deliberate, named override:
#
#     CODING_HERMES_SKIP_PUSH_GUARD="<reason>" git push ...
#
# An EMPTY or whitespace-only reason is refused. A named reason lets the push
# through and appends one audit line (UTC timestamp, refs, offending commits,
# reason) to .gitreins/logs/push-guard-override.log — override the path with
# CODING_HERMES_PUSH_GUARD_LOG. Board-only [ci skip] bookkeeping commits
# never need the override: they are exempt by path.
#
# Exit: 0 allow; 1 refuse; 2 invocation error (bad hook input or a missing
#       classifier — fail closed).

set -u

prog="pre-push-guard"
ZERO="0000000000000000000000000000000000000000"

REPO_ROOT="$(git rev-parse --show-toplevel 2>/dev/null)" || REPO_ROOT=""
if [ -z "$REPO_ROOT" ]; then
    printf '%s: FAIL — not inside a git work tree; refusing (fail-closed)\n' "$prog" >&2
    exit 2
fi
cd "$REPO_ROOT" || exit 2

ENFORCE="$REPO_ROOT/scripts/guard-log-enforce.sh"
if [ ! -f "$ENFORCE" ]; then
    printf '%s: FAIL — classifier missing at %s; refusing (fail-closed: the push gate cannot run)\n' \
        "$prog" "$ENFORCE" >&2
    exit 2
fi

OVERRIDE_LOG="${CODING_HERMES_PUSH_GUARD_LOG:-$REPO_ROOT/.gitreins/logs/push-guard-override.log}"

is_zero() {
    case "${1:-}" in
        ''|*[!0]*) return 1 ;;
        *) return 0 ;;
    esac
}

STDIN_COPY="$(mktemp "${TMPDIR:-/tmp}/pre-push-guard.XXXXXX")" || {
    printf '%s: FAIL — cannot create a temp file; refusing (fail-closed)\n' "$prog" >&2
    exit 2
}
trap 'rm -f "$STDIN_COPY"' EXIT HUP INT TERM
cat >"$STDIN_COPY"

refs_seen=0
failures=0
override_refs=""

while read -r local_ref local_sha remote_ref remote_sha; do
    [ -n "${local_sha:-}" ] || continue
    refs_seen=$((refs_seen + 1))

    if is_zero "$local_sha"; then
        printf '%s: skip  %s (ref deletion; no commits uploaded)\n' "$prog" "$remote_ref"
        continue
    fi

    base="$remote_sha"
    if is_zero "$base"; then
        # New branch/tag on the remote: keep the all-zero sentinel so the
        # classifier falls back to merge-base(<head>, origin/main).
        base="$ZERO"
    elif ! git rev-parse --verify --quiet "${base}^{commit}" >/dev/null 2>&1; then
        printf '%s: note  %s — remote tip %s is not present locally; falling back to merge-base(origin/main)\n' \
            "$prog" "$remote_ref" "$base"
        base="$ZERO"
    fi

    printf '%s: checking %s (%s: %s..%s)\n' "$prog" "$remote_ref" "$local_ref" "$base" "$local_sha"
    out="$(bash "$ENFORCE" "$base" "$local_sha" 2>&1)"
    rc=$?
    printf '%s\n' "$out"

    if [ "$rc" -eq 0 ]; then
        continue
    fi

    failures=$((failures + 1))
    bad="$(printf '%s\n' "$out" \
        | sed -nE 's/.*: FAIL  ([0-9a-f]{40}) .*/\1/p' \
        | sort -u | tr '\n' ' ')"
    bad="${bad% }"
    [ -n "$bad" ] || bad="<unidentified commit(s)>"
    override_refs="${override_refs}${remote_ref}[${bad}];"
done <"$STDIN_COPY"

if [ "$refs_seen" -eq 0 ]; then
    printf '%s: SKIP — no refs on stdin (nothing to push)\n' "$prog"
    exit 0
fi

if [ "$failures" -eq 0 ]; then
    printf '%s: PASS — every pushed commit carries guard evidence (or is exempt)\n' "$prog"
    if [ -n "${CODING_HERMES_SKIP_PUSH_GUARD:-}" ]; then
        printf '%s: note — CODING_HERMES_SKIP_PUSH_GUARD is set but was not needed for this push\n' "$prog"
    fi
    exit 0
fi

printf '\n%s: REFUSED — %d ref(s) would upload commits with no guard evidence.\n' "$prog" "$failures"
printf '%s: recovery (pick one):\n' "$prog"
printf '  - run `gitreins guard` against the commit tree, then amend the commit so its\n'
printf '    FINAL paragraph carries the run id: `Guard-Run: <run-id>` (the\n'
printf '    .gitreins/history/<date>/<run-id> dir name or the gitreins guard log id);\n'
printf '  - or commit the run'"'"'s .gitreins/history/<date>/<run-id>/verdict.json whose\n'
printf '    "commit" field binds the offending sha (no message edit needed);\n'
printf '  - a board-only [ci skip] bookkeeping commit needs none of this — it is exempt.\n'
printf '%s: deliberate override (named reason required, logged to %s):\n' "$prog" "$OVERRIDE_LOG"
printf '  CODING_HERMES_SKIP_PUSH_GUARD="<reason>" git push ...\n'

reason="${CODING_HERMES_SKIP_PUSH_GUARD:-}"
if [ -z "$(printf '%s' "$reason" | tr -d '[:space:]')" ]; then
    if [ -n "${CODING_HERMES_SKIP_PUSH_GUARD+x}" ]; then
        printf '%s: override REFUSED — CODING_HERMES_SKIP_PUSH_GUARD is set but empty; name a reason (it is logged).\n' "$prog"
    fi
    exit 1
fi

# Keep the audit line one physical line even if the reason carries newlines.
reason_one_line="$(printf '%s' "$reason" | tr '\n\r' '  ')"
mkdir -p "$(dirname "$OVERRIDE_LOG")" 2>/dev/null || {
    printf '%s: override REFUSED — cannot create the log directory for %s\n' "$prog" "$OVERRIDE_LOG" >&2
    exit 1
}
ts="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
printf 'ts=%s refs=%s reason=%s\n' "$ts" "$override_refs" "$reason_one_line" >>"$OVERRIDE_LOG" || {
    printf '%s: override REFUSED — cannot append to %s\n' "$prog" "$OVERRIDE_LOG" >&2
    exit 1
}
printf '%s: OVERRIDE ACCEPTED — reason: %s\n' "$prog" "$reason"
printf '%s: override logged to %s\n' "$prog" "$OVERRIDE_LOG"
exit 0
