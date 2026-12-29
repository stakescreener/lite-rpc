# One-command startup of the StakeScreener Lite RPC:
#   .\scripts\setup.ps1 [-Lan] [-Proxy] [-Consensus lighthouse|prysm] [-NoWait]
#                       [-AlwaysOn] [-Build] [-NoIcon]
#   -AlwaysOn  the node never sleeps (SLEEP_AFTER=0 in .env; default 10m)
#   -Build     build the image here instead of downloading it
#   -NoIcon    do not add a desktop icon that starts the node
# Experimental validator modes (blocks not yet validated within the slot):
#   .\scripts\setup.ps1 -Mode validator|full -ExperimentalValidator [-Validator]
param(
    [ValidateSet("rpc", "validator", "full")] [string]$Mode = "rpc",
    [ValidateSet("lighthouse", "prysm")] [string]$Consensus = "lighthouse",
    [switch]$Lan,
    [switch]$Proxy,
    [switch]$Validator,
    [switch]$ExperimentalValidator,
    [switch]$NoWait,
    [switch]$AlwaysOn,
    [switch]$Build,
    [switch]$NoIcon,
    [int]$WaitMinutes = 20
)
$ErrorActionPreference = "Stop"
$Root = Split-Path -Parent $PSScriptRoot
Set-Location $Root

. "$PSScriptRoot\require-docker.ps1"

$experimental = $Mode -ne "rpc" -or $Validator
if ($experimental -and -not $ExperimentalValidator) {
    Stop-WithMessage "Validator modes are disabled in this release (blocks are not validated fast enough over p2p yet). Use the default rpc mode, or add -ExperimentalValidator to run them anyway."
}
if ($Validator -and $Mode -eq "rpc") {
    Stop-WithMessage "-Validator needs -Mode validator or -Mode full."
}
Assert-Docker

$profiles = @($Consensus)
if ($Proxy) { $profiles += "proxy" }
if ($Validator) { $profiles += $(if ($Consensus -eq "prysm") { "validator-prysm" } else { "validator" }) }

$EnvFile = Join-Path $Root ".env"
$envText = Get-Content $EnvFile -Raw
function Set-EnvValue([string]$key, [string]$value) {
    if ($script:envText -match "(?m)^$key=") {
        $script:envText = [regex]::Replace($script:envText, "(?m)^$key=.*$", "$key=$value")
    } else {
        $script:envText = $script:envText.TrimEnd() + "`n$key=$value`n"
    }
}
Set-EnvValue "PULSELITE_MODE" $Mode
Set-EnvValue "PULSELITE_EXPERIMENTAL_VALIDATOR" $(if ($experimental) { "true" } else { "false" })
Set-EnvValue "LIGHTHOUSE_EXTRA_FLAGS" $(if ($experimental) { "" } else { "--disable-deposit-contract-sync" })
Set-EnvValue "LH_FRESH_START" $(if ($experimental) { "false" } else { "true" })
Set-EnvValue "LH_DB_BUDGET_MB" $(if ($experimental) { "0" } else { "600" })
Set-EnvValue "LH_DB_DIR" $(if ($experimental) { "" } else { "/consensus-db" })
Set-EnvValue "LH_BLOCKS_QUOTA" $(if ($experimental) { "" } else { "256/86400" })
Set-EnvValue "COMPOSE_PROFILES" ($profiles -join ",")
# Only lighthouse can sleep together with the node.
if ($AlwaysOn -or $Consensus -eq "prysm") { Set-EnvValue "SLEEP_AFTER" "0" }
Set-EnvValue "RPC_BIND" $(if ($Lan) { "0.0.0.0" } else { "127.0.0.1" })

# The published lighthouse image needs a CPU with the ADX instructions; without
# them it crashes over and over (exit code 132). Check inside a container, where
# the flags are visible on every OS, and build the portable variant if needed.
$portable = "pulselite-lighthouse:v2.5.1-portable"
$lhImage = ([regex]::Match($envText, "(?m)^LIGHTHOUSE_IMAGE=(.*)$").Groups[1].Value).Trim()
if ($Consensus -eq "lighthouse" -and ($lhImage -eq "" -or $lhImage -eq $portable)) {
    $lhVersion = ([regex]::Match($envText, "(?m)^LIGHTHOUSE_PULSE_VERSION=(.*)$").Groups[1].Value).Trim()
    if (-not $lhVersion) { $lhVersion = "v2.5.1" }
    Write-Host "Checking whether this CPU can run the consensus client (downloads its image the first time)..."
    docker run --rm --entrypoint sh "registry.gitlab.com/pulsechaincom/lighthouse-pulse:$lhVersion" -c 'test $(uname -m) != x86_64 || grep -qw adx /proc/cpuinfo'
    $rc = $LASTEXITCODE
    if ($rc -eq 1) {
        if ($lhVersion -ne "v2.5.1") {
            Stop-WithMessage "This CPU has no ADX instructions and needs the portable lighthouse, which is only prepared for v2.5.1. Set LIGHTHOUSE_PULSE_VERSION=v2.5.1 in deploy\.env, or LIGHTHOUSE_IMAGE to your own portable image."
        }
        Write-Host "This CPU has no ADX instructions: preparing the portable version of lighthouse."
        docker build -t $portable -f consensus/Dockerfile.portable consensus
        if ($LASTEXITCODE -ne 0) { Stop-WithMessage "Preparing the portable lighthouse failed (see the messages above). Fix the problem and run setup again." }
        Set-EnvValue "LIGHTHOUSE_IMAGE" $portable
    } elseif ($rc -eq 0) {
        Set-EnvValue "LIGHTHOUSE_IMAGE" ""
    } else {
        Stop-WithMessage "Could not start the consensus client's image (see the messages above). Fix the problem and run setup again."
    }
}

# Every release is published as a ready-made image, built from its tag by
# GitHub (.github/workflows/image.yml). Without it, or with -Build, the image
# is built here from the source in this folder.
$version = (Get-Content (Join-Path (Split-Path -Parent $Root) "version.json") -Raw | ConvertFrom-Json).version
$image = "ghcr.io/stakescreener/lite-rpc:$version"
$up = "--build"
if (-not $Build) {
    Write-Host "Downloading $image..."
    $ErrorActionPreference = "Continue" # docker writes to stderr when there is none
    $null = & docker pull -q $image 2>&1
    if ($LASTEXITCODE -eq 0) { $up = "--no-build" }
    else { Write-Host "No ready-made image for this version could be downloaded; building it here (a few minutes)." }
    $ErrorActionPreference = "Stop"
}
Set-EnvValue "PULSELITE_IMAGE" $(if ($up -eq "--no-build") { $image } else { "" })
[IO.File]::WriteAllText($EnvFile, $envText)

# A host-path DATA_DIR gets its JWT here; a named volume gets it from pulselite.
$dataDir = ([regex]::Match($envText, "(?m)^DATA_DIR=(.*)$").Groups[1].Value).Trim()
if ($dataDir -match '^(\.|/|[A-Za-z]:)') {
    $DataPath = if ([IO.Path]::IsPathRooted($dataDir)) { $dataDir } else { Join-Path $Root $dataDir }
    New-Item -ItemType Directory -Force -Path $DataPath | Out-Null
    $Jwt = Join-Path $DataPath "jwt.hex"
    if (-not (Test-Path $Jwt) -or (Get-Item $Jwt).Length -eq 0) {
        $bytes = New-Object byte[] 32
        [Security.Cryptography.RandomNumberGenerator]::Create().GetBytes($bytes)
        [IO.File]::WriteAllText($Jwt, (($bytes | ForEach-Object { $_.ToString("x2") }) -join ""))
        Write-Host "Created shared JWT secret $Jwt"
    }
}

Write-Host "Starting StakeScreener Lite RPC: mode=$Mode consensus=$Consensus profiles=$($profiles -join ',')"
# Without WSL 2, Docker Desktop can ask in a window of its own, and waits for the answer.
Write-Host "If Docker Desktop asks for access to a file, click Yes."
docker compose up -d $up
if ($LASTEXITCODE -ne 0) { Stop-WithMessage "Starting the containers failed (see the messages above). Fix the problem and run setup again." }

$port = ([regex]::Match($envText, "(?m)^RPC_PORT=(\d+)").Groups[1].Value)
if (-not $port) { $port = "8545" }
$url = "http://127.0.0.1:$port"
Write-Host ""
Write-Host "Dashboard + RPC: $url  (open it in a browser)"
if (-not $NoIcon) {
    try { & "$PSScriptRoot\icon.ps1" } catch { Write-Host "No desktop icon added: $_" }
}
if ($Lan) { Write-Host "From other devices: http://<this-computer's-LAN-IP>:$port" }
if ($NoWait) { exit 0 }

Write-Host "Waiting for the node to become ready (Ctrl+C to stop waiting; the node keeps running)..."
$deadline = (Get-Date).AddMinutes($WaitMinutes)
$last = ""
while ((Get-Date) -lt $deadline) {
    try {
        $s = Invoke-RestMethod -TimeoutSec 5 "$url/api/status"
    } catch {
        $s = $null
    }
    if ($s -and $s.ready) {
        Write-Host ""
        Write-Host "READY: serving verified state and accepting transactions." -ForegroundColor Green
        Write-Host "Wallet settings: RPC URL $url | Chain ID 369 | Symbol PLS | Explorer https://scan.pulsefusion.io"
        exit 0
    }
    $msg = if ($s) { $s.summary } else { "starting containers..." }
    if ($msg -ne $last) { Write-Host ("  [{0}] {1}" -f (Get-Date -Format HH:mm:ss), $msg); $last = $msg }
    Start-Sleep -Seconds 5
}
Write-Host "Not ready after $WaitMinutes minutes; it may still be syncing. Check $url or 'docker compose logs -f'." -ForegroundColor Yellow
