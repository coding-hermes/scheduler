#!/usr/bin/env bash
# QA-CHS-192: snapshot the documented HOME-relative scheduler WAL database,
# corrupt only the snapshot, and require schedulerd to refuse it loudly.
# Usage: corruption.sh [path-to-schedulerd]. Exit 0 means the expected
# corruption refusal was observed (PASS, with PROBE: PASS as the first stdout
# line); exit 1 means schedulerd booted, timed out, or failed without the
# expected database-init diagnostic (SDK misbehavior); exit 2 means an
# environment gap (binary build, database bootstrap, copy, or snapshot failed).
# Run with an isolated HOME on shared hosts: the source may be large. The
# source files are only read, never opened by SQLite or modified by this probe.
set -u
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
BIN="${1:-$REPO_ROOT/bin/schedulerd}"
if [ -z "${HOME:-}" ]; then
    echo "PROBE-ERROR: HOME must be set" >&2
    exit 2
fi
SOURCE="$HOME/.hermes/coding-hermes/scheduler.db"
if [ ! -x "$BIN" ]; then
    if ! mkdir -p "$(dirname "$BIN")"; then
        echo "PROBE-ERROR: cannot create binary directory for $BIN" >&2
        exit 2
    fi
    BIN="$(cd "$(dirname "$BIN")" && pwd)/$(basename "$BIN")"
    echo "PROBE: building schedulerd binary=$BIN" >&2
    build_out="$(cd "$REPO_ROOT" && go build -o "$BIN" ./cmd/schedulerd 2>&1)"
    build_rc=$?
    if [ -n "$build_out" ]; then
        printf '%s\n' "$build_out" >&2
    fi
    if [ "$build_rc" -ne 0 ]; then
        echo "PROBE-ERROR: go build failed for schedulerd=$BIN exit=$build_rc" >&2
        exit 2
    fi
    if [ ! -x "$BIN" ]; then
        echo "PROBE-ERROR: go build did not produce executable schedulerd=$BIN" >&2
        exit 2
    fi
fi
BIN="$(cd "$(dirname "$BIN")" && pwd)/$(basename "$BIN")"
PROBE_TMP="$(mktemp -d)" || exit 2
trap 'rm -rf "$PROBE_TMP"' EXIT
mkdir -p "$PROBE_TMP/home" || exit 2
if [ ! -f "$SOURCE" ]; then
    SCRATCH_HOME="$(mktemp -d "$PROBE_TMP/bootstrap-home.XXXXXX")" || {
        echo "PROBE-ERROR: cannot create scratch HOME for database bootstrap" >&2
        exit 2
    }
    BOOTSTRAP_DB="$SCRATCH_HOME/.hermes/coding-hermes/scheduler.db"
    # A healthy daemon keeps running until timeout 8 stops it. Any exit is
    # acceptable only if it leaves a database for the read-only snapshot.
    bootstrap_out="$(env -i HOME="$SCRATCH_HOME" PATH="$PATH" timeout 8 "$BIN" --simulate --db "$BOOTSTRAP_DB" --log-file "$SCRATCH_HOME/boot.log" --listen 127.0.0.1:0 --gateway-url '' --duckbrain-url http://127.0.0.1:9 2>&1)"
    bootstrap_rc=$?
    printf '%s\n' "$bootstrap_out" >"$SCRATCH_HOME/boot-output.log" || exit 2
    if [ ! -f "$BOOTSTRAP_DB" ]; then
        echo "PROBE-ERROR: schedulerd bootstrap did not create database=$BOOTSTRAP_DB exit=$bootstrap_rc" >&2
        printf '%s\n' "$bootstrap_out" >&2
        exit 2
    fi
    SOURCE="$BOOTSTRAP_DB"
    echo "PROBE: bootstrapped runtime db at $SOURCE" >&2
fi
COPY="$PROBE_TMP/source.db"
DB="$PROBE_TMP/corrupted/scheduler.db"
mkdir -p "$(dirname "$DB")" || exit 2
# Copy the main file and WAL together. SQLite opens only the private copies;
# its backup API materializes a self-contained snapshot including WAL frames.
if ! cp -- "$SOURCE" "$COPY"; then
    echo "PROBE-ERROR: cannot copy database=$SOURCE" >&2; exit 2
fi
if [ -f "$SOURCE-wal" ] && ! cp -- "$SOURCE-wal" "$COPY-wal"; then
    echo "PROBE-ERROR: cannot copy WAL for database=$SOURCE" >&2; exit 2
fi
if ! python3 - "$COPY" "$DB" <<'PY'
import sqlite3, sys
try:
    with sqlite3.connect(sys.argv[1]) as source, sqlite3.connect(sys.argv[2]) as dest:
        source.backup(dest)
        if dest.execute('PRAGMA quick_check').fetchone() != ('ok',):
            raise ValueError('snapshot failed quick_check')
except Exception as exc:
    print('PROBE-ERROR: snapshot database=%s: %s' % (sys.argv[1], exc), file=sys.stderr)
    sys.exit(1)
PY
then
    echo "PROBE-ERROR: could not snapshot database=$SOURCE (the source may have changed during copy)" >&2; exit 2
fi
# Preserve the SQLite header but remove all pages. Do not include the WAL: it
# could repair the damage and turn the intended refusal into a normal boot.
if ! truncate -s 100 "$DB"; then
    echo "PROBE-ERROR: cannot truncate scratch database=$DB" >&2; exit 2
fi
echo "PROBE: source database=$SOURCE scratch database=$DB binary=$BIN" >&2
# Empty environment and scratch HOME prevent host config, tokens, or daemon state
# from being inherited. Explicit paths and simulation keep any unexpected boot isolated.
out="$(env -i HOME="$PROBE_TMP/home" PATH="$PATH" timeout 30 "$BIN" --simulate --db "$DB" --log-file "$PROBE_TMP/daemon.log" --listen 127.0.0.1:0 --gateway-url '' --duckbrain-url http://127.0.0.1:9 2>&1)"
rc=$?
if [ "$rc" -eq 0 ] || [ "$rc" -eq 124 ] || [ "$rc" -eq 137 ]; then
    printf '%s\n' "$out"
    echo "PROBE: FAIL database=$DB expected refusal, exit=$rc" >&2
    exit 1
fi
case "$out" in
    *"database init:"*)
        echo "PROBE: PASS database=$DB refused corrupted snapshot exit=$rc"
        printf '%s\n' "$out"
        exit 0
        ;;
    *)
        printf '%s\n' "$out"
        echo "PROBE: FAIL database=$DB expected database-init refusal diagnostic, exit=$rc" >&2
        exit 1
        ;;
esac
