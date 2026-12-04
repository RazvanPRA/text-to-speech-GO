<#
.SYNOPSIS
  Allows the phone to reach abook-voice through Windows Firewall, on private
  networks only (your home Wi-Fi), never on public ones.

.DESCRIPTION
  Adds one inbound rule: TCP on -Port, profile Private, remote addresses in
  the local subnet only. -Remove deletes it again. Run it from an elevated
  PowerShell (or through ./dev.sh firewall, which asks Windows for it).

  Docker Desktop may also have created its own rules for its backend that
  allow every profile. This script lists them so you can decide; it never
  changes rules it did not create.

  Also set PUBLISH_ADDR=<your LAN IP> in .env, so Docker publishes the port
  on the LAN interface only, and make sure Windows treats your home Wi-Fi as
  a Private network (Settings > Network & internet > Wi-Fi > properties).

.EXAMPLE
  .\scripts\firewall.ps1
  .\scripts\firewall.ps1 -Remove
#>
[CmdletBinding()]
param(
    [ValidateRange(1, 65535)]
    [int]$Port = 7878,
    [switch]$Remove
)

$ErrorActionPreference = 'Stop'
$ruleName = "abook-voice (TCP $Port, Private)"

$identity = [Security.Principal.WindowsIdentity]::GetCurrent()
$isAdmin = (New-Object Security.Principal.WindowsPrincipal $identity).IsInRole(
    [Security.Principal.WindowsBuiltInRole]::Administrator)
if (-not $isAdmin) {
    Write-Error "Run this from an elevated PowerShell (Run as administrator)."
    exit 1
}

$existing = Get-NetFirewallRule -DisplayName $ruleName -ErrorAction SilentlyContinue

if ($Remove) {
    if ($existing) {
        $existing | Remove-NetFirewallRule
        Write-Host "Removed: $ruleName"
    } else {
        Write-Host "Nothing to remove: no rule named '$ruleName'."
    }
    exit 0
}

if ($existing) {
    Write-Host "Already present: $ruleName"
} else {
    New-NetFirewallRule -DisplayName $ruleName `
        -Description 'abook-voice-server: phone on the home LAN only (scripts/firewall.ps1)' `
        -Direction Inbound -Action Allow -Protocol TCP -LocalPort $Port `
        -Profile Private -RemoteAddress LocalSubnet | Out-Null
    Write-Host "Added: $ruleName (inbound TCP $Port, Private profile, local subnet only)"
}

# Report other inbound allow rules that also cover the port on Public.
$public = Get-NetFirewallRule -Direction Inbound -Action Allow -Enabled True |
    Where-Object { $_.DisplayName -ne $ruleName -and ($_.Profile -match 'Public|Any') } |
    Where-Object {
        $pf = $_ | Get-NetFirewallPortFilter
        ($pf.Protocol -in @('TCP', 'Any')) -and ($pf.LocalPort -in @("$Port", 'Any'))
    }
$docker = $public | Where-Object { $_.DisplayName -match 'docker' }
if ($public) {
    Write-Warning "Other rules also allow TCP $Port on Public networks:"
    $public | ForEach-Object { Write-Warning ("  {0} (profile {1})" -f $_.DisplayName, $_.Profile) }
    if ($docker) {
        Write-Warning "Docker Desktop's rules are its own; restrict them yourself if you want, e.g.:"
        Write-Warning "  Get-NetFirewallRule -DisplayName '<name>' | Set-NetFirewallRule -Profile Private"
    }
} else {
    Write-Host "No other inbound rule allows TCP $Port on Public networks."
}

$profiles = Get-NetConnectionProfile | ForEach-Object { "{0} = {1}" -f $_.Name, $_.NetworkCategory }
Write-Host ("Network profiles: " + ($profiles -join '; '))
