param(
    [Parameter(Mandatory=$true)][string]$Binary,
    [string]$WorkDir = "",
    [string]$ExpectedVersion = ""
)
$ErrorActionPreference = 'Stop'
$Binary = (Resolve-Path -LiteralPath $Binary).Path
if ($WorkDir) {
    New-Item -ItemType Directory -Force -Path $WorkDir | Out-Null
    $smokeRoot = (Resolve-Path -LiteralPath $WorkDir).Path
} else {
    $smokeRoot = Join-Path ([System.IO.Path]::GetTempPath()) ('pearl-smoke-' + [guid]::NewGuid().ToString('N').Substring(0,8))
}
$previousConfig = $env:PEARL_CONFIG_DIR
$previousSocket = $env:PEARL_SOCKET
$previousColor = $env:NO_COLOR
$configRoot = Join-Path $smokeRoot 'config'
$workspace = Join-Path $smokeRoot 'workspace'
New-Item -ItemType Directory -Force -Path $configRoot, $workspace | Out-Null
$env:PEARL_CONFIG_DIR = $configRoot
$env:PEARL_SOCKET = Join-Path $smokeRoot 'p.sock'
$env:NO_COLOR = '1'
function Invoke-Pearl {
    param([Parameter(ValueFromRemainingArguments=$true)][string[]]$Arguments)
    $output = & $Binary @Arguments
    if ($LASTEXITCODE -ne 0) { throw "Pearl failed ($LASTEXITCODE): $Arguments" }
    return $output
}
try {
    'OPENROUTER_API_KEY=dummy-smoke-key' | Set-Content -LiteralPath (Join-Path $configRoot '.env')
    Invoke-Pearl version
    $versionInfo = Invoke-Pearl version --json | ConvertFrom-Json
    if (-not $versionInfo.version -or -not $versionInfo.commit -or -not $versionInfo.date) {
        throw "Version JSON missing required fields: $($versionInfo | ConvertTo-Json -Compress)"
    }
    if ($ExpectedVersion -and $versionInfo.version -ne $ExpectedVersion) {
        throw "Version mismatch: got '$($versionInfo.version)', want '$ExpectedVersion'"
    }
    Invoke-Pearl daemon --help
    Invoke-Pearl daemon start
    Invoke-Pearl job --workspace $workspace -n 'smoke job' 'Synthetic pending job; never execute'
    $jobs = Invoke-Pearl --workspace $workspace jobs --json | ConvertFrom-Json
    if (@($jobs).Count -ne 1 -or $jobs[0].status -ne 'pending') { throw 'Pending job missing from JSON output' }
    $details = Invoke-Pearl jobs view 'smoke job' --json | ConvertFrom-Json
    if ($details.job.id -ne 'smoke job') { throw 'Job details mismatch' }
    Invoke-Pearl cancel 'smoke job'
    $details = Invoke-Pearl jobs view 'smoke job' --json | ConvertFrom-Json
    if ($details.job.status -ne 'cancelled') { throw 'Cancellation failed' }
    Write-Output 'CLI smoke test passed'
} finally {
    & $Binary daemon stop | Out-Null
    $env:PEARL_CONFIG_DIR = $previousConfig
    $env:PEARL_SOCKET = $previousSocket
    $env:NO_COLOR = $previousColor
    # Keep the isolated logs/database for diagnosis; no user data is touched.
}
