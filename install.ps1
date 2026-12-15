# Pearl CLI installer for Windows: downloads the latest release binary,
# verifies its attested SHA-256 checksum, and installs or updates it in a user-owned
# directory.
#
# Usage:
#   gh auth login
#   irm https://raw.githubusercontent.com/August-H/pearl-cli/main/install.ps1 | iex
#
# Optional environment overrides (useful for mirrors and testing):
#   PEARL_INSTALL_DIR   target directory (default: %USERPROFILE%\bin)
#   PEARL_DOWNLOAD_BASE asset base URL (must use https://)

& {
    $ErrorActionPreference = "Stop"
    $ProgressPreference = "SilentlyContinue"

    function Resolve-LongPath([string]$Path) {
        $Full = [IO.Path]::GetFullPath($Path)
        if ($Full -notmatch "~") {
            return $Full
        }
        $Root = [IO.Path]::GetPathRoot($Full)
        $Rest = $Full.Substring($Root.Length)
        $Current = $Root
        foreach ($Part in ($Rest -split "[\\/]+")) {
            if (-not $Part) { continue }
            $Next = Join-Path $Current $Part
            if ($Part -match "~" -and (Test-Path -LiteralPath $Current)) {
                try {
                    $Entries = @([IO.Directory]::GetFileSystemEntries($Current, $Part))
                    if ($Entries.Count -eq 1) {
                        $Current = $Entries[0]
                        continue
                    }
                } catch {
                }
            }
            $Current = $Next
        }
        return $Current
    }

    function Normalize-DirPath([string]$Path, [switch]$ExpandEnv) {
        if (-not $Path) {
            return ""
        }
        $Value = $Path.Trim().Trim('"').Trim()
        if (-not $Value) {
            return ""
        }
        if ($ExpandEnv) {
            $Value = [Environment]::ExpandEnvironmentVariables($Value)
        }
        $Value = $Value.Replace("/", "\")
        if ($Value -notmatch "%") {
            try {
                if ([IO.Path]::IsPathRooted($Value)) {
                    $Value = Resolve-LongPath $Value
                }
            } catch {
            }
        }
        if ($Value.Length -gt 3) {
            $Value = $Value.TrimEnd("\")
        }
        return $Value
    }

    function Find-PearlInDirectory([string]$DirPath, [string]$TargetFullPath) {
        if (-not $DirPath -or $DirPath -match "%") {
            return $null
        }
        try {
            if (-not (Test-Path -LiteralPath $DirPath -PathType Container)) {
                return $null
            }
        } catch {
            return $null
        }
        $PathExts = @()
        if ($env:PATHEXT) {
            foreach ($Ext in ($env:PATHEXT -split ";")) {
                $TrimmedExt = $Ext.Trim()
                if ($TrimmedExt) {
                    $PathExts += $TrimmedExt
                }
            }
        }
        if ($PathExts.Count -eq 0) {
            $PathExts = @(".COM", ".EXE", ".BAT", ".CMD")
        }
        foreach ($Ext in $PathExts) {
            $Candidate = Join-Path $DirPath ("pearl" + $Ext.ToLowerInvariant())
            try {
                if (Test-Path -LiteralPath $Candidate -PathType Leaf) {
                    $CandidateFull = Resolve-LongPath $Candidate
                    if ($CandidateFull -ine $TargetFullPath) {
                        return $Candidate
                    }
                }
            } catch {
            }
        }
        return $null
    }

    function Send-EnvironmentChange {
        try {
            if (-not ("PearlInstallerNativeMethods" -as [type])) {
                Add-Type -TypeDefinition @'
using System;
using System.Runtime.InteropServices;
public static class PearlInstallerNativeMethods {
    [DllImport("user32.dll", SetLastError = true, CharSet = CharSet.Unicode)]
    public static extern IntPtr SendMessageTimeout(
        IntPtr hWnd, uint Msg, UIntPtr wParam, string lParam,
        uint fuFlags, uint uTimeout, out UIntPtr lpdwResult);
}
'@
            }
            $Result = [UIntPtr]::Zero
            [void][PearlInstallerNativeMethods]::SendMessageTimeout(
                [IntPtr]0xffff,
                0x001A,
                [UIntPtr]::Zero,
                "Environment",
                0x0002,
                5000,
                [ref]$Result
            )
        } catch {
            # Best-effort broadcast; registry update is already persisted.
        }
    }

    function Set-UserPathValue([string]$NewPath, [Microsoft.Win32.RegistryValueKind]$Kind) {
        if ($Kind -eq [Microsoft.Win32.RegistryValueKind]::ExpandString) {
            $WriteKey = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey("Environment", $true)
            if ($WriteKey) {
                try {
                    $WriteKey.SetValue("Path", $NewPath, [Microsoft.Win32.RegistryValueKind]::ExpandString)
                } finally {
                    $WriteKey.Close()
                }
                Send-EnvironmentChange
                return
            }
        }
        [Environment]::SetEnvironmentVariable("Path", $NewPath, "User")
    }

    $Repo = "August-H/pearl-cli"
    $GhHelp = "Install a current GitHub CLI (gh) and run 'gh auth login' for github.com."
    if (-not (Get-Command gh -ErrorAction SilentlyContinue)) {
        throw "Release verification requires gh. $GhHelp"
    }
    if (-not (Get-Command curl.exe -ErrorAction SilentlyContinue)) {
        throw "Pearl requires curl.exe for HTTPS downloads. Install curl for Windows."
    }
    $Tag = gh release view --repo "github.com/$Repo" --json tagName --jq .tagName
    if ($LASTEXITCODE -ne 0 -or $Tag -isnot [string] -or $Tag -cnotmatch '\Av[0-9][a-zA-Z0-9.+-]*\z') {
        throw "Failed to look up the latest release. $GhHelp"
    }
    $DownloadBase = if ($env:PEARL_DOWNLOAD_BASE -and $env:PEARL_DOWNLOAD_BASE.Trim()) {
        $env:PEARL_DOWNLOAD_BASE.Trim().TrimEnd("/")
    } else {
        "https://github.com/$Repo/releases/download/$Tag"
    }

    $BaseUri = $null
    if (-not [Uri]::TryCreate($DownloadBase, [UriKind]::Absolute, [ref]$BaseUri)) {
        throw "Invalid download URL: $DownloadBase"
    }
    if ($BaseUri.Scheme -ne "https") {
        throw "Download URL must use https:// (got $DownloadBase)"
    }

    $HomeDir = if ($HOME) { $HOME } else { $env:USERPROFILE }
    $InstallDir = if ($env:PEARL_INSTALL_DIR -and $env:PEARL_INSTALL_DIR.Trim()) {
        $env:PEARL_INSTALL_DIR.Trim()
    } else {
        Join-Path $HomeDir "bin"
    }

    if (-not [Environment]::Is64BitOperatingSystem) {
        throw "Unsupported architecture: Pearl requires 64-bit Windows."
    }
    $Arch = if ($env:PROCESSOR_ARCHITEW6432) {
        $env:PROCESSOR_ARCHITEW6432
    } else {
        $env:PROCESSOR_ARCHITECTURE
    }
    if ($Arch -eq "ARM64") {
        Write-Warning "Pearl ships x64 Windows binaries; they run on Arm through emulation."
    }
    $Asset = "pearl-windows-amd64.exe"

    function Get-ReleaseAsset([string]$Name, [int]$Limit) {
        $Destination = Join-Path $TempDir $Name
        curl.exe -q -fsSL --globoff --proto '=https' --proto-redir '=https' --tlsv1.2 `
            --max-filesize $Limit -o $Destination "$DownloadBase/$Name"
        if ($LASTEXITCODE -ne 0) {
            throw "Could not download $Name from $DownloadBase. Check https://github.com/$Repo/releases."
        }
        $Length = (Get-Item -LiteralPath $Destination).Length
        if ($Length -le 0 -or $Length -gt $Limit) {
            throw "Invalid download size for $Name; refusing to install."
        }
    }

    $TempDir = Join-Path ([IO.Path]::GetTempPath()) ("pearl-install-" + [Guid]::NewGuid().ToString("N"))
    New-Item -ItemType Directory -Force -Path $TempDir | Out-Null
    try {
        $BinaryPath = Join-Path $TempDir $Asset
        $ChecksumPath = "$BinaryPath.sha256"
        Get-ReleaseAsset "$Asset.sha256" 4096
        gh attestation verify $ChecksumPath --hostname github.com --repo $Repo `
            --signer-workflow "$Repo/.github/workflows/release.yml" `
            --source-ref "refs/tags/$Tag" --deny-self-hosted-runners
        if ($LASTEXITCODE -ne 0) {
            throw "Release attestation verification failed; refusing to install. $GhHelp"
        }

        $ChecksumRaw = [Text.Encoding]::ASCII.GetString([IO.File]::ReadAllBytes($ChecksumPath))
        $ChecksumMatch = [regex]::Match($ChecksumRaw, '\A([0-9a-f]{64})  ' + [regex]::Escape($Asset) + '\n\z')
        if (-not $ChecksumMatch.Success) {
            throw "Invalid SHA-256 checksum file for $Asset; refusing to install."
        }
        $Expected = $ChecksumMatch.Groups[1].Value
        Write-Host "Downloading Pearl ($Asset)..."
        Get-ReleaseAsset $Asset 268435456
        $Actual = (Get-FileHash -Algorithm SHA256 -LiteralPath $BinaryPath).Hash.ToLowerInvariant()
        if ($Actual -cnotmatch '\A[0-9a-f]{64}\z' -or $Actual -cne $Expected) {
            throw "Checksum mismatch; refusing to install.`n  expected $Expected`n  actual   $Actual"
        }

        $InstallDir = (New-Item -ItemType Directory -Force -Path $InstallDir).FullName
        if ($InstallDir.Length -gt 3) {
            $InstallDir = $InstallDir.TrimEnd("\")
        }
        $Target = Join-Path $InstallDir "pearl.exe"
        $TargetFullPath = Resolve-LongPath $Target
        $WasInstalled = Test-Path -LiteralPath $Target
        $PreviousVersion = ""
        $RestartDaemon = $false
        $RunningJobId = ""

        if ($WasInstalled) {
            $SavedEAP = $ErrorActionPreference
            $ErrorActionPreference = "Continue"
            try {
                $PrevLine = (& $Target version 2>$null | Select-Object -First 1)
                if ($LASTEXITCODE -eq 0 -and $PrevLine -match "^pearl version (.+)$") {
                    $PreviousVersion = $Matches[1].Trim()
                }
            } catch {
                $PreviousVersion = ""
            } finally {
                $ErrorActionPreference = $SavedEAP
            }

            $TargetRunning = @(Get-Process -Name "pearl" -ErrorAction SilentlyContinue | Where-Object {
                try {
                    $_.Path -and ((Resolve-LongPath $_.Path) -ieq $TargetFullPath)
                } catch {
                    $false
                }
            }).Count -gt 0

            if ($TargetRunning) {
                $SavedEAP = $ErrorActionPreference
                $ErrorActionPreference = "Continue"
                try {
                    $StatusJson = (& $Target daemon status --json 2>$null | Out-String)
                    if ($LASTEXITCODE -eq 0 -and $StatusJson.Trim()) {
                        $DaemonStatus = $StatusJson | ConvertFrom-Json
                        if ($DaemonStatus.current_job_id) {
                            $RunningJobId = [string]$DaemonStatus.current_job_id
                        } else {
                            & $Target daemon stop 2>$null | Out-Null
                            if ($LASTEXITCODE -eq 0) {
                                $RestartDaemon = $true
                            }
                        }
                    }
                } catch {
                    # Fall back to in-place rename replacement below.
                } finally {
                    $ErrorActionPreference = $SavedEAP
                }
            }
        }

        # Rename any existing binary aside first so replacement works on Windows even
        # when pearl.exe is still open in another process, and roll back on failure.
        $BackupPath = $null
        if ($WasInstalled) {
            $BackupPath = "$Target.old"
            if (Test-Path -LiteralPath $BackupPath) {
                try {
                    Remove-Item -LiteralPath $BackupPath -Force
                } catch {
                    $BackupPath = "$Target.old." + [Guid]::NewGuid().ToString("N").Substring(0, 8)
                }
            }
            Move-Item -LiteralPath $Target -Destination $BackupPath -Force
        }
        try {
            Move-Item -LiteralPath $BinaryPath -Destination $Target -Force
        } catch {
            if ($BackupPath -and (Test-Path -LiteralPath $BackupPath) -and -not (Test-Path -LiteralPath $Target)) {
                try {
                    Move-Item -LiteralPath $BackupPath -Destination $Target -Force
                } catch {
                }
            }
            throw
        }
        if ($BackupPath -and (Test-Path -LiteralPath $BackupPath)) {
            $Attempts = if ($RestartDaemon) { 10 } else { 1 }
            for ($i = 0; $i -lt $Attempts; $i++) {
                try {
                    Remove-Item -LiteralPath $BackupPath -Force
                    break
                } catch {
                    if ($i + 1 -lt $Attempts) {
                        Start-Sleep -Milliseconds 50
                    }
                }
            }
        }

        $NormalizedInstallDir = Normalize-DirPath $InstallDir
        $RawUserPath = ""
        $PathValueKind = [Microsoft.Win32.RegistryValueKind]::String
        $EnvKey = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey("Environment", $false)
        if ($EnvKey) {
            try {
                if ($EnvKey.GetValueNames() -contains "Path") {
                    $RawUserPath = [string]$EnvKey.GetValue("Path", "", [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
                    $PathValueKind = $EnvKey.GetValueKind("Path")
                }
            } finally {
                $EnvKey.Close()
            }
        } else {
            $RawUserPath = [string][Environment]::GetEnvironmentVariable("Path", "User")
        }

        $UserPathEntries = @()
        $InstallDirUserIndex = -1
        $ExistingInstallUserEntry = $null
        $ShadowInUserPath = $null
        $FirstShadowUserIndex = -1
        foreach ($Entry in ($RawUserPath -split ";")) {
            $Trimmed = $Entry.Trim()
            if (-not $Trimmed) { continue }
            $Idx = $UserPathEntries.Count
            $UserPathEntries += $Trimmed
            $NormalizedEntry = Normalize-DirPath $Trimmed -ExpandEnv
            if ($NormalizedEntry -ieq $NormalizedInstallDir) {
                if ($InstallDirUserIndex -lt 0) {
                    $InstallDirUserIndex = $Idx
                    $ExistingInstallUserEntry = $Trimmed
                }
                continue
            }
            if ($FirstShadowUserIndex -lt 0) {
                $FoundPearl = Find-PearlInDirectory $NormalizedEntry $TargetFullPath
                if ($FoundPearl) {
                    $FirstShadowUserIndex = $Idx
                    $ShadowInUserPath = $FoundPearl
                }
            }
        }

        if ($InstallDirUserIndex -lt 0) {
            if ($FirstShadowUserIndex -ge 0) {
                $NewUserPath = (@($InstallDir) + $UserPathEntries) -join ";"
                Set-UserPathValue $NewUserPath $PathValueKind
                Write-Host "Added $InstallDir to the front of your user PATH (ahead of $ShadowInUserPath); open a new terminal to pick it up."
            } else {
                $TrimmedUserPath = $RawUserPath.TrimEnd(";")
                $NewUserPath = if ($TrimmedUserPath) { "$TrimmedUserPath;$InstallDir" } else { $InstallDir }
                Set-UserPathValue $NewUserPath $PathValueKind
                Write-Host "Added $InstallDir to your user PATH; open a new terminal to pick it up."
            }
        } elseif ($FirstShadowUserIndex -ge 0 -and $FirstShadowUserIndex -lt $InstallDirUserIndex) {
            $OtherUserEntries = @()
            foreach ($Entry in $UserPathEntries) {
                if ((Normalize-DirPath $Entry -ExpandEnv) -ine $NormalizedInstallDir) {
                    $OtherUserEntries += $Entry
                }
            }
            $EntryToPrepend = if ($ExistingInstallUserEntry) { $ExistingInstallUserEntry } else { $InstallDir }
            $NewUserPath = (@($EntryToPrepend) + $OtherUserEntries) -join ";"
            Set-UserPathValue $NewUserPath $PathValueKind
            Write-Host "Moved $InstallDir ahead of $ShadowInUserPath in your user PATH; open a new terminal to pick it up."
        }

        $SessionPathEntries = @()
        $InstallDirSessionIndex = -1
        $ExistingInstallSessionEntry = $null
        $FirstShadowSessionIndex = -1
        foreach ($Entry in ([string]$env:Path -split ";")) {
            $Trimmed = $Entry.Trim()
            if (-not $Trimmed) { continue }
            $Idx = $SessionPathEntries.Count
            $SessionPathEntries += $Trimmed
            $NormalizedEntry = Normalize-DirPath $Trimmed
            if ($NormalizedEntry -ieq $NormalizedInstallDir) {
                if ($InstallDirSessionIndex -lt 0) {
                    $InstallDirSessionIndex = $Idx
                    $ExistingInstallSessionEntry = $Trimmed
                }
                continue
            }
            if ($FirstShadowSessionIndex -lt 0) {
                if (Find-PearlInDirectory $NormalizedEntry $TargetFullPath) {
                    $FirstShadowSessionIndex = $Idx
                }
            }
        }

        if ($InstallDirSessionIndex -lt 0) {
            if ($FirstShadowSessionIndex -ge 0) {
                $env:Path = (@($InstallDir) + $SessionPathEntries) -join ";"
            } else {
                $env:Path = if ($env:Path) { "$($env:Path.TrimEnd(';'));$InstallDir" } else { $InstallDir }
            }
        } elseif ($FirstShadowSessionIndex -ge 0 -and $FirstShadowSessionIndex -lt $InstallDirSessionIndex) {
            $OtherSessionEntries = @()
            foreach ($Entry in $SessionPathEntries) {
                if ((Normalize-DirPath $Entry) -ine $NormalizedInstallDir) {
                    $OtherSessionEntries += $Entry
                }
            }
            $EntryToPrepend = if ($ExistingInstallSessionEntry) { $ExistingInstallSessionEntry } else { $InstallDir }
            $env:Path = (@($EntryToPrepend) + $OtherSessionEntries) -join ";"
        }

        $Version = ""
        $SavedEAP = $ErrorActionPreference
        $ErrorActionPreference = "Continue"
        try {
            $VersionLine = (& $Target version 2>$null | Select-Object -First 1)
            if ($LASTEXITCODE -eq 0 -and $VersionLine) {
                if ($VersionLine -match "^pearl version (.+)$") {
                    $Version = $Matches[1].Trim()
                } else {
                    $Version = $VersionLine.Trim()
                }
            } elseif ($LASTEXITCODE -ne 0) {
                Write-Warning "Pearl was installed at $Target, but 'pearl version' exited with code $LASTEXITCODE."
            }
        } catch {
            Write-Warning "Pearl was installed but could not be executed; it may be blocked by antivirus."
        } finally {
            $ErrorActionPreference = $SavedEAP
        }

        if ($WasInstalled) {
            if ($PreviousVersion -and $Version -and $PreviousVersion -ne $Version) {
                Write-Host "Updated $Target ($PreviousVersion -> $Version)"
            } elseif ($Version) {
                Write-Host "Updated $Target ($Version)"
            } else {
                Write-Host "Updated $Target"
            }
        } elseif ($Version) {
            Write-Host "Installed $Target ($Version)"
        } else {
            Write-Host "Installed $Target"
        }

        if ($RunningJobId) {
            Write-Host "Job $RunningJobId is still running on the old version; run `"pearl daemon restart`" after it finishes."
        } elseif ($RestartDaemon) {
            $SavedEAP = $ErrorActionPreference
            $ErrorActionPreference = "Continue"
            try {
                & $Target daemon start
                if ($LASTEXITCODE -ne 0) {
                    Write-Warning 'Could not restart the Pearl daemon; run "pearl daemon start" manually.'
                }
            } catch {
                Write-Warning 'Could not restart the Pearl daemon; run "pearl daemon start" manually.'
            } finally {
                $ErrorActionPreference = $SavedEAP
            }
        }

        $ShadowInMachinePath = $null
        $MachinePath = [string][Environment]::GetEnvironmentVariable("Path", "Machine")
        if ($MachinePath) {
            foreach ($Entry in ($MachinePath -split ";")) {
                $NormalizedEntry = Normalize-DirPath $Entry -ExpandEnv
                if (-not $NormalizedEntry) { continue }
                if ($NormalizedEntry -ieq $NormalizedInstallDir) {
                    break
                }
                $FoundPearl = Find-PearlInDirectory $NormalizedEntry $TargetFullPath
                if ($FoundPearl) {
                    $ShadowInMachinePath = $FoundPearl
                    break
                }
            }
        }

        if ($ShadowInMachinePath) {
            Write-Warning "Another pearl binary ($ShadowInMachinePath) is on your system PATH and will take precedence over $Target in new terminals."
        } else {
            $ResolvedPearl = Get-Command "pearl" -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1
            if ($ResolvedPearl -and $ResolvedPearl.Source) {
                $ResolvedFull = Resolve-LongPath $ResolvedPearl.Source
                if ($ResolvedFull -ine $TargetFullPath) {
                    Write-Warning "Another pearl binary ($($ResolvedPearl.Source)) appears earlier on your PATH than $Target."
                }
            }
        }

        if (-not $WasInstalled) {
            Write-Host 'Next step: run "pearl auth login chatgpt" (or claude / antigravity), then "pearl model".'
        }
    } finally {
        Remove-Item -Recurse -Force -LiteralPath $TempDir -ErrorAction SilentlyContinue
    }
}
