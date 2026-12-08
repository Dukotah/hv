# Install a prebuilt hv from GitHub Releases (Windows).
#
#   irm https://raw.githubusercontent.com/Dukotah/hv/main/scripts/install.ps1 | iex
#
#   .\install.ps1                       the latest release, into $HOME\bin
#   .\install.ps1 -Version v0.1.0       a specific release
#   .\install.ps1 -Dir D:\tools         somewhere else
#
# $env:HV_VERSION and $env:HV_INSTALL_DIR work too, for the `irm | iex` form,
# which cannot pass parameters. $env:HV_DOWNLOAD_URL (or -BaseUrl) replaces the
# GitHub release URL, for mirrors and for testing against a local
# `goreleaser release --snapshot`; it needs a version too.
#
# The zip is verified against the release's checksums.txt before anything is
# installed. Installs hv.exe and the keep-awake helper hv-awake.exe.
#
# Safe to run while hv is running. Windows will not let a running program's
# file be overwritten, but it will let it be renamed, so the old binary is
# moved aside and the new one takes its name (the same trick as
# scripts\install-hv.ps1). The background daemon keeps running the old build:
# this script never restarts it, because that stops your agents. Run
# `hv restart` when you are ready.
#
# To build from a checkout instead, use scripts\install-hv.ps1.
param(
    [string]$Version = $env:HV_VERSION,
    [string]$Dir = $(if ($env:HV_INSTALL_DIR) { $env:HV_INSTALL_DIR } else { Join-Path $HOME 'bin' }),
    [string]$BaseUrl = $env:HV_DOWNLOAD_URL
)
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'  # Invoke-WebRequest is many times slower with the progress bar
[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

$repo = 'Dukotah/hv'

$arch = switch ($env:PROCESSOR_ARCHITECTURE) {
    'AMD64' { 'amd64' }
    'ARM64' { 'arm64' }
    default { throw "Unsupported architecture '$($env:PROCESSOR_ARCHITECTURE)' (prebuilt: amd64, arm64)." }
}
# A 32-bit PowerShell on 64-bit Windows reports x86 here; the real one is in this variable.
if ($env:PROCESSOR_ARCHITEW6432 -eq 'AMD64') { $arch = 'amd64' }
if ($env:PROCESSOR_ARCHITEW6432 -eq 'ARM64') { $arch = 'arm64' }

if (-not $Version -and $BaseUrl) { throw 'A download URL needs a version too: pass -Version vX.Y.Z.' }
if (-not $Version) {
    try {
        $Version = (Invoke-RestMethod -UseBasicParsing -Uri "https://api.github.com/repos/$repo/releases/latest").tag_name
    } catch {
        throw "Could not work out the latest release ($($_.Exception.Message)); pass -Version vX.Y.Z or set `$env:HV_VERSION."
    }
    if (-not $Version) { throw 'Could not work out the latest release; pass -Version vX.Y.Z.' }
}
if (-not $Version.StartsWith('v')) { $Version = "v$Version" }
$num = $Version.Substring(1)

$zipName = "hv_${num}_windows_${arch}.zip"
$base = if ($BaseUrl) { $BaseUrl.TrimEnd('/') } else { "https://github.com/$repo/releases/download/$Version" }
$tmp = Join-Path ([IO.Path]::GetTempPath()) ("hv-install-" + [Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Force $tmp | Out-Null

try {
    Write-Host "Downloading hv $Version for windows/$arch"
    $zip = Join-Path $tmp $zipName
    $sums = Join-Path $tmp 'checksums.txt'
    foreach ($dl in @(@("$base/$zipName", $zip), @("$base/checksums.txt", $sums))) {
        try { Invoke-WebRequest -UseBasicParsing -Uri $dl[0] -OutFile $dl[1] }
        catch { throw "Download failed: $($dl[0]) ($($_.Exception.Message))" }
    }

    $want = $null
    foreach ($line in Get-Content $sums) {
        $parts = $line -split '\s+', 2
        if ($parts.Count -eq 2 -and $parts[1].TrimStart('*') -eq $zipName) { $want = $parts[0]; break }
    }
    if (-not $want) { throw "$zipName is not listed in checksums.txt" }
    $got = (Get-FileHash -Algorithm SHA256 $zip).Hash
    if ($got -ine $want) { throw "Checksum mismatch for $zipName (want $want, got $got); not installing." }
    Write-Host 'Checksum OK'

    $unpacked = Join-Path $tmp 'x'
    Expand-Archive -Path $zip -DestinationPath $unpacked -Force
    New-Item -ItemType Directory -Force $Dir | Out-Null

    foreach ($exe in 'hv.exe', 'hv-awake.exe') {
        $src = Join-Path $unpacked $exe
        if (-not (Test-Path $src)) {
            if ($exe -eq 'hv.exe') { throw "$zipName does not contain hv.exe" }
            continue
        }
        $target = Join-Path $Dir $exe
        if (Test-Path $target) {
            $stem = [IO.Path]::GetFileNameWithoutExtension($exe)
            $old = Join-Path $Dir "$stem.old.exe"
            Remove-Item $old -Force -ErrorAction SilentlyContinue
            if (Test-Path $old) {
                # A daemon from two installs ago still holds the .old file open.
                $old = Join-Path $Dir ("{0}.old-{1}.exe" -f $stem, (Get-Date -Format 'yyyyMMddHHmmss'))
            }
            Move-Item $target $old
        }
        Copy-Item $src $target
        Write-Host "Installed $target"
    }
} finally {
    Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
}

$userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
if ($null -eq $userPath) { $userPath = '' }
$onPath = ($userPath -split ';' | Where-Object { $_ -and ($_.TrimEnd('\') -ieq $Dir.TrimEnd('\')) })
if (-not $onPath) {
    [Environment]::SetEnvironmentVariable('Path', ($userPath.TrimEnd(';') + ';' + $Dir).TrimStart(';'), 'User')
    Write-Host "Added $Dir to your PATH. Open a new terminal for it to take effect."
}
Write-Host ''
Write-Host 'If an hv daemon is already running, it keeps the old build until you run `hv restart`'
Write-Host '(it restarts your agents and continues their conversations). Then: hv'
