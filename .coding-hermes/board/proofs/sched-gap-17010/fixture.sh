#!/bin/bash
# AC1/AC2 fixture for SCHED-GAP-17010 (measurement only; throwaway STAGE_ROOT).
# Does NOT touch /var/tmp/hermes-backup-stage.
set -u

root=$(mktemp -d /home/kara/.hermes/cache/scratch/schedgap17010-XXXXXX)
mkdir -p "$root/old" "$root/new"
echo keep >"$root/old/keep-marker"
echo keep >"$root/new/keep-marker"
touch -d '25 hours ago' "$root/old/keep-marker"
touch -d '25 hours ago' "$root/old"
touch -d '1 hour ago'  "$root/new/keep-marker"
touch -d '1 hour ago'  "$root/new"
touch "$root/.backup.lock"

export LOG="$root/reaper-fixture.log"
echo "FIXTURE_ROOT=$root"
echo "producers_now=$(pgrep -af 'backup-tiered(-v3)?\.sh|backup-remote\.sh' | grep -v staging-reaper | wc -l)"
echo "--- before ---"
find "$root" -mindepth 1 -maxdepth 1 -printf '%f\n' | sort
echo "--- run 1: AC1 reclaim (no --dry-run) ---"
STAGE_ROOT="$root" MIN_AGE_H=6 /home/kara/.hermes/scripts/staging-reaper.sh
echo "rc1=$?"
echo "--- after run 1 ---"
find "$root" -mindepth 1 -maxdepth 1 -printf '%f\n' | sort
echo "--- run 2: AC2 open-fd holder ---"
mkdir -p "$root/old"
echo keep2 >"$root/old/keep-marker"
touch -d '25 hours ago' "$root/old/keep-marker"
touch -d '25 hours ago' "$root/old"
bash -c 'exec 3<"'"$root"'/old/keep-marker"; sleep 120' &
HOLDER=$!
sleep 1
STAGE_ROOT="$root" MIN_AGE_H=6 /home/kara/.hermes/scripts/staging-reaper.sh
echo "rc2=$?"
echo "holder_pid=$HOLDER"
echo "--- after run 2 ---"
find "$root" -mindepth 1 -maxdepth 1 -printf '%f\n' | sort
kill "$HOLDER" 2>/dev/null
echo "--- reaper log tail ---"
tail -12 "$LOG"
rm -rf "$root"
echo "cleanup_rc=$?"
