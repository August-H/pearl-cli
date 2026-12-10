param(
    [Parameter(Mandatory=$true)][string]$Binary
)
$ErrorActionPreference = 'Stop'

$Binary = (Resolve-Path -LiteralPath $Binary).Path
$RepoRoot = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '..')).Path
$WorkDir = Join-Path ([System.IO.Path]::GetTempPath()) ('pearl-install-test-' + [guid]::NewGuid().ToString('N').Substring(0,8))
$ServeDir = Join-Path $WorkDir 'serve'
New-Item -ItemType Directory -Force -Path $ServeDir | Out-Null

$Asset = 'pearl-windows-amd64.exe'
$AssetPath = Join-Path $ServeDir $Asset
Copy-Item -LiteralPath $Binary -Destination $AssetPath
$Hash = (Get-FileHash -Algorithm SHA256 $AssetPath).Hash.ToLower()
"$Hash  $Asset" | Set-Content -LiteralPath "$AssetPath.sha256" -NoNewline

$PortFile = Join-Path $WorkDir 'port'
$ServerScript = Join-Path $WorkDir 'serve.py'
@'
import functools
import http.server
import pathlib
import sys

directory, port_file = sys.argv[1], sys.argv[2]

class QuietHandler(http.server.SimpleHTTPRequestHandler):
    def log_message(self, format, *args):
        pass

handler = functools.partial(QuietHandler, directory=directory)
server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), handler)
pathlib.Path(port_file).write_text(str(server.server_address[1]))
server.serve_forever()
'@ | Set-Content -LiteralPath $ServerScript

$Python = (Get-Command python -ErrorAction SilentlyContinue)
if (-not $Python) { $Python = (Get-Command python3 -ErrorAction Stop) }
$ServerProc = Start-Process -FilePath $Python.Source -ArgumentList @($ServerScript, $ServeDir, $PortFile) -PassThru -WindowStyle Hidden

$PreviousBase = $env:PEARL_DOWNLOAD_BASE
$PreviousDir = $env:PEARL_INSTALL_DIR
$PreviousUserPath = [Environment]::GetEnvironmentVariable("Path", "User")
$PreviousProcPath = $env:Path

try {
    for ($i = 0; $i -lt 50; $i++) {
        if ((Test-Path -LiteralPath $PortFile) -and (Get-Item -LiteralPath $PortFile).Length -gt 0) { break }
        Start-Sleep -Milliseconds 100
    }
    $Port = (Get-Content -LiteralPath $PortFile).Trim()
    $env:PEARL_DOWNLOAD_BASE = "http://127.0.0.1:$Port"

    # 1. Valid checksum installs and runs the binary.
    $InstallOk = Join-Path $WorkDir 'install-ok'
    $env:PEARL_INSTALL_DIR = $InstallOk
    & (Join-Path $RepoRoot 'install.ps1')
    $InstalledBinary = Join-Path $InstallOk 'pearl.exe'
    if (-not (Test-Path -LiteralPath $InstalledBinary)) {
        throw "install.ps1 did not install $InstalledBinary"
    }
    & $InstalledBinary version | Out-Null
    if ($LASTEXITCODE -ne 0) {
        throw "Installed pearl.exe failed version check ($LASTEXITCODE)"
    }

    # 2. Checksum mismatch must fail and leave no installed binary.
    "0000000000000000000000000000000000000000000000000000000000000000  $Asset" | Set-Content -LiteralPath "$AssetPath.sha256" -NoNewline
    $InstallBad = Join-Path $WorkDir 'install-bad'
    $env:PEARL_INSTALL_DIR = $InstallBad
    $FailedAsExpected = $false
    try {
        & (Join-Path $RepoRoot 'install.ps1')
    } catch {
        $FailedAsExpected = $true
    }
    if (-not $FailedAsExpected) {
        throw 'install.ps1 unexpectedly succeeded with a mismatched checksum'
    }
    if (Test-Path -LiteralPath (Join-Path $InstallBad 'pearl.exe')) {
        throw 'install.ps1 left a binary behind after checksum failure'
    }

    Write-Output 'Installer test passed (install.ps1)'
} finally {
    if ($ServerProc -and -not $ServerProc.HasExited) {
        Stop-Process -Id $ServerProc.Id -Force -ErrorAction SilentlyContinue
    }
    $env:PEARL_DOWNLOAD_BASE = $PreviousBase
    $env:PEARL_INSTALL_DIR = $PreviousDir
    $env:Path = $PreviousProcPath
    [Environment]::SetEnvironmentVariable("Path", $PreviousUserPath, "User")
    Remove-Item -Recurse -Force -LiteralPath $WorkDir -ErrorAction SilentlyContinue
}
