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
$Hash = (Get-FileHash -Algorithm SHA256 -LiteralPath $AssetPath).Hash.ToLowerInvariant()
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
$PreviousConfig = $env:PEARL_CONFIG_DIR
$PreviousSocket = $env:PEARL_SOCKET
$PreviousProcPath = $env:Path
$HadUserPath = $false
$PreviousRawUserPath = $null
$PreviousUserPathKind = [Microsoft.Win32.RegistryValueKind]::String
$ReadKey = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment', $false)
if ($ReadKey) {
    try {
        if ($ReadKey.GetValueNames() -contains 'Path') {
            $HadUserPath = $true
            $PreviousRawUserPath = [string]$ReadKey.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
            $PreviousUserPathKind = $ReadKey.GetValueKind('Path')
        }
    } finally {
        $ReadKey.Close()
    }
}
$InstalledBinary = $null
$DaemonStarted = $false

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

    # 2. Re-running install.ps1 updates cleanly while an isolated daemon is running
    #    and does not duplicate the install directory on PATH.
    $DaemonConfig = Join-Path $WorkDir 'config'
    New-Item -ItemType Directory -Force -Path $DaemonConfig | Out-Null
    $env:PEARL_CONFIG_DIR = $DaemonConfig
    $env:PEARL_SOCKET = Join-Path $WorkDir 'p.sock'
    & $InstalledBinary daemon start | Out-Null
    if ($LASTEXITCODE -ne 0) {
        throw "Installed pearl.exe failed to start daemon ($LASTEXITCODE)"
    }
    $DaemonStarted = $true

    & (Join-Path $RepoRoot 'install.ps1')
    & $InstalledBinary version | Out-Null
    if ($LASTEXITCODE -ne 0) {
        throw "Updated pearl.exe failed version check ($LASTEXITCODE)"
    }
    $StatusOutput = & $InstalledBinary daemon status --json
    if ($LASTEXITCODE -ne 0) {
        throw "Daemon was not running after install.ps1 update ($LASTEXITCODE)"
    }
    $StatusOutput | ConvertFrom-Json | Out-Null
    if (Test-Path -LiteralPath "$InstalledBinary.old") {
        throw 'Stale pearl.exe.old was left behind after updating an idle daemon'
    }
    $NormalizedInstallOk = (Resolve-Path -LiteralPath $InstallOk).Path.TrimEnd('\')
    $PathMatches = @($env:Path -split ';' | Where-Object { $_.Trim().TrimEnd('\') -ieq $NormalizedInstallOk })
    if ($PathMatches.Count -ne 1) {
        throw "Expected $InstallOk once on session PATH, found $($PathMatches.Count)"
    }

    # 3. Existing REG_EXPAND_SZ user PATH is edited in place without flattening variables,
    #    and a shadowing pearl.exe earlier on PATH causes the install dir to be placed first.
    function Get-RawUserPathState {
        $Key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment', $false)
        if (-not $Key) {
            return @{ Value = ''; Kind = [Microsoft.Win32.RegistryValueKind]::String }
        }
        try {
            return @{
                Value = [string]$Key.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
                Kind  = $Key.GetValueKind('Path')
            }
        } finally {
            $Key.Close()
        }
    }
    function Set-RawUserExpandPath([string]$Value) {
        $Key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment', $true)
        if (-not $Key) {
            throw 'Could not open HKCU\Environment for writing'
        }
        try {
            $Key.SetValue('Path', $Value, [Microsoft.Win32.RegistryValueKind]::ExpandString)
        } finally {
            $Key.Close()
        }
    }

    # 3a. No shadow: appends to existing REG_EXPAND_SZ user PATH without expanding variables.
    $InstallExpand = Join-Path $WorkDir 'install-expand'
    Set-RawUserExpandPath '%USERPROFILE%\pearl-keep'
    $env:Path = $PreviousProcPath
    $env:PEARL_INSTALL_DIR = $InstallExpand
    & (Join-Path $RepoRoot 'install.ps1')
    $NormalizedInstallExpand = (Resolve-Path -LiteralPath $InstallExpand).Path.TrimEnd('\')
    $UserPathState = Get-RawUserPathState
    if ($UserPathState.Kind -ne [Microsoft.Win32.RegistryValueKind]::ExpandString) {
        throw "Expected REG_EXPAND_SZ to be preserved, got $($UserPathState.Kind)"
    }
    if ($UserPathState.Value -ine "%USERPROFILE%\pearl-keep;$NormalizedInstallExpand") {
        throw "Unexpected user PATH after append: $($UserPathState.Value)"
    }

    # 3b. Shadowing pearl.exe earlier on user PATH: prepends new install dir ahead of it.
    $ShadowDir = Join-Path $WorkDir 'shadow-bin'
    New-Item -ItemType Directory -Force -Path $ShadowDir | Out-Null
    Copy-Item -LiteralPath $Binary -Destination (Join-Path $ShadowDir 'pearl.exe')
    $NormalizedShadowDir = (Resolve-Path -LiteralPath $ShadowDir).Path.TrimEnd('\')
    $InstallPrepend = Join-Path $WorkDir 'install-prepend'
    Set-RawUserExpandPath "$NormalizedShadowDir;%USERPROFILE%\pearl-keep"
    $env:Path = "$NormalizedShadowDir;$PreviousProcPath"
    $env:PEARL_INSTALL_DIR = $InstallPrepend
    & (Join-Path $RepoRoot 'install.ps1')
    $NormalizedInstallPrepend = (Resolve-Path -LiteralPath $InstallPrepend).Path.TrimEnd('\')
    $UserPathState = Get-RawUserPathState
    if ($UserPathState.Kind -ne [Microsoft.Win32.RegistryValueKind]::ExpandString) {
        throw "Expected REG_EXPAND_SZ to be preserved when prepending, got $($UserPathState.Kind)"
    }
    $UserParts = @($UserPathState.Value -split ';')
    if ($UserParts.Count -ne 3 -or $UserParts[0].TrimEnd('\') -ine $NormalizedInstallPrepend -or $UserParts[1].TrimEnd('\') -ine $NormalizedShadowDir -or $UserParts[2] -ine '%USERPROFILE%\pearl-keep') {
        throw "Expected $NormalizedInstallPrepend prepended ahead of shadow in user PATH, got: $($UserPathState.Value)"
    }
    $ResolvedCmd = Get-Command 'pearl' -CommandType Application -ErrorAction Stop | Select-Object -First 1
    if ((Resolve-Path -LiteralPath $ResolvedCmd.Source).Path -ine (Resolve-Path -LiteralPath (Join-Path $InstallPrepend 'pearl.exe')).Path) {
        throw "Expected pearl to resolve to $InstallPrepend\pearl.exe, got $($ResolvedCmd.Source)"
    }

    # 3c. Install dir already in user PATH behind a shadowing pearl.exe: moves it ahead without duplicating.
    Set-RawUserExpandPath "$NormalizedShadowDir;$NormalizedInstallPrepend;%USERPROFILE%\pearl-keep"
    $env:Path = "$NormalizedShadowDir;$NormalizedInstallPrepend;$PreviousProcPath"
    & (Join-Path $RepoRoot 'install.ps1')
    $UserPathState = Get-RawUserPathState
    if ($UserPathState.Kind -ne [Microsoft.Win32.RegistryValueKind]::ExpandString) {
        throw "Expected REG_EXPAND_SZ to be preserved when reordering, got $($UserPathState.Kind)"
    }
    $UserParts = @($UserPathState.Value -split ';')
    if ($UserParts.Count -ne 3 -or $UserParts[0].TrimEnd('\') -ine $NormalizedInstallPrepend -or $UserParts[1].TrimEnd('\') -ine $NormalizedShadowDir -or $UserParts[2] -ine '%USERPROFILE%\pearl-keep') {
        throw "Expected $NormalizedInstallPrepend moved ahead of shadow without duplicates, got: $($UserPathState.Value)"
    }
    $SessionMatches = @($env:Path -split ';' | Where-Object { $_.Trim().TrimEnd('\') -ieq $NormalizedInstallPrepend })
    if ($SessionMatches.Count -ne 1) {
        throw "Expected $NormalizedInstallPrepend once on session PATH after reorder, found $($SessionMatches.Count)"
    }
    $ResolvedCmd = Get-Command 'pearl' -CommandType Application -ErrorAction Stop | Select-Object -First 1
    if ((Resolve-Path -LiteralPath $ResolvedCmd.Source).Path -ine (Resolve-Path -LiteralPath (Join-Path $InstallPrepend 'pearl.exe')).Path) {
        throw "Expected pearl to resolve to $InstallPrepend\pearl.exe after reorder, got $($ResolvedCmd.Source)"
    }

    # 4. Checksum mismatch must fail and leave no installed binary.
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

    # 5. Empty checksum file must fail and leave no installed binary.
    Set-Content -LiteralPath "$AssetPath.sha256" -Value '' -NoNewline
    $InstallEmpty = Join-Path $WorkDir 'install-empty'
    $env:PEARL_INSTALL_DIR = $InstallEmpty
    $FailedAsExpected = $false
    try {
        & (Join-Path $RepoRoot 'install.ps1')
    } catch {
        $FailedAsExpected = $true
    }
    if (-not $FailedAsExpected) {
        throw 'install.ps1 unexpectedly succeeded with an empty checksum file'
    }
    if (Test-Path -LiteralPath (Join-Path $InstallEmpty 'pearl.exe')) {
        throw 'install.ps1 left a binary behind after empty checksum failure'
    }

    # 6. Non-loopback HTTP download URL must be rejected.
    $env:PEARL_DOWNLOAD_BASE = 'http://example.com/releases'
    $InstallHttp = Join-Path $WorkDir 'install-http'
    $env:PEARL_INSTALL_DIR = $InstallHttp
    $FailedAsExpected = $false
    try {
        & (Join-Path $RepoRoot 'install.ps1')
    } catch {
        $FailedAsExpected = $true
    }
    if (-not $FailedAsExpected) {
        throw 'install.ps1 unexpectedly accepted a non-loopback http:// download URL'
    }
    if (Test-Path -LiteralPath (Join-Path $InstallHttp 'pearl.exe')) {
        throw 'install.ps1 left a binary behind after rejecting http:// URL'
    }

    Write-Output 'Installer test passed (install.ps1)'
} finally {
    if ($DaemonStarted -and $InstalledBinary -and (Test-Path -LiteralPath $InstalledBinary)) {
        try {
            & $InstalledBinary daemon stop | Out-Null
        } catch {
        }
    }
    if ($ServerProc -and -not $ServerProc.HasExited) {
        Stop-Process -Id $ServerProc.Id -Force -ErrorAction SilentlyContinue
    }
    $env:PEARL_DOWNLOAD_BASE = $PreviousBase
    $env:PEARL_INSTALL_DIR = $PreviousDir
    $env:PEARL_CONFIG_DIR = $PreviousConfig
    $env:PEARL_SOCKET = $PreviousSocket
    $env:Path = $PreviousProcPath
    if ($HadUserPath) {
        if ($PreviousUserPathKind -eq [Microsoft.Win32.RegistryValueKind]::ExpandString) {
            $RestoreKey = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment', $true)
            if ($RestoreKey) {
                try {
                    $RestoreKey.SetValue('Path', $PreviousRawUserPath, [Microsoft.Win32.RegistryValueKind]::ExpandString)
                } finally {
                    $RestoreKey.Close()
                }
            }
        } else {
            [Environment]::SetEnvironmentVariable('Path', $PreviousRawUserPath, 'User')
        }
    } else {
        [Environment]::SetEnvironmentVariable('Path', $null, 'User')
    }
    Remove-Item -Recurse -Force -LiteralPath $WorkDir -ErrorAction SilentlyContinue
}
