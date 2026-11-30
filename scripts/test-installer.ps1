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
    [string] $Version,                                  # when given, adf --version must report it
    # The user PATH is saved here (user-path-<timestamp>.json) before any scenario changes it.
    [string] $BackupDir = ([IO.Path]::GetTempPath())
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

# Raw access to HKCU\Environment\Path: the stored string (unexpanded %VARS% kept), its registry
# type, and whether it exists at all. Anything less would hide the bugs the PATH scenarios test.
function GetRawPath {
    $k = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment')
    try {
        $v = $k.GetValue('Path', $null, [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
        if ($null -eq $v) { return @{ Exists = $false; Value = $null; Kind = $null } }
        return @{ Exists = $true; Value = [string]$v; Kind = $k.GetValueKind('Path').ToString() }
    } finally { $k.Close() }
}
function SetRawPath($state) {
    $k = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment', $true)
    try {
        if ($state.Exists) { $k.SetValue('Path', $state.Value, [Microsoft.Win32.RegistryValueKind]$state.Kind) }
        elseif ($null -ne $k.GetValue('Path', $null)) { $k.DeleteValue('Path') }
    } finally { $k.Close() }
    BroadcastEnvChange
}
function BroadcastEnvChange {
    if (-not ('AdfTest.Native' -as [type])) {
        Add-Type -Namespace AdfTest -Name Native -MemberDefinition '[System.Runtime.InteropServices.DllImport("user32.dll", SetLastError=true, CharSet=System.Runtime.InteropServices.CharSet.Auto)] public static extern System.IntPtr SendMessageTimeout(System.IntPtr hWnd, uint Msg, System.UIntPtr wParam, string lParam, uint flags, uint timeout, out System.UIntPtr result);'
    }
    $r = [UIntPtr]::Zero
    [void][AdfTest.Native]::SendMessageTimeout([IntPtr]0xffff, 0x1A, [UIntPtr]::Zero, 'Environment', 2, 5000, [ref]$r)
}
function SamePath($a, $b) { $a.Exists -eq $b.Exists -and $a.Kind -ceq $b.Kind -and $a.Value -ceq $b.Value }
function Show($s) { if ($s.Exists) { "[$($s.Kind)] '$($s.Value)'" } else { '(absent)' } }
$rawBefore = GetRawPath
New-Item -ItemType Directory -Force $BackupDir | Out-Null
$backupFile = Join-Path $BackupDir ("user-path-" + (Get-Date -Format 'yyyyMMdd-HHmmss-fff') + '.json')
@{ exists = $rawBefore.Exists; kind = $rawBefore.Kind; value = $rawBefore.Value
   utf8base64 = if ($rawBefore.Exists) { [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes($rawBefore.Value)) } else { $null }
 } | ConvertTo-Json | Set-Content -Encoding utf8 $backupFile
Write-Host "user PATH saved to $backupFile"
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
    Check (SamePath (GetRawPath) $rawBefore) 'the user PATH is exactly as before (value and type)'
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
Check (SamePath (GetRawPath) $rawBefore) 'the user PATH is exactly as before the skill scenarios'

# PATH scenarios. Each one sets the user PATH to a known raw state, installs and uninstalls with
# the skill and template tasks off, and compares the raw PATH (string and type) afterwards. The
# saved original is restored in a finally, whatever happens.
function Install([string] $to, [string] $tasks = '!skill,!init') {
    $p = Start-Process $Installer -Wait -PassThru -ArgumentList "/VERYSILENT", "/SUPPRESSMSGBOXES", "/NORESTART", "/MERGETASKS=`"$tasks`"", "/DIR=`"$to`"", "/LOG=`"$log`""
    if ($p.ExitCode -ne 0) { throw "installer test failed: installer exits 0 into $to (got $($p.ExitCode))" }
}
function Uninstall([string] $from) {
    $unins = Get-ChildItem $from -Filter 'unins*.exe' | Select-Object -First 1
    if (-not $unins) { throw "installer test failed: no uninstaller in $from" }
    $p = Start-Process $unins.FullName -Wait -PassThru -ArgumentList "/VERYSILENT", "/SUPPRESSMSGBOXES", "/NORESTART"
    if ($p.ExitCode -ne 0) { throw "installer test failed: uninstaller exits 0 (got $($p.ExitCode))" }
    for ($i = 0; $i -lt 100 -and (Test-Path (Join-Path $from 'adf.exe')); $i++) { Start-Sleep -Milliseconds 200 }
}
function Entries { (GetRawPath).Value -split ';' }
# An upgrade into a different directory must keep the skill state: a skill the installer added
# stays in place and stays remembered (the old uninstaller must not take it away or forget it),
# even when the new install has the skill task off; the final uninstall then removes it.
function RunSkillUpgradeScenario {
    $name = 'upgrade into a different directory keeps the skill'
    $dir1 = Join-Path ([IO.Path]::GetTempPath()) ("adf-install-test-a-" + [Guid]::NewGuid())
    $dir2 = Join-Path ([IO.Path]::GetTempPath()) ("adf-install-test-b-" + [Guid]::NewGuid())
    $fake = Join-Path ([IO.Path]::GetTempPath()) ("adf-install-test-home-" + [Guid]::NewGuid())
    New-Item -ItemType Directory -Force $fake | Out-Null
    $savedProfile = $env:USERPROFILE; $savedClaude = $env:CLAUDE_CONFIG_DIR
    $env:USERPROFILE = $fake; $env:CLAUDE_CONFIG_DIR = Join-Path $fake 'claude'
    $skill = Join-Path $fake 'claude\skills\adf-desktops\SKILL.md'
    try {
        New-Item -ItemType Directory -Force (Join-Path $fake 'claude\skills') | Out-Null   # adf adds skills to agents whose folder exists
        Install $dir1 'skill,!init'
        Check ((Test-Path $skill) -and (Get-ItemProperty $flagKey).SkillInstalled -eq 1) "$name`: the first install added and remembered the skill"
        Install $dir2 '!skill,!init'
        Check (-not (Test-Path (Join-Path $dir1 'adf.exe'))) "$name`: the old directory is retired"
        Check (Test-Path $skill) "$name`: the skill is still in place after the upgrade"
        Check ((Get-ItemProperty $flagKey -ErrorAction SilentlyContinue).SkillInstalled -eq 1) "$name`: the skill is still remembered as the installer's"
        Uninstall $dir2
        Check (-not (Test-Path $skill)) "$name`: uninstalling then removes the skill"
        Check (-not (Test-Path $flagKey)) "$name`: the installer record is gone after uninstall"
    } finally {
        foreach ($d in $dir1, $dir2) {
            $left = if (Test-Path $d) { Get-ChildItem $d -Filter 'unins*.exe' -ErrorAction SilentlyContinue | Select-Object -First 1 }
            if ($left) { Start-Process $left.FullName -Wait -ArgumentList "/VERYSILENT", "/SUPPRESSMSGBOXES", "/NORESTART" | Out-Null; Start-Sleep -Seconds 2 }
            if (Test-Path $d) { Remove-Item -Recurse -Force $d -ErrorAction SilentlyContinue }
        }
        Remove-Item -Recurse -Force $fake -ErrorAction SilentlyContinue
        Remove-Item -Recurse -Force $flagKey -ErrorAction SilentlyContinue
        $env:USERPROFILE = $savedProfile
        if ($null -eq $savedClaude) { Remove-Item env:CLAUDE_CONFIG_DIR -ErrorAction SilentlyContinue } else { $env:CLAUDE_CONFIG_DIR = $savedClaude }
        SetRawPath $rawBefore
    }
}
function RunPathScenario([string] $name, $start, [string] $mode, $expect = $null) {
    $dir1 = Join-Path ([IO.Path]::GetTempPath()) ("adf-install-test-a-" + [Guid]::NewGuid())
    $dir2 = Join-Path ([IO.Path]::GetTempPath()) ("adf-install-test-b-" + [Guid]::NewGuid())
    # {d} in a PATH value stands for the install directory.
    if ($start.Exists) { $start = @{ Exists = $true; Kind = $start.Kind; Value = $start.Value.Replace('{d}', $dir1) } }
    if ($null -eq $expect) { $expect = $start }
    elseif ($expect.Exists) { $expect = @{ Exists = $true; Kind = $expect.Kind; Value = $expect.Value.Replace('{d}', $dir1) } }
    $fake = Join-Path ([IO.Path]::GetTempPath()) ("adf-install-test-home-" + [Guid]::NewGuid())
    New-Item -ItemType Directory -Force $fake | Out-Null
    $savedProfile = $env:USERPROFILE; $savedClaude = $env:CLAUDE_CONFIG_DIR
    $env:USERPROFILE = $fake; $env:CLAUDE_CONFIG_DIR = Join-Path $fake 'claude'
    try {
        SetRawPath $(if ($mode -eq 'legacy') { @{ Exists = $true; Kind = $start.Kind; Value = 'C:\Windows' } } else { $start })
        Check (SamePath (GetRawPath) $(if ($mode -eq 'legacy') { @{ Exists = $true; Kind = $start.Kind; Value = 'C:\Windows' } } else { $start })) "$name`: starting PATH is $(Show $start)"
        Install $dir1
        if ($mode -eq 'legacy') {
            # What an installer from before the PATH record leaves: the entries in the middle of
            # PATH and no PathSuffix/PathWasAbsent/InstallDir values.
            SetRawPath $start
            foreach ($n in 'PathSuffix', 'PathWasAbsent', 'InstallDir') { Remove-ItemProperty $flagKey -Name $n -ErrorAction SilentlyContinue }
        }
        $after = GetRawPath
        Check ((Entries) -contains $dir1 -and (Entries) -contains (Join-Path $dir1 'smolvm')) "$name`: both entries are on PATH after install"
        Check ($after.Kind -ceq $(if ($start.Exists) { $start.Kind } else { 'ExpandString' })) "$name`: the PATH type is kept by install ($($after.Kind))"
        $live = $dir1
        switch ($mode) {
            'twice' {
                Install $dir1
                Check (@(Entries | Where-Object { $_ -eq $dir1 }).Count -eq 1 -and @(Entries | Where-Object { $_ -eq (Join-Path $dir1 'smolvm') }).Count -eq 1) "$name`: a second install does not duplicate the entries"
            }
            'otherdir' {
                Install $dir2
                $live = $dir2
                Check ((Entries) -notcontains $dir1 -and (Entries) -notcontains (Join-Path $dir1 'smolvm')) "$name`: the old directory's PATH entries are gone"
                Check ((Entries) -contains $dir2 -and (Entries) -contains (Join-Path $dir2 'smolvm')) "$name`: the new directory's PATH entries are there"
                Check (-not (Test-Path (Join-Path $dir1 'adf.exe')) -and -not (Test-Path (Join-Path $dir1 'smolvm'))) "$name`: the old directory's program files are removed"
                Check (Test-Path (Join-Path $dir2 'adf.exe')) "$name`: the new directory has the program files"
            }
        }
        Uninstall $live
        Check (SamePath (GetRawPath) $expect) "$name`: after uninstall the PATH is exactly $(Show $expect), got $(Show (GetRawPath))"
        Check (-not (Test-Path $flagKey)) "$name`: the installer record is gone after uninstall"
    } finally {
        foreach ($d in $dir1, $dir2) {
            $left = if (Test-Path $d) { Get-ChildItem $d -Filter 'unins*.exe' -ErrorAction SilentlyContinue | Select-Object -First 1 }
            if ($left) { Start-Process $left.FullName -Wait -ArgumentList "/VERYSILENT", "/SUPPRESSMSGBOXES", "/NORESTART" | Out-Null; Start-Sleep -Seconds 2 }
            if (Test-Path $d) { Remove-Item -Recurse -Force $d -ErrorAction SilentlyContinue }
        }
        Remove-Item -Recurse -Force $fake -ErrorAction SilentlyContinue
        Remove-Item -Recurse -Force $flagKey -ErrorAction SilentlyContinue
        $env:USERPROFILE = $savedProfile
        if ($null -eq $savedClaude) { Remove-Item env:CLAUDE_CONFIG_DIR -ErrorAction SilentlyContinue } else { $env:CLAUDE_CONFIG_DIR = $savedClaude }
        SetRawPath $rawBefore
    }
}
try {
    RunPathScenario 'PATH ending in a semicolon' @{ Exists = $true; Kind = 'ExpandString'; Value = 'C:\Windows;C:\Windows\System32;' } 'once'
    RunPathScenario 'PATH stored as REG_SZ' @{ Exists = $true; Kind = 'String'; Value = 'C:\Windows;C:\Windows\System32' } 'once'
    RunPathScenario 'PATH with an unexpanded variable' @{ Exists = $true; Kind = 'ExpandString'; Value = '%USERPROFILE%\bin;C:\Windows;;C:\Tools' } 'once'
    RunPathScenario 'PATH absent' @{ Exists = $false } 'once'
    RunPathScenario 'PATH empty' @{ Exists = $true; Kind = 'String'; Value = '' } 'once'
    RunPathScenario 'upgrade into a different directory' @{ Exists = $true; Kind = 'ExpandString'; Value = '%USERPROFILE%\bin;C:\Windows;' } 'otherdir'
    RunPathScenario 'install twice into the same directory' @{ Exists = $true; Kind = 'ExpandString'; Value = 'C:\Windows;%SystemRoot%' } 'twice'
    RunPathScenario 'both entries already on PATH' @{ Exists = $true; Kind = 'ExpandString'; Value = 'C:\Windows;{d};{d}\smolvm;C:\Tools' } 'once'
    RunPathScenario 'only the directory already on PATH' @{ Exists = $true; Kind = 'ExpandString'; Value = 'C:\Windows;{d};C:\Tools' } 'once'
    RunPathScenario 'only smolvm already on PATH' @{ Exists = $true; Kind = 'String'; Value = 'C:\Windows;{d}\smolvm;C:\Tools;' } 'once'
    RunPathScenario 'both entries already on PATH, installed twice' @{ Exists = $true; Kind = 'ExpandString'; Value = '{d};{d}\smolvm' } 'twice'
    # An install by an older installer left no record: uninstalling removes the entries by name.
    RunPathScenario 'install without a record (older installer)' @{ Exists = $true; Kind = 'ExpandString'; Value = 'C:\Windows;{d};{d}\smolvm;C:\Tools' } 'legacy' @{ Exists = $true; Kind = 'ExpandString'; Value = 'C:\Windows;C:\Tools' }
    RunSkillUpgradeScenario
} finally {
    SetRawPath $rawBefore
}
Check (SamePath (GetRawPath) $rawBefore) "the user PATH is byte for byte as it was at the start ($backupFile)"
Write-Host 'installer test passed'
} finally {
    # Whatever happened above, the user's PATH goes back exactly as it was (a no-op normally).
    if (-not (SamePath (GetRawPath) $rawBefore)) { SetRawPath $rawBefore }
    if ($null -eq $savedAdfHome) { Remove-Item env:ADF_HOME -ErrorAction SilentlyContinue } else { $env:ADF_HOME = $savedAdfHome }
}
