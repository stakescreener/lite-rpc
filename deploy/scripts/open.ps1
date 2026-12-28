# Starts the node if it is stopped or asleep and opens its dashboard. This is
# what the desktop icon does (see icon.ps1). Messages are shown in a window.
$ErrorActionPreference = "Stop"
Set-Location (Split-Path -Parent $PSScriptRoot)
. "$PSScriptRoot\require-docker.ps1"
function Stop-WithMessage([string]$text) { # replaces the one that only prints
    Add-Type -AssemblyName System.Windows.Forms
    [void][Windows.Forms.MessageBox]::Show($text, "StakeScreener Lite RPC")
    exit 1
}
Assert-Docker

$envText = Get-Content ".env" -Raw
$port = [regex]::Match($envText, "(?m)^RPC_PORT=(\d+)").Groups[1].Value
if (-not $port) { $port = "8545" }
$url = "http://127.0.0.1:$port"

# Docker writes its progress to stderr, which is not an error.
$ErrorActionPreference = "Continue"
$out = docker compose up -d --no-build 2>&1 | Out-String
if ($LASTEXITCODE -ne 0) {
    Stop-WithMessage "The node could not be started. Run setup.cmd again. Docker says: $out"
}
# The dashboard also shows a node that is still starting or that has a problem.
for ($i = 0; $i -lt 60; $i++) {
    try {
        Invoke-RestMethod -TimeoutSec 3 "$url/api/status" | Out-Null
        break
    } catch {
        Start-Sleep -Seconds 1
    }
}
try { Invoke-WebRequest -UseBasicParsing -TimeoutSec 5 -Method Post "$url/wake" | Out-Null } catch { }
Start-Process "$url/dashboard"
