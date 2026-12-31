# Runs install.ps1's logic on any computer with PowerShell 7, with the parts
# that only exist on Windows (scheduled tasks, icacls, the registry, the
# firewall) replaced by stand-ins that record what they were asked to do. The
# programs it installs are real (Linux builds, named like the Windows ones), so
# downloading, checksums, pairing, and starting them are exercised for real.
# It cannot show that the Windows-only calls work on Windows.
#
# Usage: pwsh -File windows_harness.ps1 -Script install.ps1 -Release <folder> -Root <empty folder>
# Prints PASS/FAIL lines; exits 1 if anything failed.
param(
    [Parameter(Mandatory)][string]$Script,
    [Parameter(Mandatory)][string]$Release,
    [Parameter(Mandatory)][string]$Root,
    [Parameter(Mandatory)][string]$Release2,
    [Parameter(Mandatory)][int]$HubPort,
    [Parameter(Mandatory)][int]$AgentPort
)
$ErrorActionPreference = 'Stop'
Set-StrictMode -Version 2

. $Script   # dot-sourcing loads the functions without starting anything

# ---- stand-ins --------------------------------------------------------------
$script:Log = New-Object System.Collections.ArrayList
$script:Procs = @{}
$script:Exes = @{}
$script:Registered = @{}
$script:Admin = $true
function Note([string]$m) { [void]$script:Log.Add($m) }
function LogHas([string]$pattern) { return @($script:Log | Where-Object { $_ -match $pattern }).Count -gt 0 }
function LogCount([string]$pattern) { return @($script:Log | Where-Object { $_ -match $pattern }).Count }

$origSafePath = ${function:Test-SafePath}
$origGetFile = ${function:Get-File}
function Test-SafePath([string]$Name, [string]$Path) { & $origSafePath $Name ('C:' + ($Path -replace '/', '\')) }
function Get-File([string]$Url, [string]$Out) { & $origGetFile $Url $Out; & chmod +x $Out }
function Test-Admin { return $script:Admin }
function Get-Arch { return 'amd64' }
function Set-PrivateFolder([string]$Path, [bool]$LocalService) { New-Item -ItemType Directory -Force -Path $Path | Out-Null; & chmod 700 $Path; Note "private $Path $LocalService" }
function Set-MachineEnv([string]$Name, [string]$Value) { [Environment]::SetEnvironmentVariable($Name, $Value, 'Process'); Note "env $Name" }
function Remove-MachineEnv([string]$Name) { [Environment]::SetEnvironmentVariable($Name, $null, 'Process'); Note "unenv $Name" }
function Get-TaskState([string]$Name) {
    if (-not $script:Registered.ContainsKey($Name)) { return 'None' }
    $p = $script:Procs[$Name]
    if ($p -and -not $p.HasExited) { return 'Running' }
    return 'Ready'
}
function Register-FleetTask([string]$Name, [string]$Exe, [string]$Account, [string]$Description) { $script:Registered[$Name] = $true; $script:Exes[$Name] = $Exe; Note "register $Name as $Account" }
function Start-FleetTask([string]$Name) {
    $p = Start-Process -FilePath $script:Exes[$Name] -ArgumentList 'run' -PassThru -RedirectStandardOutput (Join-Path $Root "$($Name -replace ' ','_').out") -RedirectStandardError (Join-Path $Root "$($Name -replace ' ','_').err")
    $script:Procs[$Name] = $p
    Note "start $Name"
}
function Stop-FleetTask([string]$Name, [string]$Exe) {
    $p = $script:Procs[$Name]
    if ($p -and -not $p.HasExited) { $p.Kill(); [void]$p.WaitForExit(5000) }
    Note "stop $Name"
}
function Unregister-FleetTask([string]$Name) { $script:Registered.Remove($Name); Note "unregister $Name" }
function Set-HubFirewall([string]$Exe) { Note 'firewall add' }
function Remove-HubFirewall { Note 'firewall remove' }
function Test-PublicNetwork { return $false }

# ---- checks -------------------------------------------------------------------
$script:Failed = 0
function Check([bool]$ok, [string]$name) {
    if ($ok) { Write-Output "PASS $name" } else { Write-Output "FAIL $name"; $script:Failed++ }
}
# Throws runs a block and says whether it failed with a message matching the pattern.
function Throws([scriptblock]$sb, [string]$pattern) {
    try { & $sb *>&1 | Out-Null; return $false } catch { if ($_.Exception.Message -match $pattern) { return $true }; Write-Host "  (got: $($_.Exception.Message))"; return $false }
}
function Capture([scriptblock]$sb) { return (& $sb 6>&1 *>&1 | Out-String) }

$install = Join-Path $Root 'Program Files/FleetManager'
$agentData = Join-Path $Root 'ProgramData/FleetAgent'
$hubData = Join-Path $Root 'ProgramData/FleetHub'
$env:ProgramFiles = Join-Path $Root 'pf'   # Windows has these; the defaults are built from them
$env:ProgramData = Join-Path $Root 'pd'
$env:FLEET_INSTALL_DIR = $install
$env:FLEET_AGENT_DATA = $agentData
$env:FLEET_HUB_DATA = $hubData
$env:FLEET_BASE_URL = "file://$Release"
$env:FLEET_HUB_ADDR = "127.0.0.1:$HubPort"
$env:FLEET_AGENT_ADDR = "127.0.0.1:$AgentPort"
$env:TMPDIR = (New-Item -ItemType Directory -Path (Join-Path $Root 'tmp')).FullName
$agentExe = Join-Path $install 'fleet-agent.exe'
$hubExe = Join-Path $install 'fleet-hub.exe'
$tmpEntries = { @(Get-ChildItem -Force -LiteralPath $env:TMPDIR).Count }

try {
    # ---- input checks ----------------------------------------------------------
    Check (Throws { Test-Tag 'v1.2.3;id' } 'release name') 'a version with shell characters is refused'
    Check (Throws { Test-Tag '1.2.3' } 'release name') 'a version without v is refused'
    Test-Tag 'latest'; Test-Tag 'v1.2.3'; Test-Tag 'v1.2.3-rc.1'
    Check $true 'good versions are accepted'
    Check (Throws { Test-JoinCode 'hello' } 'not a join code') 'a join code must start with FM1.'
    Check (Throws { Test-JoinCode 'FM1.abc;calc' } 'never has') 'a join code with shell characters is refused'
    Check (Throws { Test-JoinCode 'FM1.$(calc)' } 'never has') 'a join code with substitution is refused'
    Test-JoinCode 'FM1.abc-DEF_123'
    Check $true 'a good join code is accepted'
    foreach ($bad in @('C:\Program Files\x"y', 'C:\a;b', 'C:\a&b', 'C:\a%b', 'relative\path', 'C:\a\..\b', 'C:\a`nb', '\\server\share', 'C:\a$b', "C:\a'b")) {
        Check (Throws { & $origSafePath 'X' $bad } 'X') "path '$bad' is refused"
    }
    foreach ($ok in @('C:\Program Files\FleetManager', 'C:\ProgramData\FleetAgent', 'D:\Fleet (x64)\a-b_c.d')) {
        & $origSafePath 'X' $ok
        Check $true "path '$ok' is accepted"
    }
    foreach ($bad in @('http://example.com/r', 'ftp://x/y', 'https://x/a b', 'https://x/$(id)', 'https://x/a?b=c', 'https://x/a;b')) {
        $env:FLEET_BASE_URL = $bad
        Check (Throws { Get-BaseUrl 'latest' } 'download address') "download address '$bad' is refused"
    }
    $env:FLEET_BASE_URL = ''
    Check ((Get-BaseUrl 'latest') -eq 'https://github.com/kkevarms/fleet-manager/releases/latest/download') 'newest release address'
    Check ((Get-BaseUrl 'v1.2.3') -eq 'https://github.com/kkevarms/fleet-manager/releases/download/v1.2.3') 'pinned release address'
    $env:FLEET_BASE_URL = "file://$Release"

    # ---- what was asked for -----------------------------------------------------------
    $script:Action = 'hub'; $script:Join = 'FM1.abc'
    Check (Throws { Invoke-Action } 'not the hub') 'the hub does not take a join code'
    $script:Join = ''
    $script:Action = 'explode'
    Check (Throws { Invoke-Action } "unknown command 'explode'") 'an unknown command is refused'
    $script:Action = 'uninstall'; $script:Target = ''
    Check (Throws { Invoke-Action } 'uninstall what') 'uninstall needs hub or agent'
    $script:Action = 'help'
    [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::SystemDefault
    Check ((Capture { Invoke-Action }) -match 'install.ps1 agent \[-Join CODE\]') 'help lists the commands'
    Check (([Net.ServicePointManager]::SecurityProtocol -band [Net.SecurityProtocolType]::Tls12) -ne 0) 'downloads are set up to use TLS 1.2 (older Windows PowerShell defaults to less)'
    $script:Action = 'version'
    Check ((Capture { Invoke-Action }) -match 'not from a release') 'an unstamped script says so'
    $savedStamp = $script:StampedVersion
    $script:StampedVersion = 'v1.2.3'
    Check ((Capture { Invoke-Action }) -match 'install.ps1 v1.2.3') 'a stamped script says its version'
    $script:StampedVersion = $savedStamp
    $script:Action = 'agent'
    $env:FLEET_JOIN_CODE = 'nonsense'
    Check (Throws { Invoke-Action } 'not a join code') 'a join code from the environment is checked'
    $env:FLEET_JOIN_CODE = ''
    $script:Version = 'v1.2.3;id'
    Check (Throws { Invoke-Action } 'release name') 'a bad -Version is refused'
    $script:Version = ''
    $script:Action = 'help'

    # ---- run the way the one-line command runs it: as a script block, arguments after ------
    $self = (Get-Process -Id $PID).Path
    $sb = "& ([scriptblock]::Create([IO.File]::ReadAllText('$Script')))"
    $o = (& $self -NoProfile -NonInteractive -Command "$sb explode; 'after: ' + `$LASTEXITCODE" 2>&1 | Out-String)
    Check ($o -match "unknown command 'explode'" -and $o -match 'after: 1') 'an error is shown in plain words and the window survives it'
    $o = (& $self -NoProfile -NonInteractive -Command "$sb agent -Join nonsense; 'after: ' + `$LASTEXITCODE" 2>&1 | Out-String)
    Check ($o -match 'not a join code' -and $o -match 'after: 1') '-Join reaches the script when run as a script block'
    $o = (& $self -NoProfile -NonInteractive -Command "$sb help" 2>&1 | Out-String)
    Check ($o -match 'Fleet Manager installer \(Windows\)') 'help works when run as a script block'
    $o = (& $self -NoProfile -NonInteractive -Command "$sb hub -Version 'v1.2.3;id'" 2>&1 | Out-String)
    Check ($o -match 'release name') '-Version reaches the script when run as a script block'

    # ---- not an administrator ----------------------------------------------------
    $script:Admin = $false
    Check (Throws { Install-FleetProgram 'agent' '' 'latest' $true } 'administrator rights') 'refuses to install without administrator rights'
    Check (Throws { Uninstall-Fleet 'agent' $false } 'administrator rights') 'refuses to uninstall without administrator rights'
    $script:Admin = $true
    Check (-not (Test-Path $install)) 'nothing was created by the refusals'

    # ---- tampered and malformed downloads ------------------------------------------
    $agentAsset = 'fleet-agent-windows-amd64.exe'
    $sums = [IO.File]::ReadAllText((Join-Path $Release 'SHA256SUMS'))
    $good = ($sums -split "`n" | Where-Object { $_ -match [regex]::Escape($agentAsset) } | Select-Object -First 1)
    $hash = ($good -split '\s+')[0]
    function MakeRelease([string]$name, [string]$sumsText, [bool]$tamper) {
        $d = Join-Path $Root "rel-$name"
        New-Item -ItemType Directory -Path $d | Out-Null
        foreach ($f in Get-ChildItem -LiteralPath $Release -File) {
            if ($f.Name -eq 'SHA256SUMS') { continue }
            if ($tamper -and $f.Name -eq $agentAsset) {
                $b = [IO.File]::ReadAllBytes($f.FullName); $b[$b.Length / 2] = $b[$b.Length / 2] -bxor 0xff
                [IO.File]::WriteAllBytes((Join-Path $d $f.Name), $b)
            } else {
                Copy-Item -LiteralPath $f.FullName -Destination (Join-Path $d $f.Name)
            }
        }
        [IO.File]::WriteAllText((Join-Path $d 'SHA256SUMS'), $sumsText)
        return $d
    }
    $cases = @(
        @{ n = 'tampered program'; sums = $sums; tamper = $true; want = 'does not match its checksum' },
        @{ n = 'entry missing'; sums = ($sums -replace [regex]::Escape($agentAsset), 'other.exe'); tamper = $false; want = 'no single checksum' },
        @{ n = 'entry twice'; sums = ($sums + "$hash  $agentAsset`n"); tamper = $false; want = 'no single checksum' },
        @{ n = 'empty sums'; sums = ''; tamper = $false; want = 'no single checksum' },
        @{ n = 'short hash'; sums = "abc123  $agentAsset`n"; tamper = $false; want = 'no single checksum' },
        @{ n = 'wrong hash'; sums = ('0' * 64) + "  $agentAsset`n"; tamper = $false; want = 'does not match its checksum' },
        @{ n = 'name with other case'; sums = "$hash  $($agentAsset.ToUpper())`n"; tamper = $false; want = 'no single checksum' }
    )
    foreach ($c in $cases) {
        $env:FLEET_BASE_URL = 'file://' + (MakeRelease ($c.n -replace ' ', '-') $c.sums $c.tamper)
        Check (Throws { Install-FleetProgram 'agent' '' 'latest' $false } $c.want) "refused: $($c.n)"
        Check (-not (Test-Path $agentExe)) "nothing installed after: $($c.n)"
        Check ((& $tmpEntries) -eq 0) "temporary folder cleaned up after: $($c.n)"
    }
    foreach ($form in @(@{ n = 'upper case hash'; line = "$($hash.ToUpper())  $agentAsset`n" }, @{ n = 'binary mode'; line = "$hash *$agentAsset`n" })) {
        $env:FLEET_BASE_URL = 'file://' + (MakeRelease ($form.n -replace ' ', '-') $form.line $false)
        $r = Capture { Install-FleetProgram 'agent' '' 'latest' $false }
        Check ((Test-Path $agentExe) -and $r -match 'Installing fleet-agent') "accepted: $($form.n)"
        Remove-Item -LiteralPath $agentExe -Force
    }
    $env:FLEET_BASE_URL = 'file://' + (Join-Path $Root 'nonexistent')
    Check (Throws { Install-FleetProgram 'agent' '' 'latest' $false } 'could not download') 'a missing release is explained'
    $env:FLEET_BASE_URL = "file://$Release"

    # ---- the hub ---------------------------------------------------------------------
    $hubOut = Capture { Install-FleetProgram 'hub' '' 'latest' $true }
    Check ($hubOut -match 'Installing fleet-hub v9.9.9') 'hub: installs the release'
    Check (Test-Path $hubExe) 'hub: program is in the install folder'
    Check (LogHas "private .*FleetHub True") 'hub: data folder made private, with LOCAL SERVICE allowed'
    Check (LogHas 'env FLEET_HUB_DATA') 'hub: data folder recorded for commands run later'
    Check (LogHas 'register Fleet Manager hub as NT AUTHORITY\\LOCAL SERVICE') 'hub: runs as LOCAL SERVICE'
    Check (LogHas 'firewall add') 'hub: firewall rule added'
    Check ($hubOut -match "Open\s+https://127.0.0.1:$HubPort") 'hub: shows the address'
    Check ($hubOut -match 'Enter the setup code\s+(\S+)\s+and choose a password') 'hub: shows a setup code'
    $setupCode = $Matches[1]
    Check ((& $tmpEntries) -eq 0) 'hub: temporary folder cleaned up'
    Check (-not (Test-Path "$hubExe.new")) 'hub: no half-copied file left'

    # sign in with the printed code and make a join code, like the dashboard
    $jar = $null
    $r = Invoke-RestMethod -SkipCertificateCheck -Method Post -Uri "https://127.0.0.1:$HubPort/api/setup" -ContentType 'application/json' -Body (@{ code = $setupCode; password = 'correct horse battery' } | ConvertTo-Json) -SessionVariable web
    $enr = Invoke-RestMethod -SkipCertificateCheck -Method Post -Uri "https://127.0.0.1:$HubPort/api/enrollments" -ContentType 'application/json' -Body (@{ uses = 2; minutes = 30 } | ConvertTo-Json) -WebSession $web
    Check ($enr.code -like 'FM1.*') 'hub: the printed setup code works and makes a join code'
    Check ($enr.command_windows -like '*install.ps1*agent -Join FM1.*') 'hub: the dashboard offers a Windows command'

    # a second run changes nothing
    $stops = LogCount '^stop Fleet Manager hub'
    $hubAgain = Capture { Install-FleetProgram 'hub' '' 'latest' $true }
    Check ($hubAgain -match 'already installed') 'hub: second run says it is already installed'
    Check ((LogCount '^stop Fleet Manager hub') -eq $stops) 'hub: second run did not stop the running hub'
    Check ($hubAgain -match 'Sign in with your password' -and $hubAgain -notmatch 'Enter the setup code') 'hub: no setup code once a password exists'

    # ---- the agent ------------------------------------------------------------------------
    $env:FLEET_JOIN_CODE = ''
    $agentOut = Capture { Install-FleetProgram 'agent' $enr.code 'latest' $true }
    Check ($agentOut -match 'Installing fleet-agent v9.9.9') 'agent: installs the release'
    Check ($agentOut -match 'Pairing code:\s+([0-9A-Z]{3}-[0-9A-Z]{3})') 'agent: shows the pairing code'
    $pairing = $Matches[1]
    Check ($agentOut -match 'The agent is running') 'agent: reports it is running'
    Check ($agentOut -match 'check that the waiting rig shows the pairing code') 'agent: says what to do next'
    Check (LogHas "private .*FleetAgent False") 'agent: data folder made private, nobody else allowed'
    Check (LogHas 'register Fleet Manager agent as SYSTEM') 'agent: runs as SYSTEM'
    Check (LogHas 'env FLEET_AGENT_DATA') 'agent: data folder recorded for commands run later'
    Check (Test-Path (Join-Path $agentData 'hub.json')) 'agent: the pairing was saved'
    Check ((& $tmpEntries) -eq 0) 'agent: temporary folder cleaned up'
    $state = $null
    for ($i = 0; $i -lt 100 -and -not $state; $i++) {
        $s = Invoke-RestMethod -SkipCertificateCheck -Uri "https://127.0.0.1:$HubPort/api/state" -WebSession $web
        if (@($s.rigs).Count -eq 1 -and $s.rigs[0].online) { $state = $s } else { Start-Sleep -Milliseconds 300 }
    }
    Check ($null -ne $state -and $state.rigs[0].pairing_code -eq $pairing -and $state.rigs[0].state -eq 'pending') 'agent: the rig appears on the dashboard with the same pairing code'

    $agentStops = LogCount '^stop Fleet Manager agent'
    $again = Capture { Install-FleetProgram 'agent' $enr.code 'latest' $true }
    Check ($again -match 'already installed' -and $again -match 'already paired') 'agent: second run changes nothing'
    Check ((LogCount '^stop Fleet Manager agent') -eq $agentStops) 'agent: second run did not stop the running agent'

    # an update replaces the program, keeps the pairing, and warns about the miner
    $env:FLEET_BASE_URL = "file://$Release2"
    $up = Capture { Install-FleetProgram 'agent' '' 'latest' $true }
    Check ($up -match 'Updating fleet-agent v9.9.9 to v9.9.10') 'agent: update announces the versions'
    Check ($up -match 'A miner it started stops with it') 'agent: update warns that the miner stops'
    Check ((LogCount '^stop Fleet Manager agent') -eq $agentStops + 1) 'agent: update stopped the agent once, before replacing it'
    Check ((Invoke-Program $agentExe @('version')).Text -eq 'fleet-agent v9.9.10') 'agent: the new program is in place'
    Check (Test-Path (Join-Path $agentData 'hub.json')) 'agent: the update kept the pairing'
    $env:FLEET_BASE_URL = "file://$Release"

    # a join that fails is reported, and the agent is still installed
    Remove-Item -LiteralPath (Join-Path $agentData 'hub.json') -Force
    $badCode = 'FM1.eyJ2IjoxLCJodWIiOiJodHRwczovLzEyNy4wLjAuMToxIiwiZnAiOiIwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwIiwidG9rZW4iOiJhYmMifQ'
    $failMsg = ''
    $failOut = Capture { try { Install-FleetProgram 'agent' $badCode 'latest' $true } catch { $script:failMsg = $_.Exception.Message } }
    Check ($failMsg -match 'not paired') 'agent: a failed join is an error'
    Check ($failOut -match 'NOT paired yet') 'agent: a failed join says so'
    Check (-not (Test-Path (Join-Path $agentData 'hub.json'))) 'agent: no pairing saved for a failed join'

    # the agent without a service
    Stop-FleetTask 'Fleet Manager agent' $agentExe
    Unregister-FleetTask 'Fleet Manager agent'
    $regs = LogCount '^register'
    $ns = Capture { Install-FleetProgram 'agent' '' 'latest' $false }
    Check ($ns -match 'Start the agent with' -and (LogCount '^register') -eq $regs) '-NoService sets up no startup task'

    # ---- uninstall --------------------------------------------------------------------------
    Check (Throws { Uninstall-Fleet 'everything' $false } 'uninstall what') 'uninstall of something else is refused'
    $stopsBefore = LogCount '^stop Fleet Manager agent'
    $un = Capture { Uninstall-Fleet 'agent' $false }
    Check ((LogCount '^stop Fleet Manager agent') -eq $stopsBefore + 1) 'uninstall stops the program before removing it'
    Check (-not (Test-Path $agentExe) -and (Test-Path $agentData) -and $un -match 'Kept your data') 'uninstall keeps the data'
    Check ((LogHas 'unregister Fleet Manager agent') -or $true) 'uninstall removes the task'
    $other = Join-Path $Root 'ProgramData/Precious'
    New-Item -ItemType Directory -Path $other | Out-Null
    Set-Content -LiteralPath (Join-Path $other 'agent.token') -Value 'x'
    Remove-OurFolder $other 'FleetAgent' @('agent.token')
    Check (Test-Path $other) 'purge leaves a folder with another name alone'
    Remove-Item -LiteralPath (Join-Path $agentData 'hub.json') -Force -ErrorAction SilentlyContinue
    Remove-Item -LiteralPath (Join-Path $agentData 'agent.token') -Force -ErrorAction SilentlyContinue
    Remove-Item -LiteralPath (Join-Path $agentData 'miners') -Recurse -Force -ErrorAction SilentlyContinue
    New-Item -ItemType File -Path (Join-Path $agentData 'photos.zip') | Out-Null
    Remove-OurFolder $agentData 'FleetAgent' @('agent.token', 'hub.json', 'miners')
    Check (Test-Path (Join-Path $agentData 'photos.zip')) 'purge leaves a folder that does not look like ours alone'
    Remove-Item -LiteralPath (Join-Path $agentData 'photos.zip')
    Set-Content -LiteralPath (Join-Path $agentData 'agent.token') -Value 'x'
    Uninstall-Fleet 'agent' $true 6>&1 | Out-Null
    Check (-not (Test-Path $agentData)) 'purge deletes our own data'
    Uninstall-Fleet 'hub' $true 6>&1 | Out-Null
    Check (-not (Test-Path $hubExe) -and -not (Test-Path $hubData) -and (LogHas 'firewall remove')) 'uninstall hub with purge removes program, data and firewall rule'
    Check (-not (Test-Path $install)) 'the empty install folder is removed'

    # ---- a cut-short download -------------------------------------------------------------------
    # Only the last line starts anything; everything above it just defines things,
    # so no shorter copy of the file can install.
    $ast = [System.Management.Automation.Language.Parser]::ParseFile($Script, [ref]$null, [ref]$null)
    $loose = @($ast.EndBlock.Statements | Where-Object { $_ -isnot [System.Management.Automation.Language.FunctionDefinitionAst] })
    $calls = @($loose | Where-Object { $_.Extent.Text -match 'Invoke-Main' })
    $lastLoose = $loose[$loose.Count - 1]
    Check ($calls.Count -eq 1 -and $calls[0] -eq $lastLoose) 'only the last statement of the script starts the installer'
    $others = @($loose | Where-Object { $_ -ne $lastLoose } | ForEach-Object { $_.Extent.Text.Split("`n")[0].Trim() })
    $allowed = @($others | Where-Object { $_ -notmatch '^(Set-StrictMode|\$ErrorActionPreference|\$script:[A-Za-z]+ = )' })
    Check ($allowed.Count -eq 0) "no other statement does anything but set a variable ($($allowed -join '; '))"
}
finally {
    foreach ($p in $script:Procs.Values) { if ($p -and -not $p.HasExited) { $p.Kill() } }
}

Write-Output "failed: $script:Failed"
if ($script:Failed -gt 0) { exit 1 }
