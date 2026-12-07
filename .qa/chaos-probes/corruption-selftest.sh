#!/usr/bin/env bash
# Hermetic red/green checks for corruption.sh. Stub schedulerd binaries keep
# every arm fast and isolated from the network, real daemons, and the real HOME.
set -u

PROBE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/corruption.sh"
TEST_TMP="$(mktemp -d)" || exit 2
trap 'rm -rf "$TEST_TMP"' EXIT
FAILURES=0
RUN_RC=0
RUN_DIR=""

make_source_db() {
    local home="$1"
    local db="$home/.hermes/coding-hermes/scheduler.db"
    mkdir -p "$(dirname "$db")" || return 1
    python3 - "$db" <<'PY'
import sqlite3
import sys

with sqlite3.connect(sys.argv[1]) as db:
    db.execute("CREATE TABLE selftest_marker (value TEXT)")
    db.execute("INSERT INTO selftest_marker VALUES ('unchanged')")
PY
}

invoke_probe() {
    local home="$1"
    local bin="$2"
    local path="$3"
    RUN_DIR="$4"
    mkdir -p "$RUN_DIR" || return 1
    HOME="$home" PATH="$path" "$PROBE" "$bin" >"$RUN_DIR/stdout" 2>"$RUN_DIR/stderr"
    RUN_RC=$?
}

show_output() {
    echo "--- stdout ---"
    cat "$RUN_DIR/stdout"
    echo "--- stderr ---"
    cat "$RUN_DIR/stderr"
}

expect_rc() {
    local expected="$1"
    if [ "$RUN_RC" -ne "$expected" ]; then
        echo "expected exit=$expected, got exit=$RUN_RC"
        show_output
        return 1
    fi
}

expect_first_stdout_pass() {
    local first=""
    IFS= read -r first <"$RUN_DIR/stdout" || true
    case "$first" in
        "PROBE: PASS"*) ;;
        *)
            echo "first stdout line is not PROBE: PASS: $first"
            show_output
            return 1
            ;;
    esac
}

expect_text() {
    local file="$1"
    local text="$2"
    if ! grep -F -- "$text" "$file" >/dev/null; then
        echo "missing text '$text' in $file"
        show_output
        return 1
    fi
}

pass_arm() {
    local dir="$TEST_TMP/pass"
    local home="$dir/home"
    local bin="$dir/schedulerd"
    mkdir -p "$dir"
    make_source_db "$home" || return 1
    cp "$home/.hermes/coding-hermes/scheduler.db" "$dir/source.before" || return 1
    cat >"$bin" <<'SH'
#!/usr/bin/env bash
echo 'FATAL: database init: database disk image is malformed'
exit 7
SH
    chmod +x "$bin" || return 1
    invoke_probe "$home" "$bin" "$PATH" "$dir/run" || return 1
    expect_rc 0 || return 1
    expect_first_stdout_pass || return 1
    cmp -s "$dir/source.before" "$home/.hermes/coding-hermes/scheduler.db" || {
        echo "source database changed"
        return 1
    }
}

misbehavior_arm() {
    local dir="$TEST_TMP/misbehavior"
    local home="$dir/home"
    local bin="$dir/schedulerd"
    mkdir -p "$dir"
    make_source_db "$home" || return 1
    cat >"$bin" <<'SH'
#!/usr/bin/env bash
exit 0
SH
    chmod +x "$bin" || return 1
    invoke_probe "$home" "$bin" "$PATH" "$dir/run" || return 1
    expect_rc 1 || return 1
    expect_text "$RUN_DIR/stderr" "expected refusal" || return 1
}

gap_arm() {
    local dir="$TEST_TMP/gap"
    local home="$dir/home"
    local bin="$dir/missing/schedulerd"
    local tools="$dir/tools"
    mkdir -p "$home" "$tools"
    cat >"$tools/go" <<'SH'
#!/usr/bin/env bash
echo 'stub go: deliberate build failure' >&2
exit 1
SH
    chmod +x "$tools/go" || return 1
    invoke_probe "$home" "$bin" "$tools:$PATH" "$dir/run" || return 1
    expect_rc 2 || return 1
    expect_text "$RUN_DIR/stderr" "go build failed" || return 1
}

self_provision_arm() {
    local dir="$TEST_TMP/self-provision"
    local home="$dir/home"
    local bin="$dir/built/schedulerd"
    local tools="$dir/tools"
    mkdir -p "$home" "$tools"
    cat >"$tools/go" <<'SH'
#!/usr/bin/env bash
set -u
out=""
while [ "$#" -gt 0 ]; do
    if [ "$1" = "-o" ]; then
        out="$2"
        shift 2
    else
        shift
    fi
done
[ -n "$out" ] || exit 1
cat >"$out" <<'STUB'
#!/usr/bin/env bash
set -u
db=""
while [ "$#" -gt 0 ]; do
    if [ "$1" = "--db" ]; then
        db="$2"
        shift 2
    else
        shift
    fi
done
case "$db" in
    */.hermes/coding-hermes/scheduler.db)
        mkdir -p "$(dirname "$db")" || exit 1
        : >"$db" || exit 1
        echo "stub schedulerd: scratch bootstrap complete"
        exit 124
        ;;
    *)
        echo 'FATAL: database init: database disk image is malformed'
        exit 9
        ;;
esac
STUB
chmod +x "$out"
SH
    chmod +x "$tools/go" || return 1
    invoke_probe "$home" "$bin" "$tools:$PATH" "$dir/run" || return 1
    expect_rc 0 || return 1
    expect_first_stdout_pass || return 1
    expect_text "$RUN_DIR/stderr" "PROBE: bootstrapped runtime db at " || return 1
    if [ -e "$home/.hermes" ]; then
        echo "bootstrap wrote into the caller's HOME"
        return 1
    fi
}

timeout_arm() {
    local dir="$TEST_TMP/timeout"
    local home="$dir/home"
    local bin="$dir/schedulerd"
    mkdir -p "$dir"
    make_source_db "$home" || return 1
    cat >"$bin" <<'SH'
#!/usr/bin/env bash
exit 124
SH
    chmod +x "$bin" || return 1
    invoke_probe "$home" "$bin" "$PATH" "$dir/run" || return 1
    expect_rc 1 || return 1
    expect_text "$RUN_DIR/stderr" "expected refusal" || return 1
}

run_arm() {
    local name="$1"
    local fn="$2"
    if "$fn"; then
        echo "SELFTEST: PASS arm=$name"
    else
        echo "SELFTEST: FAIL arm=$name"
        FAILURES=$((FAILURES + 1))
    fi
}

run_arm "observed-refusal" pass_arm
run_arm "silent-boot-misbehavior" misbehavior_arm
run_arm "build-gap" gap_arm
run_arm "self-provision-and-bootstrap" self_provision_arm
run_arm "timeout-misbehavior" timeout_arm

if [ "$FAILURES" -ne 0 ]; then
    echo "SELFTEST: RESULT=FAIL failures=$FAILURES"
    exit 1
fi
echo "SELFTEST: RESULT=PASS arms=5"
