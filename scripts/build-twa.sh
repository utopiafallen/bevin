#!/usr/bin/env bash
# build-twa.sh - build the Bubblewrap TWA and copy the signed APK into
# web/static/downloads/bevin.apk so the next server build embeds it.
#
# Usage:  bash scripts/build-twa.sh [--twa-dir <path>]
#
# The TWA project lives outside the repo (default ~/twa/bevin-twa; see
# its README.md). The keystore password is read from
# $BUBBLEWRAP_KEYSTORE_PASSWORD / $BUBBLEWRAP_KEY_PASSWORD and prompted
# for if unset - it is never written to disk by this script.
# Exits non-zero when the Android toolchain is missing or a step fails,
# so callers (scripts/build.sh) can fall back to the committed APK.

set -euo pipefail

TWA_DIR="${TWA_DIR:-$HOME/twa/bevin-twa}"
while [ $# -gt 0 ]; do
  case "$1" in
    --twa-dir) TWA_DIR="$2"; shift 2 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
done

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

JDK="${JAVA_HOME:-/usr/lib/jvm/java-17-openjdk-amd64}"
SDK="${ANDROID_SDK_ROOT:-$HOME/Android/Sdk}"
BUBBLEWRAP="${BUBBLEWRAP_BIN:-bubblewrap}"

[ -x "$JDK/bin/java" ] || { echo "JDK not found at $JDK (set JAVA_HOME)." >&2; exit 1; }
[ -d "$SDK/cmdline-tools/latest/bin" ] || { echo "Android SDK not found at $SDK (set ANDROID_SDK_ROOT)." >&2; exit 1; }
command -v "$BUBBLEWRAP" >/dev/null || { echo "Bubblewrap not found ($BUBBLEWRAP)." >&2; exit 1; }
[ -f "$TWA_DIR/twa-manifest.json" ] || { echo "TWA project not found at $TWA_DIR." >&2; exit 1; }

export JAVA_HOME="$JDK"
export ANDROID_SDK_ROOT="$SDK"
export PATH="$JDK/bin:$SDK/platform-tools:$PATH"

if [ -z "${BUBBLEWRAP_KEYSTORE_PASSWORD:-}" ]; then
  read -rs -p "Keystore password (BUBBLEWRAP_KEYSTORE_PASSWORD): " BUBBLEWRAP_KEYSTORE_PASSWORD
  echo
  export BUBBLEWRAP_KEYSTORE_PASSWORD
fi
export BUBBLEWRAP_KEY_PASSWORD="${BUBBLEWRAP_KEY_PASSWORD:-$BUBBLEWRAP_KEYSTORE_PASSWORD}"

cd "$TWA_DIR"

# 1. Regenerate the Android project from the template.
"$BUBBLEWRAP" update --skipVersionUpgrade

# 2. Re-apply the manual monochrome patch (Bubblewrap's template has no
# <monochrome> layer in ic_launcher.xml; without it the notification
# stack's summary icon falls back to the generic stack glyph).
[ -f mono-512.png ] || curl -sL https://bevin.utopiafallen.com/icon-monochrome-512.png -o mono-512.png
"$JDK/bin/javac" ResizeMono.java
"$JDK/bin/java" ResizeMono mono-512.png app/src/main/res
XML="app/src/main/res/mipmap-anydpi-v26/ic_launcher.xml"
if ! grep -q '<monochrome' "$XML"; then
  sed -i 's|\(^[[:space:]]*\)<foreground[^>]*?/>|\1<foreground android:drawable="@android:color/transparent" />\n\1<monochrome android:drawable="@mipmap/ic_monochrome" />|' "$XML"
fi

# 3. Build the signed APK.
"$BUBBLEWRAP" build
[ -f app-release-signed.apk ] || { echo "app-release-signed.apk not produced." >&2; exit 1; }

# 4. Place it where the server build embeds it.
mkdir -p "$REPO_ROOT/web/static/downloads"
cp app-release-signed.apk "$REPO_ROOT/web/static/downloads/bevin.apk"
echo "TWA APK built and copied to $REPO_ROOT/web/static/downloads/bevin.apk"
