# build-twa.ps1 - build the Bubblewrap TWA and copy the signed APK into
# web/static/downloads/bevin.apk so the next server build embeds it.
#
# Usage:  powershell -ExecutionPolicy Bypass -File scripts\build-twa.ps1 [-TwaDir <path>]
#
# The TWA project lives OUTSIDE the repo (default C:\data\twa\bevin-twa,
# see its README.md). The keystore password is read from
# $env:BUBBLEWRAP_KEYSTORE_PASSWORD / $env:BUBBLEWRAP_KEY_PASSWORD and
# prompted for if unset - it is never written to disk by this script.
# Exits non-zero when the Android toolchain is missing or a step fails,
# so callers (scripts\build.ps1) can fall back to the committed APK.

param(
    [string]$TwaDir = "C:\data\twa\bevin-twa"
)

$ErrorActionPreference = "Stop"
$repoRoot = Split-Path -Parent $PSScriptRoot

# --- toolchain -----------------------------------------------------------
$jdk = if ($env:JAVA_HOME) { $env:JAVA_HOME } else { "C:\data\jdk17" }
$sdk = if ($env:ANDROID_SDK_ROOT) { $env:ANDROID_SDK_ROOT } else { "C:\data\android-sdk" }
$nodeDir = "C:\data\node24\node-v24.24.0-win-x64"
$bubblewrap = "C:\data\npm-global\bubblewrap.cmd"
if (-not (Test-Path (Join-Path $jdk "bin\java.exe"))) { throw "JDK not found at $jdk (set JAVA_HOME)." }
if (-not (Test-Path (Join-Path $sdk "tools\bin\sdkmanager.bat"))) { throw "Android SDK not found at $sdk (set ANDROID_SDK_ROOT)." }
if (-not (Test-Path $bubblewrap)) { throw "Bubblewrap not found at $bubblewrap." }
if (-not (Test-Path (Join-Path $TwaDir "twa-manifest.json"))) { throw "TWA project not found at $TwaDir." }

$env:JAVA_HOME = $jdk
$env:ANDROID_SDK_ROOT = $sdk
$env:PATH = "$nodeDir;$jdk\bin;$sdk\platform-tools;$env:PATH"

# --- keystore password (env, else prompt) --------------------------------
if (-not $env:BUBBLEWRAP_KEYSTORE_PASSWORD) {
    $secure = Read-Host "Keystore password (BUBBLEWRAP_KEYSTORE_PASSWORD)" -AsSecureString
    $env:BUBBLEWRAP_KEYSTORE_PASSWORD = [System.Net.NetworkCredential]::new("", $secure).Password
}
if (-not $env:BUBBLEWRAP_KEY_PASSWORD) {
    $env:BUBBLEWRAP_KEY_PASSWORD = $env:BUBBLEWRAP_KEYSTORE_PASSWORD
}

Push-Location $TwaDir

# Stop any lingering Gradle daemon from a previous build - it holds
# app/build files open and `update` cannot clean them (EBUSY).
$gradlew = Join-Path $TwaDir "gradlew.bat"
if (Test-Path $gradlew) { & $gradlew --stop | Out-Null }

# --- 1. regenerate the Android project from the template -----------------
& $bubblewrap update --skipVersionUpgrade
if ($LASTEXITCODE -ne 0) { throw "bubblewrap update failed." }

# --- 2. re-apply the manual monochrome patch -----------------------------
# Bubblewrap's template has no <monochrome> layer in ic_launcher.xml, so
# the notification stack's summary icon would fall back to the generic
# stack glyph. Regenerate the monochrome density PNGs and patch the XML.
if (-not (Test-Path (Join-Path $TwaDir "mono-512.png"))) {
    Invoke-WebRequest -Uri "https://bevin.utopiafallen.com/icon-monochrome-512.png" -OutFile (Join-Path $TwaDir "mono-512.png")
}
& (Join-Path $jdk "bin\javac.exe") ResizeMono.java
if ($LASTEXITCODE -ne 0) { throw "ResizeMono compile failed." }
& (Join-Path $jdk "bin\java.exe") ResizeMono mono-512.png app\src\main\res
if ($LASTEXITCODE -ne 0) { throw "ResizeMono run failed." }
$xmlPath = Join-Path $TwaDir "app\src\main\res\mipmap-anydpi-v26\ic_launcher.xml"
$xml = [System.IO.File]::ReadAllText($xmlPath)
if ($xml -notmatch "<monochrome") {
    $replacement = '$1<foreground android:drawable="@android:color/transparent" />' + "`r`n" + '$1<monochrome android:drawable="@mipmap/ic_monochrome" />'
    $xml = $xml -replace '(?m)^(\s*)<foreground[^>]*?/>', $replacement
    [System.IO.File]::WriteAllText($xmlPath, $xml)
}

# --- 3. build the signed APK ---------------------------------------------
& $bubblewrap build
if ($LASTEXITCODE -ne 0) { throw "bubblewrap build failed." }
if (-not (Test-Path (Join-Path $TwaDir "app-release-signed.apk"))) { throw "app-release-signed.apk not produced." }

# --- 4. place it where the server build embeds it -------------------------
$destDir = Join-Path $repoRoot "web\static\downloads"
if (-not (Test-Path $destDir)) { New-Item -ItemType Directory -Path $destDir | Out-Null }
Copy-Item (Join-Path $TwaDir "app-release-signed.apk") (Join-Path $destDir "bevin.apk") -Force
Pop-Location
Write-Host "TWA APK built and copied to $destDir\bevin.apk"
