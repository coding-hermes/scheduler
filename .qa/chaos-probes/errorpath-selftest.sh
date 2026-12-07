#!/usr/bin/env bash
# Selftest for errorpath.sh (QA-CHS-187-R2). Exercises the probe's contract
# arms with FAKE schedulerd binaries and a stub `go` on PATH — no real
# toolchain, no network, hermetic scratch dirs only.
#
# Arms:
#   (a) GREEN: stub binary exits nonzero and names the config path for
#       both cases  -> probe exits 0.
#   (b) RED A (silent boot): stub exits 0 with no diagnostic -> probe nonzero.
#   (c) RED B (bare stack): stub exits nonzero but never names the config
#       path -> probe nonzero.
#   (d) SELF-PROVISION: scratch copy of the probe with NO binary and a stub
#       `go` that builds a fake binary at bin/schedulerd -> probe proceeds
#       past provisioning; stub `go` that fails -> probe exits 2 with a
#       diagnostic. Also covers the explicit-$1 missing-path contract
#       refusal and empty-$1 falls back to the default/self-provision arm.
set -u

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROBE="$HERE/errorpath.sh"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

PASS=0
FAIL=0
report() {   # report <arm-name> <ok-flag: 1=arm passed, 0=arm failed>
    if [ "$2" -eq 1 ]; then
        echo "SELFTEST: PASS $1"
        PASS=$((PASS + 1))
    else
        echo "SELFTEST: FAIL $1"
        FAIL=$((FAIL + 1))
    fi
}

# Stub schedulerd whose behaviour is selectable via its basename:
#   *green*  exits 7, diagnostic names the --config path
#   *silent* exits 0, no output (silent boot)
#   *bare*   exits 3, output names nothing (bare stack)
make_stub_schedulerd() {   # make_stub_schedulerd <dest> <kind>
    case "$2" in
    green)
        cat >"$1" <<'STUB'
#!/usr/bin/env bash
cfg=""
prev=""
for a in "$@"; do
    [ "$prev" = "--config" ] && cfg="$a"
    prev="$a"
done
echo "FATAL: stat config $cfg" >&2
exit 7
STUB
        ;;
    silent)
        cat >"$1" <<'STUB'
#!/usr/bin/env bash
exit 0
STUB
        ;;
    bare)
        cat >"$1" <<'STUB'
#!/usr/bin/env bash
echo "panic: runtime error: slice bounds out of range"
exit 3
STUB
        ;;
    *)
        echo "selftest: unknown stub kind '$2'" >&2
        return 1
        ;;
    esac
    chmod +x "$1"
}

# Stub `go` whose behaviour is selectable via its directory name:
#   ok   `go build -o <path> ./cmd/schedulerd` writes a green stub binary at <path>
#   fail exits 1 without writing anything
make_stub_go() {   # make_stub_go <dir> <kind>
    mkdir -p "$1"
    cat >"$1/go" <<'STUB'
#!/usr/bin/env bash
out=""
prev=""
for a in "$@"; do
    [ "$prev" = "-o" ] && out="$a"
    prev="$a"
done
if [ "${STUB_GO_MODE:-ok}" = "fail" ]; then
    echo "stub-go: simulated toolchain failure: go: no such module 'cmd/schedulerd'" >&2
    exit 1
fi
if [ -z "$out" ]; then
    echo "stub-go: no -o argument seen in: $*" >&2
    exit 1
fi
mkdir -p "$(dirname "$out")"
cat >"$out" <<'BIN'
#!/usr/bin/env bash
cfg=""
prev=""
for a in "$@"; do
    [ "$prev" = "--config" ] && cfg="$a"
    prev="$a"
done
echo "FATAL: stat config $cfg" >&2
exit 7
BIN
chmod +x "$out"
exit 0
STUB
    chmod +x "$1/go"
}

# --- (a) GREEN arm ----------------------------------------------------------
GREEN_STUB="$WORK/stub-green"
make_stub_schedulerd "$GREEN_STUB" green
out="$(bash "$PROBE" "$GREEN_STUB" 2>&1)"
rc=$?
ok=1
[ "$rc" -eq 0 ] || ok=0
case "$out" in
*"case=absent-config"*) ;;
*) ok=0 ;;
esac
case "$out" in
*"RESULT=PASS"*) ;;
*) ok=0 ;;
esac
report "green-arm: green stub names config for both cases -> probe exits 0" "$ok"

# --- (b) RED arm A: silent boot ---------------------------------------------
SILENT_STUB="$WORK/stub-silent"
make_stub_schedulerd "$SILENT_STUB" silent
out="$(bash "$PROBE" "$SILENT_STUB" 2>&1)"
rc=$?
ok=1
[ "$rc" -ne 0 ] || ok=0
case "$out" in
*"exited 0 cleanly"*) ;;
*) ok=0 ;;
esac
report "red-arm-A: silent-boot stub -> probe exits nonzero with diagnostic" "$ok"

# --- (c) RED arm B: bare stack ----------------------------------------------
BARE_STUB="$WORK/stub-bare"
make_stub_schedulerd "$BARE_STUB" bare
out="$(bash "$PROBE" "$BARE_STUB" 2>&1)"
rc=$?
ok=1
[ "$rc" -ne 0 ] || ok=0
case "$out" in
*"no diagnostic names the config path"*) ;;
*) ok=0 ;;
esac
report "red-arm-B: bare-stack stub -> probe exits nonzero with diagnostic" "$ok"

# --- (d) SELF-PROVISION arm: stub `go` builds -------------------------------
REPO="$WORK/repo-ok"
mkdir -p "$REPO/.qa/chaos-probes"
cp "$PROBE" "$REPO/.qa/chaos-probes/errorpath.sh"
GO_OK="$WORK/stub-go-ok"
make_stub_go "$GO_OK" ok
out="$(cd "$REPO" && env PATH="$GO_OK:$PATH" STUB_GO_MODE=ok bash "$REPO/.qa/chaos-probes/errorpath.sh" 2>&1)"
rc=$?
ok=1
[ "$rc" -eq 0 ] || ok=0
case "$out" in
*"self-provisioned binary"*) ;;
*) ok=0 ;;
esac
case "$out" in
*"case=absent-config"*) ;;   # probe proceeded PAST provisioning
*) ok=0 ;;
esac
case "$out" in
*"RESULT=PASS"*) ;;
*) ok=0 ;;
esac
[ -x "$REPO/bin/schedulerd" ] || ok=0
report "self-provision-arm: stub go builds fake binary -> probe proceeds past provisioning" "$ok"

# --- (d2) SELF-PROVISION arm: stub `go` fails -> exit 2 + diagnostic --------
REPO2="$WORK/repo-fail"
mkdir -p "$REPO2/.qa/chaos-probes"
cp "$PROBE" "$REPO2/.qa/chaos-probes/errorpath.sh"
GO_FAIL="$WORK/stub-go-fail"
make_stub_go "$GO_FAIL" fail
out="$(cd "$REPO2" && env PATH="$GO_FAIL:$PATH" STUB_GO_MODE=fail bash "$REPO2/.qa/chaos-probes/errorpath.sh" 2>&1)"
rc=$?
ok=1
[ "$rc" -eq 2 ] || ok=0
case "$out" in
*"self-provision failed"*) ;;
*) ok=0 ;;
esac
case "$out" in
*"go build -o bin/schedulerd ./cmd/schedulerd"*) ;;   # diagnostic names the failed step
*) ok=0 ;;
esac
[ ! -e "$REPO2/bin/schedulerd" ] || ok=0
report "self-provision-arm: failing stub go -> probe exits 2 with step-naming diagnostic" "$ok"

# --- (e) explicit-$1 contract: missing explicit path is refused -------------
out="$(bash "$PROBE" "$WORK/does-not-exist" 2>&1)"
rc=$?
ok=1
[ "$rc" -eq 2 ] || ok=0
case "$out" in
*"PROBE-ERROR: binary not executable"*) ;;
*) ok=0 ;;
esac
report "explicit-\$1-arm: missing explicit path refused with PROBE-ERROR exit 2" "$ok"

# --- (f) empty $1 falls back to the default path (self-provision semantics) --
REPO3="$WORK/repo-emptyarg"
mkdir -p "$REPO3/.qa/chaos-probes"
cp "$PROBE" "$REPO3/.qa/chaos-probes/errorpath.sh"
out="$(cd "$REPO3" && env PATH="$GO_OK:$PATH" STUB_GO_MODE=ok bash "$REPO3/.qa/chaos-probes/errorpath.sh" "" 2>&1)"
rc=$?
ok=1
[ "$rc" -eq 0 ] || ok=0
case "$out" in
*"self-provisioned binary"*) ;;
*) ok=0 ;;
esac
report "empty-\$1-arm: empty \$1 falls back to default path and self-provisions" "$ok"

echo "SELFTEST: RESULT total=$((PASS + FAIL)) pass=$PASS fail=$FAIL"
[ "$FAIL" -eq 0 ]
