#!/usr/bin/env bash
#
# unit-execstart-target-check.sh — SCHED-GAP-17010
#
# WHY THIS EXISTS
#   staging-reaper.service ran 203/EXEC every 30 minutes for nine days. Nothing
#   alerted: the existing liveness surface (ops/hop-liveness-watch.sh) reads
#   LoadState / ActiveState / Result from systemd, and a unit whose binary was
#   deleted from disk still reports LoadState=loaded, ActiveState=inactive and
#   Result=success. The unit looked "politely down", not broken.
#
#   This check asks the question liveness cannot: does the executable each
#   ENABLED user unit names in ExecStart still exist on disk, resolvable in the
#   environment the user manager will actually hand the unit?
#
# WHAT IT DOES
#   For every enabled user service unit (or each --unit named), it reads
#   LoadState and ExecStart from systemd and resolves EVERY command in
#   ExecStart (a oneshot unit may repeat the directive):
#
#     direct  path=/usr/local/bin/foo -> must be a regular executable file
#     env     path=/usr/bin/env ...   -> argv[0] after `env` must resolve
#             (VAR=value assignments and env flags are skipped) either as an
#             absolute path or through the USER MANAGER's PATH
#             (`systemctl --user show-environment`), never the caller's PATH —
#             that distinction is the whole digest.service case: /usr/bin/env uv
#             is 127 because ~/.local/bin is not in the manager's PATH.
#
#   Findings (exit 1, one line each, appended to the log):
#     missing-target      the direct ExecStart path is absent or not executable
#     missing-env-target  env-form argv[0] does not resolve
#     no-env-command      env-form with no command after the flags/assignments
#     unit-unreadable     LoadState=not-found/unreadable — a named refusal,
#                         never silence
#
# USAGE
#   ops/unit-execstart-target-check.sh [options]
#
#     --unit NAME          check only this unit (repeatable; default: every
#                          enabled user service unit)
#     --extra-target PATH  check PATH as if a unit named it (repeatable; used
#                          by the selftest's red proof on a live host)
#     --systemctl PATH     systemctl binary to use (selftest stub hook)
#     --log PATH           findings log (default ~/.hermes/logs/unit-execstart-target-check.log)
#     --no-log             do not append to the log
#     --json               print one summary object on stdout
#     --verbose            print one line per checked unit, present or not
#     -h | --help
#
# EXIT CODES
#   0  every checked target resolves
#   1  at least one finding (missing / unresolved / unreadable)
#   2  usage error
#   3  cannot read unit state (no systemctl, manager environment unreadable)
#
# This is a detector. It never starts, stops, enables or disables anything.

set -uo pipefail

SYSTEMCTL="${UNIT_CHECK_SYSTEMCTL:-systemctl}"
LOG="${UNIT_CHECK_LOG:-$HOME/.hermes/logs/unit-execstart-target-check.log}"
NOLOG=0
JSON=0
VERBOSE=0
UNITS=""
EXTRA=""

usage() { sed -n '/^# USAGE/,/^# EXIT CODES/p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//; s/^#$//'; }
die()   { printf 'unit-execstart-target-check: %s\n' "$1" >&2; exit 3; }

while [ $# -gt 0 ]; do
  case "$1" in
    --unit)         UNITS="${UNITS} ${2:?--unit needs a name}"; shift 2 ;;
    --extra-target) EXTRA="${EXTRA} ${2:?--extra-target needs a path}"; shift 2 ;;
    --systemctl)    SYSTEMCTL="${2:?--systemctl needs a path}"; shift 2 ;;
    --log)          LOG="${2:?--log needs a path}"; shift 2 ;;
    --no-log)       NOLOG=1; shift ;;
    --json)         JSON=1; shift ;;
    --verbose)      VERBOSE=1; shift ;;
    -h|--help)      usage; exit 0 ;;
    *)              printf 'unit-execstart-target-check: unknown argument %s\n' "$1" >&2; exit 2 ;;
  esac
done

command -v "$SYSTEMCTL" >/dev/null 2>&1 || die "systemctl not found ($SYSTEMCTL) — cannot read unit state"

# The environment the USER MANAGER will give the unit. Falling back to the
# caller's PATH would green a unit that is 127 in production, so a manager
# whose environment cannot be read is a hard failure (rc 3), not a guess.
MGR_PATH=$("$SYSTEMCTL" --user show-environment 2>/dev/null | sed -n 's/^PATH=//p' | head -1)
[ -n "$MGR_PATH" ] || die "cannot read user manager environment (systemctl --user show-environment) — refusing to fall back to the caller's PATH"

log() {
  printf '%s unit-execstart-target-check: %s\n' "$(date '+%Y-%m-%d %H:%M:%S')" "$*"
}

logmsg() {
  local msg="$*"
  if [ "$NOLOG" = 0 ]; then
    mkdir -p "$(dirname "$LOG")" 2>/dev/null && log "$msg" >>"$LOG"
  fi
}

resolve_in_manager_path() { # name -> absolute path or rc 1
  local name="$1" d
  [ -n "$name" ] || return 1
  case "$name" in
    */*) [ -f "$name" ] && [ -x "$name" ] && { printf '%s' "$name"; return 0; }; return 1 ;;
  esac
  local oldifs="$IFS"
  IFS=:
  for d in $MGR_PATH; do
    [ -n "$d" ] || continue
    if [ -f "$d/$name" ] && [ -x "$d/$name" ]; then
      IFS="$oldifs"; printf '%s' "$d/$name"; return 0
    fi
  done
  IFS="$oldifs"
  return 1
}

# Extract the first non-flag, non-assignment token from an env argv list.
env_command() { # argv-string -> command token (rc 1 if none)
  local argv="$1"
  # shellcheck disable=SC2086  # deliberate word split: systemd already tokenised argv
  set -- $argv
  shift 2>/dev/null || true            # drop the `env` (or /usr/bin/env) token
  while [ $# -gt 0 ]; do
    case "$1" in
      -i|--ignore-environment|-0|--null)          shift ;;
      -u|--unset|-C|--chdir|-P|--path|-S|--split-string) shift 2 ;;
      -*)                                          shift ;;
      *=*)                                         shift ;;
      *)  printf '%s' "$1"; return 0 ;;
    esac
  done
  return 1
}

# One ExecStart command block -> FIND_CLASS ("") when it resolves, else the class.
# A block carries exactly one path= and one argv[]= (blocks are pre-split), so the
# greedy substitutions here cannot swallow a sibling command.
check_block() { # unit block
  local unit="$1" block="$2" es_path es_argv target resolved
  es_path=$(printf '%s' "$block" | sed -n 's/^.*path=\([^ ;]*\).*$/\1/p')
  es_argv=$(printf '%s' "$block" | sed -n 's/^.*argv\[\]=\([^;]*\);.*$/\1/p' | sed 's/[[:space:]]*$//')
  FIND_DETAIL="$es_path"
  if [ -z "$es_path" ]; then
    FIND_CLASS="unit-unreadable"; FIND_DETAIL="ExecStart has no path field"
    return 0
  fi

  if [ "$(basename "$es_path")" = "env" ]; then
    # The env binary itself must exist: a unit whose ExecStart path is a vanished
    # /usr/bin/env never runs, and resolving only its argument reported that as
    # healthy (tier-2 finding, fire 4).
    if ! resolved_env=$(resolve_in_manager_path "$es_path"); then
      FIND_CLASS="missing-target"; FIND_DETAIL="$es_path (env binary absent or not executable; manager PATH: $MGR_PATH)"
      return 0
    fi
    target=$(env_command "$es_argv") || { FIND_CLASS="no-env-command"; FIND_DETAIL="$es_argv"; return 0; }
    if resolved=$(resolve_in_manager_path "$target"); then
      FIND_CLASS=""; FIND_DETAIL="$target -> $resolved"
    else
      FIND_CLASS="missing-env-target"; FIND_DETAIL="$target (not in manager PATH: $MGR_PATH)"
    fi
    return 0
  fi

  if resolved=$(resolve_in_manager_path "$es_path"); then
    FIND_CLASS=""; FIND_DETAIL="$es_path -> $resolved"
  else
    FIND_CLASS="missing-target"; FIND_DETAIL="$es_path (absent or not executable; manager PATH: $MGR_PATH)"
  fi
  return 0
}

check_one() { # unit  -> sets FIND_CLASS / FIND_DETAIL (first failing command wins)
  local unit="$1" props load exec blocks block n=0
  FIND_CLASS=""
  FIND_DETAIL=""
  props=$("$SYSTEMCTL" --user show "$unit" -p LoadState -p ExecStart 2>/dev/null)
  load=$(printf '%s\n' "$props" | sed -n 's/^LoadState=//p' | head -1)
  exec=$(printf '%s\n' "$props" | sed -n 's/^ExecStart=//p' | head -1)

  if [ -z "$load" ] || [ "$load" = "not-found" ]; then
    FIND_CLASS="unit-unreadable"; FIND_DETAIL="LoadState=${load:-empty}"
    return 0
  fi
  if [ -z "$exec" ] || [ "$exec" = "" ]; then
    FIND_CLASS="none"; return 0            # no executor: nothing to resolve
  fi

  # A unit may carry SEVERAL ExecStart commands (oneshot units with repeated
  # ExecStart lines); systemd renders them as `{ ... } { ... }` on the one
  # property line. Check every block: reading only the last one let a vanished
  # first executable read as green (tier-2 finding, fire 4).
  blocks=$(printf '%s' "$exec" | sed 's/} *{/}\n{/g')
  while IFS= read -r block; do
    [ -n "$block" ] || continue
    n=$((n + 1))
    check_block "$unit" "$block"
    [ -n "$FIND_CLASS" ] && return 0       # report the first broken command
    FIND_LAST="$FIND_DETAIL"
  done <<BLOCKS
$blocks
BLOCKS
  FIND_CLASS="none"; FIND_DETAIL="${n} ExecStart command(s) resolved; last=${FIND_LAST:-none}"
  return 0
}

checked=0
findings=0
finding_lines=""
json_items=""

emit_finding() { # unit class detail
  findings=$((findings + 1))
  local line="FINDING unit=$1 class=$2 target=$3"
  finding_lines+="$line"$'\n'
  logmsg "$line"
  if [ "$JSON" = 0 ]; then printf '%s\n' "$line"; fi
  local comma=""
  [ -n "$json_items" ] && comma=","
  json_items+="$comma$(printf '{"unit":"%s","class":"%s","target":"%s"}' "$1" "$2" "$3")"
}

if [ -n "$UNITS" ]; then
  unit_list="$UNITS"
else
  unit_list=$("$SYSTEMCTL" --user list-unit-files --type=service --state=enabled --no-legend --no-pager 2>/dev/null | awk '{print $1}')
  [ -n "$unit_list" ] || die "no enabled user service units enumerated — refusing to report an empty fleet as green"
fi

for unit in $unit_list; do
  [ -n "$unit" ] || continue
  checked=$((checked + 1))
  check_one "$unit"
  case "$FIND_CLASS" in
    none)
      [ "$VERBOSE" = 1 ] && [ "$JSON" = 0 ] && printf 'ok unit=%s target=%s\n' "$unit" "$FIND_DETAIL" ;;
    *)
      emit_finding "$unit" "$FIND_CLASS" "$FIND_DETAIL" ;;
  esac
done

for t in $EXTRA; do
  checked=$((checked + 1))
  if [ -f "$t" ] && [ -x "$t" ]; then
    [ "$VERBOSE" = 1 ] && [ "$JSON" = 0 ] && printf 'ok extra-target=%s\n' "$t"
  else
    emit_finding "extra-target" "missing-target" "$t"
  fi
done

if [ "$JSON" = 1 ]; then
  printf '{"schema":"unit-execstart-target-check/1","at":"%s","manager_path":"%s","checked":%d,"findings":%d,"items":[%s]}\n' \
    "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$MGR_PATH" "$checked" "$findings" "$json_items"
else
  printf 'SUMMARY checked=%d findings=%d\n' "$checked" "$findings"
fi

[ "$findings" -gt 0 ] && exit 1
exit 0
