# Builds the stupid projects server (with its tray icon) for Windows and installs it to run at logon and stay
# running. Run from the repository root (or the copy deploy-windows.sh makes) in an elevated PowerShell:
#   powershell -ExecutionPolicy Bypass -File scripts\install-windows.ps1
$ErrorActionPreference = 'Stop'

$root = Split-Path -Parent $PSScriptRoot
$serverDir = Join-Path $root 'server'
$installDir = Join-Path $env:LOCALAPPDATA 'StupidProjects\app'
$exe = Join-Path $installDir 'StupidProjects.exe'
$taskName = 'stupid projects'
$port = 7447

$go = Get-Command go -ErrorAction SilentlyContinue
$goPath = if ($go) { $go.Source } else { 'C:\Program Files\Go\bin\go.exe' }
if (-not (Test-Path $goPath)) { throw 'Go not found. Install it with: winget install GoLang.Go' }

# Build first, so a failed build leaves the running app alone.
$built = Join-Path $env:TEMP 'StupidProjects-build.exe'
Push-Location $serverDir
try {
    # windowsgui: no console window. The server and tray are one process.
    & $goPath build -ldflags '-H=windowsgui -s -w' -o $built .
    if ($LASTEXITCODE -ne 0) { throw "go build failed with exit code $LASTEXITCODE" }
} finally {
    Pop-Location
}

# Stop the running app so its file can be replaced. Earlier versions were a .NET app with many files.
Stop-ScheduledTask -TaskName $taskName -ErrorAction SilentlyContinue
Get-Process StupidProjects -ErrorAction SilentlyContinue | Stop-Process -Force
Start-Sleep -Seconds 1
if (Test-Path $installDir) { Remove-Item -Recurse -Force $installDir }
New-Item -ItemType Directory -Force -Path $installDir | Out-Null
Move-Item $built $exe

# Only Tailscale peers may reach the web app. A rule for the program also stops Windows from asking
# (and, if dismissed, adding a block rule) the first time it listens.
Get-NetFirewallRule -DisplayName 'stupid projects*' -ErrorAction SilentlyContinue | Remove-NetFirewallRule
Get-NetFirewallApplicationFilter -Program $exe -ErrorAction SilentlyContinue | Get-NetFirewallRule | Remove-NetFirewallRule
New-NetFirewallRule -DisplayName 'stupid projects (Tailscale)' -Direction Inbound -Action Allow -Protocol TCP `
    -LocalPort $port -Program $exe -RemoteAddress '100.64.0.0/10', 'fd7a:115c:a1e0::/48' -Profile Any | Out-Null

# Starts at logon in the signed-in desktop session (the tray icon needs one), and every 5 minutes after
# that, so it comes back if it exits. A second copy exits at once, and the task ignores new runs while
# one is running.
$user = [System.Security.Principal.WindowsIdentity]::GetCurrent().Name
$action = New-ScheduledTaskAction -Execute $exe -WorkingDirectory $installDir
$trigger = New-ScheduledTaskTrigger -AtLogOn -User $user
$trigger.Repetition = (New-ScheduledTaskTrigger -Once -At (Get-Date) -RepetitionInterval (New-TimeSpan -Minutes 5)).Repetition
$settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -StartWhenAvailable `
    -ExecutionTimeLimit ([TimeSpan]::Zero) -MultipleInstances IgnoreNew -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1)
$principal = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel Limited
Register-ScheduledTask -TaskName $taskName -Action $action -Trigger $trigger -Settings $settings -Principal $principal -Force | Out-Null

# Serve the web app over HTTPS at https://<MagicDNS name> for passkeys (WebAuthn needs HTTPS and a domain).
# Tailscale proxies from 127.0.0.1 and keeps the Host header. Needs HTTPS certificates enabled for the tailnet.
$tailscale = Get-Command tailscale -ErrorAction SilentlyContinue
$tailscalePath = if ($tailscale) { $tailscale.Source } else { Join-Path $env:ProgramFiles 'Tailscale\tailscale.exe' }
if (Test-Path $tailscalePath) {
    & $tailscalePath serve --bg --https=443 "http://127.0.0.1:$port" | Out-Null
    if ($LASTEXITCODE -ne 0) { Write-Warning "tailscale serve failed with exit code $LASTEXITCODE, so passkeys won't work" }
} else {
    Write-Warning 'Tailscale not found, so the web app has no HTTPS address and passkeys will not work'
}

# New projects from the web app are created here.
New-Item -ItemType Directory -Force -Path (Join-Path $env:USERPROFILE 'environments\personal') | Out-Null

Start-ScheduledTask -TaskName $taskName
Start-Sleep -Seconds 3
if (-not (Get-Process StupidProjects -ErrorAction SilentlyContinue)) { throw 'stupid projects did not start. Is a user signed in at the console?' }
$serve = if (Test-Path $tailscalePath) { & $tailscalePath serve status --json 2>$null | ConvertFrom-Json -ErrorAction SilentlyContinue }
$httpsHost = if ($serve -and $serve.Web) { ($serve.Web.PSObject.Properties.Name | Where-Object { $_ -like '*:443' } | Select-Object -First 1) -replace ':443$', '' }
$url = if ($httpsHost) { "https://$httpsHost" } else { "http://127.0.0.1:$port" }
Write-Output "Installed $exe and started it. Web app: $url (password in $env:APPDATA\StupidProjects\web-password until a passkey is registered)"
