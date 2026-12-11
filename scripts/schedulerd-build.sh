#!/usr/bin/env bash
set -e

export GOWORK=off
cd "$(dirname "$0")/.."
log="${TMPDIR:-/tmp}/schedulerd_build.log"
make build >"$log" 2>&1 || {
  echo "BUILD FAILED"
  tail -20 "$log"
  exit 1
}
