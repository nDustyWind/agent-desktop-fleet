<#
.SYNOPSIS
  Smoke-test dist\adf-setup-windows-x64.exe: silent install, check, silent uninstall, check.

.DESCRIPTION
  Installs into a temporary folder for the current user, so it needs no administrator rights.
  The main run deselects the skill and template tasks (/MERGETASKS="!skill,!init"), which are ticked by
  default even in a silent install, so it never touches the agent skills or the desktop
  template. It changes the user's PATH while installed and puts it back on uninstall, and it
  fails if either does not work. If a check fails it still uninstalls, so the computer is left
  as it was found. Two more runs select the skill task with USERPROFILE, CLAUDE_CONFIG_DIR and
  ADF_HOME pointed at temporary folders (so no real agent folder or running daemon is touched) and
  check that uninstalling removes a skill the installer added but keeps one the user had. The
  release workflow runs it before publishing the installer.
#>
param(
    [string] $Installer = (Join-Path $PSScriptRoot '..\dist\adf-setup-windows-x64.exe'),
    [string] $Version                                   # when given, adf --version must report it
)

$ErrorActionPreference = 'Stop'
# The installer's AppId is fixed, so installing it here would replace a real install's entry in
# the Apps list and its uninstaller. Refuse rather than damage it.
$existing = 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Uninstall\{6D1B2C84-3F0A-4E6B-9C57-A1D8E4F7B203}_is1'
if ((Test-Path $existing) -and -not $env:ADF_INSTALL_TEST_ALLOW_EXISTING) {
    throw 'adf is installed here by the installer already; this test would replace it. Uninstall it first, or set ADF_INSTALL_TEST_ALLOW_EXISTING=1 to go ahead anyway.'
}
$Installer = Resolve-Path $Installer
$dir = Join-Path ([IO.Path]::GetTempPath()) ("adf-install-test-" + [Guid]::NewGuid())
$log = Join-Path ([IO.Path]::GetTempPath()) 'adf-install-test.log'

function Check([bool]$ok, [string]$what) {
    if (-not $ok) { throw "installer test failed: $what" }
    Write-Host "ok   $what"
}
$shortcut = Join-Path $env:APPDATA 'Microsoft\Windows\Start Menu\Programs\adf console.lnk'
function UserPath { [Environment]::GetEnvironmentVariable('Path', 'User') -split ';' | Where-Object { $_ } }

$pathBefore = [Environment]::GetEnvironmentVariable('Path', 'User')
# The uninstaller runs "adf daemon stop"; point adf at an empty state folder so that cannot stop
# a daemon the user is running.
$savedAdfHome = $env:ADF_HOME
$env:ADF_HOME = Join-Path ([IO.Path]::GetTempPath()) ("adf-install-test-state-" + [Guid]::NewGuid())
try {
try {
    $p = Start-Process $Installer -Wait -PassThru -ArgumentList "/VERYSILENT", "/SUPPRESSMSGBOXES", "/NORESTART", "/MERGETASKS=`"!skill,!init`"", "/DIR=`"$dir`"", "/LOG=`"$log`""
    Check ($p.ExitCode -eq 0) "installer exits 0 (got $($p.ExitCode))"
    Check (Test-Path (Join-Path $dir 'adf.exe')) 'adf.exe is installed'
    Check (Test-Path (Join-Path $dir 'smolvm\smolvm.exe')) 'smolvm.exe is installed beside its files'
    Check (Test-Path (Join-Path $dir 'smolvm\overlay-template.ext4')) 'smolvm templates are installed'
    Check (Test-Path $shortcut) 'the Start menu entry exists'
    Check ((UserPath) -contains $dir) 'adf is on the user PATH'
    Check ((UserPath) -contains (Join-Path $dir 'smolvm')) 'smolvm is on the user PATH'
    $reported = & (Join-Path $dir 'adf.exe') --version
    Check ($LASTEXITCODE -eq 0 -and $reported -match 'adf version') "adf --version works ($reported)"
    if ($Version) { Check ($reported -match [regex]::Escape($Version)) "adf --version reports $Version" }

    $unins = Get-ChildItem $dir -Filter 'unins*.exe' | Select-Object -First 1
    Check ($null -ne $unins) 'an uninstaller is installed'
    $p = Start-Process $unins.FullName -Wait -PassThru -ArgumentList "/VERYSILENT", "/SUPPRESSMSGBOXES", "/NORESTART"
    Check ($p.ExitCode -eq 0) "uninstaller exits 0 (got $($p.ExitCode))"
    # The uninstaller finishes its cleanup from a copy of itself, a moment after it returns.
    for ($i = 0; $i -lt 50 -and (Test-Path (Join-Path $dir 'adf.exe')); $i++) { Start-Sleep -Milliseconds 200 }
    Check (-not (Test-Path (Join-Path $dir 'adf.exe'))) 'adf.exe is removed'
    Check (-not (Test-Path (Join-Path $dir 'smolvm'))) 'smolvm is removed'
    Check (-not (Test-Path $shortcut)) 'the Start menu entry is removed'
    Check ((UserPath) -notcontains $dir) 'adf is off the user PATH'
    Check ((UserPath) -notcontains (Join-Path $dir 'smolvm')) 'smolvm is off the user PATH'
    Check (([Environment]::GetEnvironmentVariable('Path', 'User')) -eq $pathBefore) 'the user PATH is exactly as before'
} finally {
    # After a failed check the install may still be there: uninstall it so nothing is left behind.
    $left = if (Test-Path $dir) { Get-ChildItem $dir -Filter 'unins*.exe' -ErrorAction SilentlyContinue | Select-Object -First 1 }
    if ($left) {
        Start-Process $left.FullName -Wait -ArgumentList "/VERYSILENT", "/SUPPRESSMSGBOXES", "/NORESTART" | Out-Null
        Start-Sleep -Seconds 2
    }
    if (Test-Path $dir) { Remove-Item -Recurse -Force $dir -ErrorAction SilentlyContinue }
}

# The skill task: uninstalling must remove a skill the installer added and keep one the user
# already had. adf finds the skills folders from USERPROFILE and CLAUDE_CONFIG_DIR, so both point
# at temporary folders here and the real agent folders are never touched.
$flagKey = 'HKCU:\Software\adf-installer'
Check (-not (Test-Path $flagKey)) 'no installer skill flag is set before the skill scenarios'
$saved = @{ USERPROFILE = $env:USERPROFILE; CLAUDE_CONFIG_DIR = $env:CLAUDE_CONFIG_DIR }
$fakeHome = Join-Path ([IO.Path]::GetTempPath()) ("adf-install-test-home-" + [Guid]::NewGuid())
$skillFile = Join-Path $fakeHome 'claude\skills\adf-desktops\SKILL.md'

function RunSkillScenario([string] $name, [bool] $userHadSkill) {
    if (Test-Path $fakeHome) { Remove-Item -Recurse -Force $fakeHome }
    New-Item -ItemType Directory -Force (Split-Path $skillFile) | Out-Null
    if ($userHadSkill) { Set-Content -NoNewline -Value 'my own copy' -Path $skillFile }
    else { Remove-Item -Recurse -Force (Split-Path $skillFile) }
    $env:USERPROFILE = $fakeHome
    $env:CLAUDE_CONFIG_DIR = Join-Path $fakeHome 'claude'
    try {
        $p = Start-Process $Installer -Wait -PassThru -ArgumentList "/VERYSILENT", "/SUPPRESSMSGBOXES", "/NORESTART", "/MERGETASKS=`"skill,!init`"", "/DIR=`"$dir`"", "/LOG=`"$log`""
        Check ($p.ExitCode -eq 0) "$name`: installer exits 0 (got $($p.ExitCode))"
        Check (Test-Path $skillFile) "$name`: the skill is in place after install"
        $flag = (Get-ItemProperty $flagKey -ErrorAction SilentlyContinue).SkillInstalled
        if ($userHadSkill) { Check ($null -eq $flag) "$name`: the installer does not claim a skill the user had" }
        else { Check ($flag -eq 1) "$name`: the installer remembers it added the skill" }
        $unins = Get-ChildItem $dir -Filter 'unins*.exe' | Select-Object -First 1
        $p = Start-Process $unins.FullName -Wait -PassThru -ArgumentList "/VERYSILENT", "/SUPPRESSMSGBOXES", "/NORESTART"
        Check ($p.ExitCode -eq 0) "$name`: uninstaller exits 0 (got $($p.ExitCode))"
        for ($i = 0; $i -lt 50 -and (Test-Path (Join-Path $dir 'adf.exe')); $i++) { Start-Sleep -Milliseconds 200 }
        if ($userHadSkill) { Check (Test-Path $skillFile) "$name`: uninstalling keeps the user's own skill" }
        else { Check (-not (Test-Path $skillFile)) "$name`: uninstalling removes the skill the installer added" }
        Check (-not (Test-Path $flagKey)) "$name`: the skill flag is gone after uninstall"
    } finally {
        $env:USERPROFILE = $saved.USERPROFILE
        if ($null -eq $saved.CLAUDE_CONFIG_DIR) { Remove-Item env:CLAUDE_CONFIG_DIR -ErrorAction SilentlyContinue }
        else { $env:CLAUDE_CONFIG_DIR = $saved.CLAUDE_CONFIG_DIR }
        $left = if (Test-Path $dir) { Get-ChildItem $dir -Filter 'unins*.exe' -ErrorAction SilentlyContinue | Select-Object -First 1 }
        if ($left) {
            Start-Process $left.FullName -Wait -ArgumentList "/VERYSILENT", "/SUPPRESSMSGBOXES", "/NORESTART" | Out-Null
            Start-Sleep -Seconds 2
        }
        if (Test-Path $dir) { Remove-Item -Recurse -Force $dir -ErrorAction SilentlyContinue }
        Remove-Item -Recurse -Force $fakeHome -ErrorAction SilentlyContinue
        Remove-Item -Recurse -Force $flagKey -ErrorAction SilentlyContinue
    }
}
RunSkillScenario 'skill added by the installer' $false
RunSkillScenario 'skill the user already had' $true
Check (([Environment]::GetEnvironmentVariable('Path', 'User')) -eq $pathBefore) 'the user PATH is exactly as before the skill scenarios'
Write-Host 'installer test passed'
} finally {
    if ($null -eq $savedAdfHome) { Remove-Item env:ADF_HOME -ErrorAction SilentlyContinue } else { $env:ADF_HOME = $savedAdfHome }
}
