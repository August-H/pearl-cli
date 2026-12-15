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
[IO.File]::WriteAllText("$AssetPath.sha256", "$Hash  $Asset`n")

function curl.exe {
    $Name = [IO.Path]::GetFileName($args[12])
    $Limit = if ($Name -eq $Asset) { 268435456 } elseif ($Name -eq "$Asset.sha256") { 4096 } else { throw "Unexpected file: $Name" }
    $Expected = "-q -fsSL --globoff --proto =https --proto-redir =https --tlsv1.2 --max-filesize $Limit -o $($args[11]) https://fixtures.invalid/$Name"
    if (($args -join ' ') -cne $Expected) { throw "Unexpected curl arguments: $args" }
    Copy-Item -LiteralPath (Join-Path $ServeDir $Name) -Destination $args[11]
    $global:LASTEXITCODE = 0
}

$Verified = Join-Path $WorkDir 'verified'
$RejectAttestation = $false
function gh {
    $Repo = 'August-H/pearl-cli'
    if (($args -join ' ') -ceq "release view --repo github.com/$Repo --json tagName --jq .tagName") {
        $global:LASTEXITCODE = 0
        return 'v9.8.7'
    }
    $Expected = "attestation verify $($args[2]) --hostname github.com --repo $Repo --signer-workflow $Repo/.github/workflows/release.yml --source-ref refs/tags/v9.8.7 --deny-self-hosted-runners"
    if (($args -join ' ') -cne $Expected) { throw "Unexpected gh arguments: $args" }
    if ([IO.File]::ReadAllText($args[2]) -cne [IO.File]::ReadAllText("$AssetPath.sha256")) { throw 'Wrong manifest' }
    [IO.File]::WriteAllText($Verified, 'verified')
    $global:LASTEXITCODE = if ($RejectAttestation) { 1 } else { 0 }
}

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
    $env:PEARL_DOWNLOAD_BASE = 'https://fixtures.invalid'

    # 1. Valid checksum installs and runs the binary.
    $InstallOk = Join-Path $WorkDir 'install-ok'
    $env:PEARL_INSTALL_DIR = $InstallOk
    & (Join-Path $RepoRoot 'install.ps1')
    if (-not (Test-Path -LiteralPath $Verified)) { throw 'Installer skipped release verification' }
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

    $InstallBad = Join-Path $WorkDir 'install-bad'
    $env:PEARL_INSTALL_DIR = $InstallBad
    New-Item -ItemType Directory -Path $InstallBad | Out-Null
    $PreviousBinary = Join-Path $InstallBad 'pearl.exe'
    [IO.File]::WriteAllText($PreviousBinary, 'previous version')
    function Assert-Rejected([string]$Reason) {
        try {
            & (Join-Path $RepoRoot 'install.ps1')
        } catch {
            if ($_.Exception.Message -notmatch $Reason) { throw }
            if ([IO.File]::ReadAllText($PreviousBinary) -cne 'previous version') {
                throw "Installer replaced the old binary after $Reason"
            }
            return
        }
        throw "Expected installer to fail: $Reason"
    }

    $RejectAttestation = $true
    Assert-Rejected 'attestation verification failed'
    $RejectAttestation = $false
    [IO.File]::WriteAllText("$AssetPath.sha256", ('0' * 64) + "  $Asset`n")
    Assert-Rejected 'Checksum mismatch'
    [IO.File]::WriteAllText("$AssetPath.sha256", "$Hash  other`n")
    Assert-Rejected 'Invalid SHA-256'
    [IO.File]::WriteAllText("$AssetPath.sha256", "$Hash  $Asset`n`n")
    Assert-Rejected 'Invalid SHA-256'
    [IO.File]::WriteAllText("$AssetPath.sha256", '')
    Assert-Rejected 'Invalid download size'
    $env:PEARL_DOWNLOAD_BASE = 'http://127.0.0.1'
    Assert-Rejected 'must use https'

    Write-Output 'Installer test passed (install.ps1)'
} finally {
    if ($DaemonStarted -and $InstalledBinary -and (Test-Path -LiteralPath $InstalledBinary)) {
        try {
            & $InstalledBinary daemon stop | Out-Null
        } catch {
        }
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
