#!/usr/bin/env bash
# build.sh - the canonical server build entry point.
#
# Usage:  bash scripts/build.sh [--skip-twa] [--skip-embeds] [--output <path>]
#
# 1. Builds the Bubblewrap TWA (scripts/build-twa.sh) and refreshes
#    web/static/downloads/bevin.apk so the embed picks up the fresh APK.
#    If the Android toolchain is missing or the TWA build fails, this
#    step warns and continues with the committed APK - the server build
#    itself never depends on the Android toolchain.
# 2. Regenerates the gitignored embed artifacts (internal/fsbin/bevin-fs
#    and internal/nodebin/bevin-node-{windows,linux}-amd64) from their
#    cmd/ sources. Skipped with --skip-embeds for fast iteration when
#    the embeds are already fresh.
# 3. Builds the server binary (go build ./cmd/bevin).

set -euo pipefail

SKIP_TWA=0
SKIP_EMBEDS=0
OUTPUT="bevin"
while [ $# -gt 0 ]; do
  case "$1" in
    --skip-twa) SKIP_TWA=1; shift ;;
    --skip-embeds) SKIP_EMBEDS=1; shift ;;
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

if [ "$SKIP_EMBEDS" -eq 0 ]; then
  echo "== Regenerating embed artifacts =="
  go build -o internal/fsbin/bevin-fs ./cmd/bevin-fs
  GOOS=windows GOARCH=amd64 go build -o internal/nodebin/bevin-node-windows-amd64.exe ./cmd/bevin-node
  GOOS=linux GOARCH=amd64 go build -o internal/nodebin/bevin-node-linux-amd64 ./cmd/bevin-node
fi

echo "== Building the server binary: $OUTPUT =="
go build -o "$OUTPUT" ./cmd/bevin
echo "Built $OUTPUT" 
