# build.ps1 - the canonical server build entry point.
#
# Usage:  powershell -ExecutionPolicy Bypass -File scripts\build.ps1 [-SkipTwa] [-SkipEmbeds]
#
# 1. Builds the Bubblewrap TWA (scripts\build-twa.ps1) and refreshes
#    web/static/downloads/bevin.apk so the embed picks up the fresh APK.
#    If the Android toolchain is missing or the TWA build fails, this
#    step warns and continues with the committed APK - the server build
#    itself never depends on the Android toolchain.
# 2. Regenerates the gitignored embed artifacts (internal/fsbin/bevin-fs
#    and internal/nodebin/bevin-node-{windows,linux}-amd64) from their
#    cmd/ sources. Skipped with -SkipEmbeds for fast iteration when the
#    embeds are already fresh.
# 3. Builds the server binary (go build ./cmd/bevin).
#
# Go toolchain setup mirrors C:\data\tools\env.bat.

param(
    [switch]$SkipTwa,
    [switch]$SkipEmbeds,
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

if (-not $SkipEmbeds) {
    Write-Host "== Regenerating embed artifacts =="
    & go build -o internal\fsbin\bevin-fs ./cmd/bevin-fs
    if ($LASTEXITCODE -ne 0) { throw "embed build failed (bevin-fs)." }
    $env:GOOS = "windows"; $env:GOARCH = "amd64"
    & go build -o internal\nodebin\bevin-node-windows-amd64.exe ./cmd/bevin-node
    if ($LASTEXITCODE -ne 0) { throw "embed build failed (bevin-node windows)." }
    $env:GOOS = "linux"
    & go build -o internal\nodebin\bevin-node-linux-amd64 ./cmd/bevin-node
    if ($LASTEXITCODE -ne 0) { throw "embed build failed (bevin-node linux)." }
    $env:GOOS = ""; $env:GOARCH = ""

    # Verify the just-built host-platform node binary reports the
    # current NodeVersion constant. A merge refreshes source only (the
    # embeds are gitignored), so a stale embed must fail loudly here
    # instead of shipping silently inside the server binary.
    $nv = Select-String -Path (Join-Path $repoRoot "internal\nodeproto\nodeproto.go") -Pattern 'const NodeVersion = "([^"]+)"'
    if ($nv) {
        $want = $nv.Matches[0].Groups[1].Value
        $hostNode = if ($env:OS -eq "Windows_NT") { "internal\nodebin\bevin-node-windows-amd64.exe" } else { "internal\nodebin\bevin-node-linux-amd64" }
        $out = & (Join-Path $repoRoot $hostNode) -version 2>&1
        if ($LASTEXITCODE -ne 0 -or $out -notmatch [regex]::Escape($want)) {
            throw "embed verification failed: $hostNode reported '$out', want version $want (stale embed?)"
        }
        Write-Host "Verified host node binary reports v$want"
    }
}

Write-Host "== Building the server binary: $Output =="
& go build -o $Output ./cmd/bevin
if ($LASTEXITCODE -ne 0) { throw "go build failed." }
Write-Host "Built $Output"
