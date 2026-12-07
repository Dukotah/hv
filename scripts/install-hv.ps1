# Build hv and put it on your PATH (Windows).
#
#   pwsh scripts\install-hv.ps1                 build from this checkout
#   pwsh scripts\install-hv.ps1 -From hv.exe    install a binary you already built
#   pwsh scripts\install-hv.ps1 -Dir D:\tools   install somewhere else
#
# Safe to run while hv is running. Windows will not let a running program's
# file be overwritten, but it will let it be renamed, so the old binary is moved
# aside and the new one takes its name. The background daemon keeps running the
# old build until you restart it (`hv kill-daemon`), and hv tells you when that
# matters.
param(
    [string]$Dir = (Join-Path $HOME 'bin'),
    [string]$From = ''
)
$ErrorActionPreference = 'Stop'

$repo = Split-Path -Parent $PSScriptRoot
$target = Join-Path $Dir 'hv.exe'
New-Item -ItemType Directory -Force $Dir | Out-Null

if (-not $From) {
    if (-not (Get-Command go -ErrorAction SilentlyContinue)) {
        throw 'Go is not installed (https://go.dev/dl). Or build elsewhere and pass -From <hv.exe>.'
    }
    $From = Join-Path ([IO.Path]::GetTempPath()) "hv-build-$PID.exe"
    Push-Location $repo
    try {
        go build -trimpath -o $From ./cmd/hv
        if ($LASTEXITCODE -ne 0) { throw 'go build failed' }
    } finally { Pop-Location }
    $built = $true
}

if (Test-Path $target) {
    $old = Join-Path $Dir 'hv.old.exe'
    Remove-Item $old -Force -ErrorAction SilentlyContinue
    if (Test-Path $old) {
        # A daemon from two installs ago still holds hv.old.exe open.
        $old = Join-Path $Dir ("hv.old-{0}.exe" -f (Get-Date -Format 'yyyyMMddHHmmss'))
    }
    Move-Item $target $old
}
Copy-Item $From $target
if ($built) { Remove-Item $From -Force -ErrorAction SilentlyContinue }

$userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
$onPath = ($userPath -split ';' | Where-Object { $_.TrimEnd('\') -ieq $Dir.TrimEnd('\') })
if (-not $onPath) {
    [Environment]::SetEnvironmentVariable('Path', ($userPath.TrimEnd(';') + ';' + $Dir), 'User')
    Write-Host "Added $Dir to your PATH. Open a new terminal for it to take effect."
}
Write-Host "Installed $target"
Write-Host 'Run: hv'
