# Adds a desktop icon that starts the node and opens its dashboard.
#   .\scripts\icon.ps1 [-Remove]
# Run it again after moving this folder.
param([switch]$Remove)
$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $PSScriptRoot
$file = Join-Path ([Environment]::GetFolderPath("Desktop")) "StakeScreener Lite RPC.lnk"
if (Test-Path $file) { Remove-Item $file }
if ($Remove) { exit 0 }
$link = (New-Object -ComObject WScript.Shell).CreateShortcut($file)
$link.TargetPath = Join-Path $env:SystemRoot "System32\WindowsPowerShell\v1.0\powershell.exe"
$link.Arguments = "-NoProfile -ExecutionPolicy Bypass -WindowStyle Hidden -File `"$(Join-Path $PSScriptRoot 'open.ps1')`""
$link.WorkingDirectory = $root
$link.IconLocation = Join-Path $root "icon\lite-rpc.ico"
$link.Description = "Start the PulseChain node and open its dashboard"
$link.WindowStyle = 7
$link.Save()
Write-Host "Icon added to the desktop: StakeScreener Lite RPC"
