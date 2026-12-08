#!/usr/bin/env bash
# Hermetic RED/GREEN checks for the fleet snapshot freshness gate.
set -u
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
CHECK="${FLEET_DOC_CHECK_SCRIPT:-$ROOT/scripts/check_fleet_doc_freshness.py}"
TMP_ROOT="$(mktemp -d)"
trap 'rm -rf "$TMP_ROOT"' EXIT
unset FLEET_DOC_MAX_AGE_DAYS
DOC="$TMP_ROOT/fleet.md"
OUT="$TMP_ROOT/out"
FAIL=0

stamp() {
    printf '# Fleet\n\n**Generated %s from the live schedulerd API**\n' "$1" > "$DOC"
}

stamp "$(date -u -d '15 days ago' '+%Y-%m-%d %H:%M UTC')"
if python3 "$CHECK" "$DOC" >"$OUT" 2>&1; then
    echo 'FAIL: stale stamp passed'; FAIL=1
elif ! grep -Fq "$DOC" "$OUT"; then
    echo 'FAIL: stale error does not name file'; FAIL=1
else
    echo 'PASS: stale stamp rejected and file named'
fi
stamp "$(date -u '+%Y-%m-%d %H:%M UTC')"
if python3 "$CHECK" "$DOC" >"$OUT" 2>&1; then
    echo 'PASS: fresh stamp accepted'
else
    echo 'FAIL: fresh stamp rejected'; cat "$OUT"; FAIL=1
fi
printf '# no stamp\n' > "$DOC"
if python3 "$CHECK" "$DOC" >"$OUT" 2>&1; then
    echo 'FAIL: missing stamp passed'; FAIL=1
else
    echo 'PASS: missing stamp rejected'
fi
if FLEET_DOC_MAX_AGE_DAYS=off python3 "$CHECK" "$DOC" >"$OUT" 2>&1 && grep -q SKIP "$OUT"; then
    echo 'PASS: explicit override reports skip'
else
    echo 'FAIL: explicit override'; FAIL=1
fi
exit "$FAIL"
