#!/usr/bin/env bash
#
# unit-execstart-target-check-selftest.sh — SCHED-GAP-17010
#
# WHY THIS EXISTS
#   A detector that cannot go red is decoration. This selftest drives the real
#   checker against a stub `systemctl` whose answers it controls, and makes
#   seven claims:
#
#     1. GREEN WHEN EVERY TARGET RESOLVES — absolute path, bare name resolved
#        through the manager PATH, and env-form all report rc 0 with no log
#        file created (a green run must stay silent).
#     2. THE HISTORICAL 203/EXEC GOES RED — a unit whose ExecStart path was
#        deleted from disk exits 1, names the unit, the class and the path, and
#        appends the finding to the log.
#     3. ENV-FORM RESOLVES argv[0], NOT /usr/bin/env — a unit with
#        `path=/usr/bin/env` whose command is absent is red even though
#        /usr/bin/env exists (the path-only check that was green through
#        staging-reaper's nine days), and green when the command IS in the
#        manager PATH (digest.service's `uv` case).
#     4. env FLAGS AND ASSIGNMENTS ARE SKIPPED — `env -i VAR=1 /abs/cmd`
#        resolves to /abs/cmd.
#     5. A NAMED REFUSAL IS A FINDING — LoadState=not-found exits 1 with
#        class=unit-unreadable, never silence, and an empty enabled set exits 3
#        instead of reporting green.
#     6. --unit CHECKS ONLY WHAT IT IS TOLD — a broken unit outside the filter is
#        not reported when another unit is named.
#     7. EVERY EXECSTART COMMAND IS CHECKED — a oneshot unit with two ExecStart
#        commands whose FIRST executable vanished is red; reading only the last
#        command was a silent miss caught in review.
#     8. A VANISHED env BINARY IS RED — an ExecStart path ending in `env` that no
#        longer exists fails; resolving only its argument hid that.
#     9. THE SELFTEST CAN FAIL — a mutated copy of the checker (missing-target
#        downgraded to ok) makes claim 2 fail; if the mutation passes, this
#        selftest is decoration.
#
#   Nothing here touches the live fleet: the stub replaces `systemctl`, every
#   path lives under a mktemp directory.
#
# USAGE
#   ops/unit-execstart-target-check-selftest.sh [--verbose]
#
# EXIT CODES
#   0  every check passed
#   1  at least one check failed
#   2  a required tool is missing

set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CHECK="$HERE/unit-execstart-target-check.sh"
VERBOSE=0
[ "${1-}" = "--verbose" ] && VERBOSE=1

TMP="$(mktemp -d "${TMPDIR:-/tmp}/unit-execstart-selftest.XXXXXX")" || exit 2
trap 'rm -rf "$TMP"' EXIT

PASS=0
FAIL=0
hdr()  { printf '\n%s\n' "== $*"; }
pass() { printf '  PASS  %s\n' "$1"; PASS=$(( PASS + 1 )); }
fail() { printf '  FAIL  %s\n' "$1"; FAIL=$(( FAIL + 1 )); }
note() { [ "$VERBOSE" = 1 ] && printf '        %s\n' "$1"; }

expect_rc()  { if [ "$2" = "$3" ]; then pass "$1 (rc=$3)"; else fail "$1: expected rc $3, got $2"; fi; }
expect_has() { if printf '%s' "$2" | grep -qF -- "$3"; then pass "$1"; else fail "$1: '$3' not in: $2"; fi; }
expect_absent() { if printf '%s' "$2" | grep -qF -- "$3"; then fail "$1: '$3' unexpectedly in: $2"; else pass "$1"; fi; }

for t in bash sed grep awk mktemp; do
  command -v "$t" >/dev/null 2>&1 || { printf 'missing required tool: %s\n' "$t" >&2; exit 2; }
done

mkdir -p "$TMP/bin" "$TMP/fix" "$TMP/envpath" "$TMP/store"

# ---- stub systemctl --------------------------------------------------------
# Answers from $STUB_FIX: `units.txt` (one per line) and `<unit>.props`.
cat > "$TMP/bin/systemctl" <<'STUB'
#!/usr/bin/env bash
fix="${STUB_FIX:?STUB_FIX unset}"
case "$*" in
  *show-environment*) echo "PATH=${STUB_MGR_PATH:-/usr/bin:/bin}"; exit 0 ;;
  *list-unit-files*)  cat "$fix/units.txt" 2>/dev/null; exit 0 ;;
  *show*)
    u=""
    for a in "$@"; do case "$a" in *.service) u="$a" ;; esac; done
    [ -n "$u" ] && [ -r "$fix/$u.props" ] && { cat "$fix/$u.props"; exit 0; }
    echo "LoadState=not-found"; echo "ExecStart=" ; exit 0 ;;
esac
exit 0
STUB
chmod +x "$TMP/bin/systemctl"

export STUB_FIX="$TMP/fix"
export STUB_MGR_PATH="$TMP/envpath:/usr/bin:/bin"

# a real executable to point units at, plus one bare name on the stub PATH
printf '#!/bin/sh\nexit 0\n' > "$TMP/store/present-bin"; chmod +x "$TMP/store/present-bin"
printf '#!/bin/sh\nexit 0\n' > "$TMP/envpath/envonly-bin"; chmod +x "$TMP/envpath/envonly-bin"

unit() { # name loadstate execstart
  printf 'LoadState=%s\nExecStart=%s\n' "$2" "$3" > "$TMP/fix/$1.props"
  grep -qxF "$1" "$TMP/fix/units.txt" 2>/dev/null || echo "$1" >> "$TMP/fix/units.txt"
}

run_check() { # extra args appended
  "$CHECK" --systemctl "$TMP/bin/systemctl" "$@" 2>&1
}

LOG1="$TMP/log-green.txt"

hdr "1. green when every target resolves"
unit good-abs.service loaded "{ path=$TMP/store/present-bin ; argv[]=$TMP/store/present-bin ; ignore_errors=no }"
unit good-bare.service loaded "{ path=envonly-bin ; argv[]=envonly-bin ; ignore_errors=no }"
unit good-env.service loaded "{ path=/usr/bin/env ; argv[]=/usr/bin/env envonly-bin --flag ; ignore_errors=no }"
out=$(run_check --log "$LOG1"); rc=$?
expect_rc "three resolvable units exit 0" "$rc" 0
expect_has "summary reports findings=0" "$out" "SUMMARY checked=3 findings=0"
if [ -e "$LOG1" ]; then fail "green run must not create a findings log (created $LOG1)"; else pass "green run created no findings log"; fi

hdr "2. the historical 203/EXEC goes red"
unit dead-abs.service loaded "{ path=$TMP/store/gone-bin ; argv[]=$TMP/store/gone-bin ; ignore_errors=no }"
LOG2="$TMP/log-red.txt"
out=$(run_check --unit dead-abs.service --log "$LOG2"); rc=$?
expect_rc "unit whose ExecStart path was deleted exits 1" "$rc" 1
expect_has "finding names the unit" "$out" "FINDING unit=dead-abs.service"
expect_has "finding names the class" "$out" "class=missing-target"
expect_has "finding names the path" "$out" "target=$TMP/store/gone-bin"
if [ -s "$LOG2" ] && grep -qF "unit=dead-abs.service" "$LOG2"; then pass "finding appended to the log"; else fail "finding missing from log $LOG2"; fi

hdr "3. env-form resolves argv[0], not /usr/bin/env"
unit env-missing.service loaded "{ path=/usr/bin/env ; argv[]=/usr/bin/env no-such-command-xyz --go ; ignore_errors=no }"
out=$(run_check --unit env-missing.service --log "$TMP/log-env1.txt"); rc=$?
expect_rc "env-form with absent command exits 1" "$rc" 1
expect_has "class is missing-env-target (not missing /usr/bin/env)" "$out" "class=missing-env-target"
expect_absent "does not blame the env binary itself" "$out" "target=/usr/bin/env"
[ -x /usr/bin/env ] && note "/usr/bin/env exists: a path-only check would have been green here"
out=$(run_check --unit good-env.service --log "$TMP/log-env2.txt"); rc=$?
expect_rc "env-form whose command IS in the manager PATH exits 0" "$rc" 0

hdr "4. env flags and assignments are skipped"
unit env-flags.service loaded "{ path=/usr/bin/env ; argv[]=/usr/bin/env -i FOO=bar $TMP/store/present-bin --x ; ignore_errors=no }"
out=$(run_check --unit env-flags.service --log "$TMP/log-env3.txt"); rc=$?
expect_rc "env -i VAR=1 /abs/cmd resolves to /abs/cmd and exits 0" "$rc" 0

hdr "5. named refusals are findings, never silence"
unit ghost.service not-found "ExecStart="
out=$(run_check --unit ghost.service --log "$TMP/log-ghost.txt"); rc=$?
expect_rc "LoadState=not-found exits 1" "$rc" 1
expect_has "class is unit-unreadable" "$out" "class=unit-unreadable"
empty="$TMP/fix-empty"; mkdir -p "$empty"
out=$(STUB_FIX="$empty" "$CHECK" --systemctl "$TMP/bin/systemctl" --log "$TMP/log-empty.txt" 2>&1); rc=$?
expect_rc "empty enabled set exits 3, never green" "$rc" 3

hdr "6. --unit checks only what it is told"
out=$(run_check --unit good-abs.service --log "$TMP/log-filter.txt"); rc=$?
expect_rc "filtered run exits 0" "$rc" 0
expect_absent "unfiltered broken unit is not reported" "$out" "dead-abs.service"

hdr "7. every ExecStart command is checked"
# A oneshot unit may repeat ExecStart; systemd renders both on one property line.
unit multi-dead.service loaded "{ path=$TMP/store/gone-first-bin ; argv[]=$TMP/store/gone-first-bin ; ignore_errors=no } { path=$TMP/store/present-bin ; argv[]=$TMP/store/present-bin ; ignore_errors=no }"
out=$(run_check --unit multi-dead.service --log "$TMP/log-multi.txt"); rc=$?
expect_rc "first of two ExecStart commands missing exits 1" "$rc" 1
expect_has "finding names the vanished first command" "$out" "target=$TMP/store/gone-first-bin"
unit multi-good.service loaded "{ path=$TMP/store/present-bin ; argv[]=$TMP/store/present-bin ; ignore_errors=no } { path=envonly-bin ; argv[]=envonly-bin ; ignore_errors=no }"
out=$(run_check --unit multi-good.service --log "$TMP/log-multi2.txt"); rc=$?
expect_rc "two resolvable ExecStart commands exit 0" "$rc" 0

hdr "8. a vanished env binary is red"
# basename must be `env` to take the env-form branch; the file itself is absent.
unit env-dead.service loaded "{ path=$TMP/store/dead/env ; argv[]=$TMP/store/dead/env /bin/true ; ignore_errors=no }"
out=$(run_check --unit env-dead.service --log "$TMP/log-envdead.txt"); rc=$?
expect_rc "unit whose env binary vanished exits 1" "$rc" 1
expect_has "finding names the vanished env path" "$out" "target=$TMP/store/dead/env"

hdr "9. the selftest can fail (mutation)"
MUT="$TMP/mutant-check.sh"
sed 's/FIND_CLASS="missing-target"/FIND_CLASS="none"/' "$CHECK" > "$MUT"
chmod +x "$MUT"
out=$(STUB_FIX="$STUB_FIX" STUB_MGR_PATH="$STUB_MGR_PATH" "$MUT" --systemctl "$TMP/bin/systemctl" --unit dead-abs.service --log "$TMP/log-mut.txt" 2>&1); rc=$?
if [ "$rc" = 0 ] && ! printf '%s' "$out" | grep -qF "FINDING unit=dead-abs.service"; then
  pass "mutant (missing-target downgraded to ok) no longer reports the dead unit — claim 2 is real"
else
  fail "mutant still reported the dead unit (rc=$rc): claim 2 does not discriminate"
fi

printf '\n%s: %d passed, %d failed\n' "$(basename "$0")" "$PASS" "$FAIL"
[ "$FAIL" -gt 0 ] && exit 1
exit 0
