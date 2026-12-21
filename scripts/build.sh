#!/usr/bin/env bash
# build.sh - the canonical server build entry point.
#
# Usage:  bash scripts/build.sh [--skip-twa] [--output <path>]
#
# 1. Builds the Bubblewrap TWA (scripts/build-twa.sh) and refreshes
#    web/static/downloads/bevin.apk so the embed picks up the fresh APK.
#    If the Android toolchain is missing or the TWA build fails, this
#    step warns and continues with the committed APK - the server build
#    itself never depends on the Android toolchain.
# 2. Builds the server binary (go build ./cmd/bevin).

set -euo pipefail

SKIP_TWA=0
OUTPUT="bevin"
while [ $# -gt 0 ]; do
  case "$1" in
    --skip-twa) SKIP_TWA=1; shift ;;
    --output) OUTPUT="$2"; shift 2 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
done

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
cd "$SCRIPT_DIR/.."

if [ "$SKIP_TWA" -eq 0 ]; then
  echo "== Building the TWA (refreshes web/static/downloads/bevin.apk) =="
  if ! bash "$SCRIPT_DIR/build-twa.sh"; then
    echo "WARNING: TWA build skipped/failed; building with the committed APK." >&2
  fi
fi

echo "== Building the server binary: $OUTPUT =="
go build -o "$OUTPUT" ./cmd/bevin
echo "Built $OUTPUT" 
