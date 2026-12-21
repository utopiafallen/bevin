# build.ps1 - the canonical server build entry point.
#
# Usage:  powershell -ExecutionPolicy Bypass -File scripts\build.ps1 [-SkipTwa]
#
# 1. Builds the Bubblewrap TWA (scripts\build-twa.ps1) and refreshes
#    web/static/downloads/bevin.apk so the embed picks up the fresh APK.
#    If the Android toolchain is missing or the TWA build fails, this
#    step warns and continues with the committed APK - the server build
#    itself never depends on the Android toolchain.
# 2. Builds the server binary (go build ./cmd/bevin).
#
# Go toolchain setup mirrors C:\data\tools\env.bat.

param(
    [switch]$SkipTwa,
    [string]$Output = "bevin.exe"
)

$ErrorActionPreference = "Stop"
$repoRoot = Split-Path -Parent $PSScriptRoot
Set-Location $repoRoot

if (-not $SkipTwa) {
    Write-Host "== Building the TWA (refreshes web/static/downloads/bevin.apk) =="
    try {
        & (Join-Path $PSScriptRoot "build-twa.ps1")
    } catch {
        Write-Warning "TWA build skipped/failed ($($_.Exception.Message)); building with the committed APK."
    }
}

$env:PATH = "C:\data\go\bin;C:\data\git\cmd;$env:PATH"
$env:GOCACHE = "C:\data\gocache"
$env:GOPATH = "C:\data\tmpgo"
$env:GOMODCACHE = "C:\data\tmpgo\pkg\mod"

Set-Location $repoRoot
Write-Host "== Building the server binary: $Output =="
& go build -o $Output ./cmd/bevin
if ($LASTEXITCODE -ne 0) { throw "go build failed." }
Write-Host "Built $Output"
