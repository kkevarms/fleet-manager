<#
Fleet Manager installer for Windows.

Open PowerShell as Administrator (right-click the Start button, then choose
"Terminal (Admin)" or "Windows PowerShell (Admin)") and paste one of these.

Set up the dashboard (the hub) on this computer:
  [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12; & ([scriptblock]::Create((New-Object Net.WebClient).DownloadString('https://github.com/kkevarms/fleet-manager/releases/latest/download/install.ps1'))) hub

Set up a mining rig (the dashboard's "Add a rig" button shows this line with a
join code filled in):
  [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12; & ([scriptblock]::Create((New-Object Net.WebClient).DownloadString('https://github.com/kkevarms/fleet-manager/releases/latest/download/install.ps1'))) agent -Join FM1.xxxx

Running it again updates what is installed and keeps your settings and data.

What it does: downloads the program for this computer from the project's
GitHub release, checks the download against the release's SHA256SUMS, copies it
to C:\Program Files\FleetManager, and sets it up to start with Windows (a
scheduled task). It changes nothing else.

  install.ps1 hub                          set up the dashboard on this computer
  install.ps1 agent [-Join CODE]           set up this computer as a mining rig
  install.ps1 uninstall hub|agent [-Purge] remove it (-Purge also deletes its data)
  install.ps1 help

Options for hub and agent:
  -Join CODE     pair this rig with your hub (made by the dashboard's Add a rig
                 button). Also read from the FLEET_JOIN_CODE environment variable.
  -Version TAG   install that release (for example v0.2.0)
  -NoService     install the program only; do not set up starting with Windows

Settings for packagers and tests (all optional): FLEET_BASE_URL (download
folder, https:// or file://), FLEET_INSTALL_DIR, FLEET_AGENT_DATA, FLEET_HUB_DATA.
#>
param(
    [Parameter(Position = 0)][string]$Action = 'help',
    [Parameter(Position = 1)][string]$Target = '',
    [string]$Join = '',
    [string]$Version = '',
    [switch]$NoService,
    [switch]$Purge
)

Set-StrictMode -Version 2
$ErrorActionPreference = 'Stop'

$script:FleetStampedVersion = '@@VERSION@@'
$script:FleetReleases = 'https://github.com/kkevarms/fleet-manager/releases'
$script:FleetHubPort = 9500
$script:FleetTaskName = @{ agent = 'Fleet Manager agent'; hub = 'Fleet Manager hub' }
$script:FleetTmp = $null
$script:FleetDataWait = 15

# ---- small helpers -----------------------------------------------------------

function Say([string]$Text = '') { Write-Host $Text }

# Errors are thrown, never "exit": this script usually runs inside the person's
# own PowerShell window, and exit would close it.
function Stop-Install([string]$Text) { throw $Text }

# A path that ends up in a task or a command may contain only these characters.
function Test-SafePath([string]$Name, [string]$Path) {
    if ($Path -notmatch '^[A-Za-z]:\\') { Stop-Install "$Name must be a full path such as C:\FleetManager, got '$Path'" }
    if ($Path -notmatch '\A[A-Za-z0-9 ._:()\\-]+\z') { Stop-Install "$Name may only use letters, digits, spaces and . _ - ( ) : \, got '$Path'" }
    if ($Path -match '(\A|\\)\.\.?(\\|\z)') { Stop-Install "$Name must not contain . or .. parts, got '$Path'" }
}

function Get-Setting([string]$Name, [string]$Default) {
    $v = [Environment]::GetEnvironmentVariable($Name)
    if ([string]::IsNullOrEmpty($v)) { return $Default }
    return $v
}

function Get-Settings {
    $programFiles = Get-Setting 'ProgramFiles' 'C:\Program Files'
    $programData = Get-Setting 'ProgramData' 'C:\ProgramData'
    $s = [pscustomobject]@{
        InstallDir = Get-Setting 'FLEET_INSTALL_DIR' (Join-Path $programFiles 'FleetManager')
        AgentData  = Get-Setting 'FLEET_AGENT_DATA' (Join-Path $programData 'FleetAgent')
        HubData    = Get-Setting 'FLEET_HUB_DATA' (Join-Path $programData 'FleetHub')
    }
    Test-SafePath 'FLEET_INSTALL_DIR' $s.InstallDir
    Test-SafePath 'FLEET_AGENT_DATA' $s.AgentData
    Test-SafePath 'FLEET_HUB_DATA' $s.HubData
    return $s
}

function Test-Tag([string]$Tag) {
    if ($Tag -eq 'latest') { return }
    if ($Tag.Length -gt 40 -or $Tag -cnotmatch '\Av[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?\z') {
        Stop-Install "-Version wants a release name such as v0.2.0, got '$Tag'"
    }
}

function Test-JoinCode([string]$Code) {
    if ([string]::IsNullOrEmpty($Code)) { return }
    if ($Code -notmatch '^FM1\.') { Stop-Install "that is not a join code (they start with FM1.). Make one with the dashboard's Add a rig button." }
    if ($Code -notmatch '\A[A-Za-z0-9._-]+\z') { Stop-Install "the join code has characters a join code never has; copy it again from the dashboard" }
}

# Where to download from: the release this script came from, unless told otherwise.
function Get-BaseUrl([string]$Tag) {
    $base = Get-Setting 'FLEET_BASE_URL' ''
    if ($base -ne '') {
        $base = $base.TrimEnd('/')
    } elseif ($Tag -eq 'latest') {
        $base = "$script:FleetReleases/latest/download"
    } else {
        $base = "$script:FleetReleases/download/$Tag"
    }
    if ($base -notmatch '^(https|file)://') { Stop-Install "the download address must start with https:// (or file:// for a local folder), got '$base'" }
    if ($base -notmatch '\A[A-Za-z0-9._~:/%+@-]+\z') { Stop-Install "the download address has characters that are not allowed: '$base'" }
    return $base
}

# ---- the parts that only exist on Windows -----------------------------------
# Kept apart, in small functions, so the rest can be tested anywhere.

function Test-Admin {
    $id = [Security.Principal.WindowsIdentity]::GetCurrent()
    return ([Security.Principal.WindowsPrincipal]$id).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
}

function Get-Arch {
    $arch = $env:PROCESSOR_ARCHITEW6432
    if (-not $arch) { $arch = $env:PROCESSOR_ARCHITECTURE }
    if ($arch -eq 'AMD64') { return 'amd64' }
    Stop-Install "this computer's processor ($arch) is not supported yet. Supported: 64-bit Intel/AMD (x64)."
}

# Only the listed accounts can read or change the folder: SYSTEM and
# Administrators, and optionally LOCAL SERVICE (the account the hub runs as).
# The SIDs are the same in every language of Windows.
function Set-PrivateFolder([string]$Path, [bool]$LocalService) {
    New-Item -ItemType Directory -Force -Path $Path | Out-Null
    $grants = @('*S-1-5-18:(OI)(CI)F', '*S-1-5-32-544:(OI)(CI)F')
    if ($LocalService) { $grants += '*S-1-5-19:(OI)(CI)M' }
    & icacls.exe $Path /inheritance:r /grant:r @grants | Out-Null
    if ($LASTEXITCODE -ne 0) { Stop-Install "could not make $Path private (icacls failed with $LASTEXITCODE)" }
}

function Set-MachineEnv([string]$Name, [string]$Value) {
    [Environment]::SetEnvironmentVariable($Name, $Value, 'Machine')
    [Environment]::SetEnvironmentVariable($Name, $Value, 'Process')
}

function Remove-MachineEnv([string]$Name) {
    [Environment]::SetEnvironmentVariable($Name, $null, 'Machine')
    [Environment]::SetEnvironmentVariable($Name, $null, 'Process')
}

function Get-TaskState([string]$Name) {
    $t = Get-ScheduledTask -TaskName $Name -ErrorAction SilentlyContinue
    if ($null -eq $t) { return 'None' }
    return [string]$t.State
}

# Starts at boot, as an account with no password. The agent runs as SYSTEM,
# because it has to control the GPUs; the hub listens on the network, so it
# runs as the least-privileged account there is, LOCAL SERVICE.
function Register-FleetTask([string]$Name, [string]$Exe, [string]$Account, [string]$Description) {
    $action = New-ScheduledTaskAction -Execute $Exe -Argument 'run'
    $trigger = New-ScheduledTaskTrigger -AtStartup
    $principal = New-ScheduledTaskPrincipal -UserId $Account -LogonType ServiceAccount -RunLevel Highest
    $settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -StartWhenAvailable `
        -ExecutionTimeLimit (New-TimeSpan -Seconds 0) -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1) -MultipleInstances IgnoreNew
    Register-ScheduledTask -TaskName $Name -Action $action -Trigger $trigger -Principal $principal -Settings $settings -Description $Description -Force | Out-Null
}

function Start-FleetTask([string]$Name) { Start-ScheduledTask -TaskName $Name }

function Stop-FleetTask([string]$Name, [string]$Exe) {
    if ((Get-TaskState $Name) -ne 'None') {
        Stop-ScheduledTask -TaskName $Name -ErrorAction SilentlyContinue
    }
    # a copy started by hand would keep the file locked
    $running = @(Get-Process | Where-Object { $_.Path -eq $Exe })
    $running | Stop-Process -Force -ErrorAction SilentlyContinue
    $running | Wait-Process -Timeout 10 -ErrorAction SilentlyContinue
}

function Unregister-FleetTask([string]$Name) {
    if ((Get-TaskState $Name) -ne 'None') {
        Unregister-ScheduledTask -TaskName $Name -Confirm:$false
    }
}

function Set-HubFirewall([string]$Exe) {
    Remove-NetFirewallRule -DisplayName 'Fleet Manager hub' -ErrorAction SilentlyContinue
    New-NetFirewallRule -DisplayName 'Fleet Manager hub' -Direction Inbound -Action Allow -Protocol TCP -LocalPort $script:FleetHubPort `
        -Program $Exe -Profile Private | Out-Null
}

function Remove-HubFirewall {
    Remove-NetFirewallRule -DisplayName 'Fleet Manager hub' -ErrorAction SilentlyContinue
}

function Test-PublicNetwork {
    $p = Get-NetConnectionProfile -ErrorAction SilentlyContinue | Where-Object { [string]$_.NetworkCategory -eq 'Public' }
    return ($null -ne $p)
}

# ---- downloading -----------------------------------------------------------------

function Get-File([string]$Url, [string]$Out) {
    $wc = New-Object System.Net.WebClient
    try {
        $wc.DownloadFile($Url, $Out)
    } catch {
        Stop-Install "could not download $Url`n$($_.Exception.Message)`nCheck this computer's internet connection, and that the release exists: $script:FleetReleases"
    } finally {
        $wc.Dispose()
    }
}

# Get-Verified NAME DEST downloads one release file and refuses to go on unless
# it matches the release's SHA256SUMS.
function Get-Verified([string]$Base, [string]$Name, [string]$Dest) {
    $sums = Join-Path $script:FleetTmp 'SHA256SUMS'
    if (-not (Test-Path -LiteralPath $sums)) { Get-File "$Base/SHA256SUMS" $sums }
    $found = @()
    foreach ($line in [IO.File]::ReadAllLines($sums)) {
        if ($line -match '^([0-9A-Fa-f]{64})\s+\*?(\S.*?)\s*$' -and $Matches[2] -ceq $Name) { $found += $Matches[1].ToLowerInvariant() }
    }
    if ($found.Count -ne 1) { Stop-Install "SHA256SUMS has no single checksum for $Name, so the download cannot be checked. Nothing was installed." }
    Get-File "$Base/$Name" $Dest
    $got = (Get-FileHash -Algorithm SHA256 -LiteralPath $Dest).Hash.ToLowerInvariant()
    if ($got -ne $found[0]) {
        Stop-Install "the downloaded $Name does not match its checksum, so it was thrown away (expected $($found[0]), got $got). Nothing was installed. Try again; if it keeps happening, do not use this download."
    }
}

# Run a program and keep its output. Programs write to the error stream and
# PowerShell would turn that into a failure, so errors are relaxed meanwhile.
function Invoke-Program([string]$Exe, [string[]]$Arguments) {
    $old = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try {
        $lines = & $Exe @Arguments 2>&1 | ForEach-Object { "$_" }
        $code = $LASTEXITCODE
    } finally {
        $ErrorActionPreference = $old
    }
    return [pscustomobject]@{ Code = $code; Text = (($lines | Out-String).TrimEnd()) }
}

# Get-Program NAME: download, check and test-run one program into the temp folder.
function Get-Program([string]$Base, [string]$Arch, [string]$Name) {
    $asset = "$Name-windows-$Arch.exe"
    $file = Join-Path $script:FleetTmp "$Name.exe"
    Get-Verified $Base $asset $file
    $r = Invoke-Program $file @('version')
    if ($r.Code -ne 0) { Stop-Install "the downloaded $Name does not run on this computer: $($r.Text)" }
    return [pscustomobject]@{ File = $file; Version = ($r.Text -replace "^$Name ", '') }
}

function Get-InstalledVersion([string]$Exe) {
    if (-not (Test-Path -LiteralPath $Exe)) { return '' }
    $r = Invoke-Program $Exe @('version')
    if ($r.Code -eq 0) { return $r.Text }
    return ''
}

function Test-SameFile([string]$A, [string]$B) {
    if (-not (Test-Path -LiteralPath $A) -or -not (Test-Path -LiteralPath $B)) { return $false }
    return ((Get-FileHash -Algorithm SHA256 -LiteralPath $A).Hash -eq (Get-FileHash -Algorithm SHA256 -LiteralPath $B).Hash)
}

# Copy-Program replaces a program that may have just been stopped; Windows keeps
# the file locked for a moment after the program exits.
function Copy-Program([string]$From, [string]$To) {
    New-Item -ItemType Directory -Force -Path (Split-Path -Parent $To) | Out-Null
    $new = "$To.new"
    Copy-Item -LiteralPath $From -Destination $new -Force
    for ($i = 0; $i -lt 20; $i++) {
        try {
            Move-Item -LiteralPath $new -Destination $To -Force
            return
        } catch {
            Start-Sleep -Milliseconds 500
        }
    }
    Remove-Item -LiteralPath $new -Force -ErrorAction SilentlyContinue
    Stop-Install "could not replace $To; is it still running? Stop it and try again."
}

# Remove-Program deletes a program that may have only just been stopped.
function Remove-Program([string]$Exe) {
    for ($i = 0; $i -lt 20; $i++) {
        try {
            Remove-Item -LiteralPath $Exe -Force
            return
        } catch {
            Start-Sleep -Milliseconds 500
        }
    }
    Stop-Install "could not delete $Exe; is it still running? Stop it and try again."
}

# ---- install ----------------------------------------------------------------------

# The service finds its data folder through a machine-wide setting made just
# before it starts. If it did not get it, it works in another folder, and what
# this installer set up (the pairing, the setup code) would be invisible to it.
# Say so, rather than leave a mystery.
function Confirm-DataFolder([string]$Marker, [string]$Name) {
    for ($i = 0; $i -lt $script:FleetDataWait -and -not (Test-Path -LiteralPath $Marker); $i++) { Start-Sleep -Seconds 1 }
    if (Test-Path -LiteralPath $Marker) { return }
    Say ''
    Write-Host "Warning: $Name is running, but it has not used its data folder ($(Split-Path -Parent $Marker)) yet." -ForegroundColor Yellow
    Write-Host 'Windows may not have passed the folder setting on to it yet. Restart this computer once, then check the dashboard.' -ForegroundColor Yellow
}

function Wait-FleetTask([string]$Name, [string]$Exe) {
    for ($i = 0; $i -lt 10; $i++) {
        if ((Get-TaskState $Name) -eq 'Running') {
            Start-Sleep -Seconds 3 # one that dies right after starting should not count as started
            if ((Get-TaskState $Name) -eq 'Running') { return }
        }
        Start-Sleep -Seconds 1
    }
    # Say why: run it in front of the person for a few seconds and show what it printed.
    Say "$Name did not stay running. Running it by hand to see why:"
    $out = Join-Path $script:FleetTmp 'why.out'
    $err = Join-Path $script:FleetTmp 'why.err'
    $p = Start-Process -FilePath $Exe -ArgumentList 'run' -PassThru -WindowStyle Hidden -RedirectStandardOutput $out -RedirectStandardError $err
    if (-not $p.WaitForExit(4000)) { $p.Kill() }
    foreach ($f in @($out, $err)) {
        if (Test-Path -LiteralPath $f) { Get-Content -LiteralPath $f | ForEach-Object { Say "  $_" } }
    }
    Stop-Install "the service did not start; see the messages above"
}

function Install-FleetProgram([string]$What, [string]$JoinCode, [string]$Tag, [bool]$WantService) {
    Test-Tag $Tag
    Test-JoinCode $JoinCode
    $cfg = Get-Settings
    if (-not (Test-Admin)) {
        Stop-Install "this needs administrator rights. Close this window, open PowerShell as Administrator (right-click the Start button, then choose Terminal (Admin)), and paste the command again."
    }
    $arch = Get-Arch
    $base = Get-BaseUrl $Tag
    $script:FleetTmp = Join-Path ([IO.Path]::GetTempPath()) ('fleet-install-' + [Guid]::NewGuid().ToString('N'))
    New-Item -ItemType Directory -Path $script:FleetTmp | Out-Null
    try {
        if ($What -eq 'agent') { Install-Agent $cfg $base $arch $JoinCode $WantService } else { Install-Hub $cfg $base $arch $WantService }
    } finally {
        Remove-Item -LiteralPath $script:FleetTmp -Recurse -Force -ErrorAction SilentlyContinue
    }
}

function Install-Agent($cfg, [string]$Base, [string]$Arch, [string]$JoinCode, [bool]$WantService) {
    $exe = Join-Path $cfg.InstallDir 'fleet-agent.exe'
    $task = $script:FleetTaskName.agent
    $old = Get-InstalledVersion $exe
    $new = Get-Program $Base $Arch 'fleet-agent'
    $changed = $true
    if ($old -and $old -eq "fleet-agent $($new.Version)" -and (Test-SameFile $new.File $exe)) {
        Say "fleet-agent $($new.Version) is already installed."
        $changed = $false
    } else {
        if ($old) { Say "Updating $old to $($new.Version)" } else { Say "Installing fleet-agent $($new.Version)" }
        Stop-FleetTask $task $exe
        Copy-Program $new.File $exe
    }

    # the agent, and the commands you run later (token, leave), look here
    Set-PrivateFolder $cfg.AgentData $false
    Set-MachineEnv 'FLEET_AGENT_DATA' $cfg.AgentData

    $paired = 'no'
    $joinFailed = $false
    $wasPaired = Test-Path -LiteralPath (Join-Path $cfg.AgentData 'hub.json')
    if ($JoinCode) {
        Say ''
        Say 'Pairing with your hub...'
        # A rig that is already paired joins again too: that is how a rig the hub
        # forgot gets back in. The running agent notices the new pairing by itself.
        $r = Invoke-Program $exe @('join', $JoinCode)
        if ($r.Code -eq 0) {
            $paired = 'yes'
            $r.Text -split "`r?`n" | Where-Object { $_ -notmatch '^If the agent is not running yet' } | ForEach-Object { Say "  $_" }
            if ($wasPaired) {
                Say '  This rig was paired before. The new pairing replaces the old one. If the old hub still'
                Say '  lists this rig, remove it there.'
            }
        } elseif ($wasPaired) {
            $paired = 'already'
            $r.Text -split "`r?`n" | ForEach-Object { Write-Host "  $_" -ForegroundColor Red }
            Write-Host '  That code did not work, so this rig keeps the pairing it already had.' -ForegroundColor Red
        } else {
            $joinFailed = $true
            $r.Text -split "`r?`n" | ForEach-Object { Write-Host "  $_" -ForegroundColor Red }
        }
    }

    if ($WantService) {
        $wasRunning = ((Get-TaskState $task) -eq 'Running')
        Register-FleetTask $task $exe 'SYSTEM' 'Fleet Manager agent (mining rig)'
        if ($changed -and $old) {
            Say ''
            if (Test-Path -LiteralPath (Join-Path $cfg.AgentData 'plan.json')) {
                Say 'The agent was restarted. A miner it started stops with it; the agent starts it again from its saved plan within a minute. If it does not, start it from the dashboard.'
            } else {
                Say 'The agent was restarted. A miner it started stops with it, and this agent has no saved plan to start it again from: start it again from the dashboard.'
            }
        }
        if ($changed -or -not $wasRunning) { Start-FleetTask $task }
        Wait-FleetTask $task $exe
        Confirm-DataFolder (Join-Path $cfg.AgentData 'agent.token') 'the agent'
        Say ''
        Say 'The agent is running and starts again whenever this computer does.'
        Say 'Windows Defender often deletes miners it finds. If a miner disappears, exclude this folder in Windows Security (Virus & threat protection, Manage settings, Exclusions):'
        Say "  $(Join-Path $cfg.AgentData 'miners')"
    } else {
        Say ''
        Say "Installed. Start the agent with:  & `"$exe`" run"
        Say '(You chose -NoService, so nothing starts it for you.)'
    }

    Say ''
    if ($paired -eq 'yes') {
        Say 'Next: open the dashboard, check that the waiting rig shows the pairing code above, and press Accept.'
    } elseif ($joinFailed) {
        Write-Host "This rig is NOT paired yet. Fix the problem above, then run:  & `"$exe`" join <code>" -ForegroundColor Red
        Write-Host "(or run this installer again with a new code from the dashboard's Add a rig button)." -ForegroundColor Red
        throw 'the rig is not paired'
    } elseif ($paired -eq 'already') {
        Say 'If the hub has forgotten this rig, press Add a rig on the dashboard and run the new command here.'
    } elseif ($wasPaired) {
        Say 'This rig is paired with a hub already; use the dashboard as usual.'
    } else {
        Say "Next: on the dashboard press Add a rig and paste the command it shows, or run:  & `"$exe`" join <code>"
    }
}

function Install-Hub($cfg, [string]$Base, [string]$Arch, [bool]$WantService) {
    $exe = Join-Path $cfg.InstallDir 'fleet-hub.exe'
    $task = $script:FleetTaskName.hub
    $old = Get-InstalledVersion $exe
    $new = Get-Program $Base $Arch 'fleet-hub'
    $changed = $true
    if ($old -and $old -eq "fleet-hub $($new.Version)" -and (Test-SameFile $new.File $exe)) {
        Say "fleet-hub $($new.Version) is already installed."
        $changed = $false
    } else {
        if ($old) { Say "Updating $old to $($new.Version)" } else { Say "Installing fleet-hub $($new.Version)" }
        Stop-FleetTask $task $exe
        Copy-Program $new.File $exe
    }

    Set-PrivateFolder $cfg.HubData $true
    Set-MachineEnv 'FLEET_HUB_DATA' $cfg.HubData

    if ($WantService) {
        $wasRunning = ((Get-TaskState $task) -eq 'Running')
        Register-FleetTask $task $exe 'NT AUTHORITY\LOCAL SERVICE' 'Fleet Manager hub (dashboard)'
        Set-HubFirewall $exe
        if ($changed -or -not $wasRunning) { Start-FleetTask $task }
        Wait-FleetTask $task $exe
        Confirm-DataFolder (Join-Path $cfg.HubData 'hub.json') 'the hub'
    }

    $url = ''
    $r = Invoke-Program $exe @('url')
    if ($r.Code -eq 0) { $url = $r.Text }
    $code = ''
    $codeText = ''
    $haveData = Test-Path -LiteralPath (Join-Path $cfg.HubData 'hub.json')
    if ($haveData) {
        $r = Invoke-Program $exe @('setup-code')
        $codeText = $r.Text
        if ($r.Code -eq 0 -and $r.Text -match '(?m)^\s*Setup code:\s*(\S+)') { $code = $Matches[1] }
    }

    Say ''
    if ($WantService) {
        Say 'The hub is running and starts again whenever this computer does.'
    } else {
        Say "Installed. Start the hub with:  & `"$exe`" run   (you chose -NoService, so nothing starts it for you)"
    }
    Say ''
    if (-not $url) { $url = "https://<this computer>:$script:FleetHubPort" }
    Say "  1. Open   $url"
    Say '     Your browser warns once, because the hub made its own security certificate. That is expected:'
    Say '     choose Advanced, then Proceed (the wording differs a little between browsers).'
    if ($code) {
        Say "  2. Enter the setup code   $code   and choose a password."
    } elseif (-not $haveData) {
        Say '  2. The hub prints a setup code the first time it starts. Enter it and choose a password.'
    } elseif ($codeText -match 'already has a password') {
        Say "  2. Sign in with your password. (Forgot it? Run: & `"$exe`" reset-password)"
    } else {
        Say "  2. Get the setup code with:  & `"$exe`" setup-code   then enter it and choose a password."
        $first = ($codeText -split "`r?`n" | Select-Object -First 1)
        if ($first) { Say "     (The installer could not get it itself: $first)" }
    }
    Say '  3. Press Add a rig, and paste the command it shows on each rig.'
    if ($WantService -and (Test-PublicNetwork)) {
        Say ''
        Say 'Windows treats one of this computer''s networks as Public, and blocks other computers from reaching the hub there.'
        Say 'If your rigs cannot reach it, set your home network to Private in Settings, Network and Internet.'
    }
}

# ---- uninstall ----------------------------------------------------------------------

# Remove-OurFolder deletes a data folder, but only one that is plainly ours: a
# folder with the expected name that holds a file the program makes.
function Remove-OurFolder([string]$Dir, [string]$ExpectName, [string[]]$Markers) {
    if (-not (Test-Path -LiteralPath $Dir)) { return }
    if ((Split-Path -Leaf $Dir) -ne $ExpectName) {
        Write-Host "Not deleting $Dir`: it is not called $ExpectName. Delete it yourself if you are sure."
        return
    }
    $ours = $false
    foreach ($m in $Markers) { if (Test-Path -LiteralPath (Join-Path $Dir $m)) { $ours = $true } }
    if (-not $ours) {
        Write-Host "Not deleting $Dir`: it does not look like Fleet Manager's data. Delete it yourself if you are sure."
        return
    }
    Remove-Item -LiteralPath $Dir -Recurse -Force
    Say "Deleted $Dir"
}

function Uninstall-Fleet([string]$What, [bool]$DoPurge) {
    if ($What -ne 'agent' -and $What -ne 'hub') { Stop-Install 'uninstall what? Run: install.ps1 uninstall hub   or   install.ps1 uninstall agent' }
    $cfg = Get-Settings
    if (-not (Test-Admin)) { Stop-Install 'this needs administrator rights. Open PowerShell as Administrator and run it again.' }
    $exe = Join-Path $cfg.InstallDir "fleet-$What.exe"
    $task = $script:FleetTaskName[$What]
    Stop-FleetTask $task $exe
    Unregister-FleetTask $task
    if ($What -eq 'hub') { Remove-HubFirewall }
    if (Test-Path -LiteralPath $exe) { Remove-Program $exe }
    if ((Test-Path -LiteralPath $cfg.InstallDir) -and -not (Get-ChildItem -LiteralPath $cfg.InstallDir -Force)) {
        Remove-Item -LiteralPath $cfg.InstallDir -Force
    }
    Say "Removed the $What program and its startup task."
    if ($What -eq 'agent') {
        if ($DoPurge) {
            Remove-OurFolder $cfg.AgentData 'FleetAgent' @('agent.token', 'hub.json', 'miners')
            Remove-MachineEnv 'FLEET_AGENT_DATA'
        } else {
            Say "Kept your data in $($cfg.AgentData) (miners, logs, pairing, and the saved plan plan.json that a reinstalled agent starts mining again). Add -Purge to delete it."
        }
        Say "Also remove this rig on the hub's dashboard, so its key stops working there."
    } else {
        if ($DoPurge) {
            Remove-OurFolder $cfg.HubData 'FleetHub' @('hub.json')
            Remove-MachineEnv 'FLEET_HUB_DATA'
        } else {
            Say "Kept your data in $($cfg.HubData) (rigs, password, certificate). Add -Purge to delete it."
        }
    }
}

function Show-Usage {
    Say 'Fleet Manager installer (Windows)'
    Say ''
    Say '  install.ps1 hub                          set up the dashboard on this computer'
    Say '  install.ps1 agent [-Join CODE]           set up this computer as a mining rig'
    Say '  install.ps1 uninstall hub|agent [-Purge] remove it (-Purge also deletes its data)'
    Say '  install.ps1 help'
    Say ''
    Say 'Options for hub and agent:'
    Say '  -Join CODE     pair this rig with your hub (the dashboard''s Add a rig button makes the code)'
    Say '  -Version TAG   install that release (for example v0.2.0)'
    Say '  -NoService     install the program only; do not set up starting with Windows'
    Say ''
    Say 'Run it in PowerShell as Administrator. Running it again updates in place.'
}

# Invoke-Action does what was asked and throws if it cannot.
function Invoke-Action {
    [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
    $tag = $script:FleetStampedVersion
    if ($tag.StartsWith('@@')) { $tag = 'latest' }
    if ($Version) { $tag = $Version }
    $code = $Join
    if (-not $code -and $Action -eq 'agent') { $code = Get-Setting 'FLEET_JOIN_CODE' '' }
    if (($Action -in 'hub', 'agent') -and $Target) {
        if ($Target -like 'FM1.*') { Stop-Install "unexpected '$Target'. Did you mean:  agent -Join $Target" }
        Stop-Install "unexpected '$Target'. Run: install.ps1 help"
    }
    switch ($Action) {
        'hub' {
            if ($Join) { Stop-Install '-Join is for the agent (a rig), not the hub' }
            Install-FleetProgram 'hub' '' $tag (-not $NoService)
        }
        'agent' { Install-FleetProgram 'agent' $code $tag (-not $NoService) }
        'uninstall' { Uninstall-Fleet $Target ([bool]$Purge) }
        'version' {
            if ($script:FleetStampedVersion.StartsWith('@@')) { Say 'install.ps1 (not from a release)' } else { Say "install.ps1 $script:FleetStampedVersion" }
        }
        { $_ -in 'help', '--help', '/?' } { Show-Usage }
        default { Stop-Install "unknown command '$Action'. Run: install.ps1 help" }
    }
}

# Invoke-Main reports a failure in plain words. It never uses exit when run
# inside someone's own PowerShell window, which exit would close.
function Invoke-Main {
    try {
        Invoke-Action
    } catch {
        Write-Host "install.ps1: $($_.Exception.Message)" -ForegroundColor Red
        if ($PSCommandPath) { exit 1 }
        $global:LASTEXITCODE = 1
    }
}

# Everything above only defines things; this last line starts it, so a download
# that was cut short cannot run half a script. (Dot-sourcing, as the tests do,
# loads the functions without starting anything.)
if ($MyInvocation.InvocationName -ne '.') { Invoke-Main }
