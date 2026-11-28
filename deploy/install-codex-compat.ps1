param(
    [Parameter(Mandatory = $true)][string]$ArtifactsDirectory,
    [string]$CXPalmDirectory = (Join-Path $env:LOCALAPPDATA 'Programs\cxpalm-desktop')
)

$ErrorActionPreference = 'Stop'
function Send-CXPalmEnvironmentChange {
    if (-not ('CXPalmEnvironmentNotification' -as [type])) {
        Add-Type @'
using System;
using System.Runtime.InteropServices;
public static class CXPalmEnvironmentNotification {
    [DllImport("user32.dll", CharSet = CharSet.Unicode, SetLastError = true)]
    public static extern IntPtr SendMessageTimeout(IntPtr window, uint message,
        UIntPtr parameter, string value, uint flags, uint timeout, out UIntPtr result);
}
'@
    }
    $cxMessageResult = [UIntPtr]::Zero
    [void][CXPalmEnvironmentNotification]::SendMessageTimeout([IntPtr]0xffff, 0x001a,
        [UIntPtr]::Zero, 'Environment', 2, 1000, [ref]$cxMessageResult)
}
$cxArtifacts = (Resolve-Path -LiteralPath $ArtifactsDirectory).Path
$cxInstallation = (Resolve-Path -LiteralPath $CXPalmDirectory).Path
$cxMain = Join-Path $cxInstallation 'CXPalm.exe'
$cxAgent = Join-Path $cxInstallation 'resources\agent\cxpalm.exe'
$cxIntegration = Join-Path $env:LOCALAPPDATA 'CXPalm\integration'
$cxProxy = Join-Path $cxIntegration 'cxpalm-codex.exe'
$cxBackup = Join-Path $env:LOCALAPPDATA ('CXPalm\backups\codex-compat-' + (Get-Date -Format 'yyyyMMdd-HHmmss'))

foreach ($cxFile in @('cxpalm-codex.exe', 'cxpalm-codex-compat.exe')) {
    if (-not (Test-Path -LiteralPath (Join-Path $cxArtifacts $cxFile) -PathType Leaf)) {
        throw "Missing compatibility artifact $cxFile"
    }
}
if (-not (Test-Path -LiteralPath $cxMain -PathType Leaf) -or -not (Test-Path -LiteralPath $cxAgent -PathType Leaf)) {
    throw 'The selected directory must contain an installed CXPalm desktop and gateway.'
}

New-Item -ItemType Directory -Path $cxBackup -Force | Out-Null
New-Item -ItemType Directory -Path $cxIntegration -Force | Out-Null
$cxPreviousOverride = [Environment]::GetEnvironmentVariable('CODEX_CLI_PATH', 'User')
Copy-Item -LiteralPath $cxAgent -Destination (Join-Path $cxBackup 'cxpalm.exe')
if (Test-Path -LiteralPath $cxProxy) {
    Copy-Item -LiteralPath $cxProxy -Destination (Join-Path $cxBackup 'cxpalm-codex.exe')
}
@{ previousCodexCliPath = $cxPreviousOverride; gateway = $cxAgent; proxy = $cxProxy } |
    ConvertTo-Json | Set-Content -LiteralPath (Join-Path $cxBackup 'installation.json') -Encoding UTF8

# Closing the GUI releases the management stdin pipe. Its owned gateway then
# closes the database and SSH tunnel before the executable is replaced.
$cxProcesses = @(Get-CimInstance Win32_Process -Filter "Name='CXPalm.exe'" |
    Where-Object { $_.ExecutablePath -eq $cxMain -and $_.CommandLine -notmatch '--type=' })
foreach ($cxProcess in $cxProcesses) {
    Stop-Process -Id $cxProcess.ProcessId -ErrorAction Stop
}
$cxDeadline = (Get-Date).AddSeconds(15)
do {
    $cxOwnedAgents = @(Get-CimInstance Win32_Process -Filter "Name='cxpalm.exe'" |
        Where-Object { $_.ExecutablePath -eq $cxAgent })
    if ($cxOwnedAgents.Count -eq 0) { break }
    Start-Sleep -Milliseconds 200
} while ((Get-Date) -lt $cxDeadline)
if ($cxOwnedAgents.Count -gt 0) {
    throw 'The gateway is still shutting down. Its executable has been preserved.'
}

try {
    Copy-Item -LiteralPath (Join-Path $cxArtifacts 'cxpalm-codex-compat.exe') -Destination $cxAgent -Force
    Copy-Item -LiteralPath (Join-Path $cxArtifacts 'cxpalm-codex.exe') -Destination $cxProxy -Force
    [Environment]::SetEnvironmentVariable('CODEX_CLI_PATH', $cxProxy, 'User')
    Send-CXPalmEnvironmentChange
} catch {
    Copy-Item -LiteralPath (Join-Path $cxBackup 'cxpalm.exe') -Destination $cxAgent -Force
    [Environment]::SetEnvironmentVariable('CODEX_CLI_PATH', $cxPreviousOverride, 'User')
    Send-CXPalmEnvironmentChange
    Start-Process -FilePath $cxMain -WindowStyle Hidden
    throw
}
Start-Process -FilePath $cxMain -WindowStyle Hidden
@{ installed = $true; backup = $cxBackup; proxy = $cxProxy; codexRestartRequired = $true } |
    ConvertTo-Json -Compress
