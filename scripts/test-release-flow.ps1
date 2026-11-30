<#
.SYNOPSIS
  Prove the release workflow end to end on this machine, without publishing anything.

.DESCRIPTION
  Executes the real `run:` steps of .github/workflows/release.yml (extracted with a YAML parser by
  scripts/test-release-flow/wfrun) against:
    - a fake `gh` (scripts/test-release-flow/fakegh) that implements only the `gh release`
      forms the workflow uses, over a directory acting as GitHub's release store, and fails on
      anything else;
    - a throwaway local bare repository as `origin`, so `git push origin main` never leaves
      this machine.
  Bash steps run in Git Bash, the Windows job runs in pwsh and builds and tests the real installer
  (scripts/build-installer.ps1, scripts/test-installer.ps1; needs Inno Setup 6).

  Replaced because they cannot run here: actions/checkout (a clone of the local origin),
  actions/setup-go (the Go on PATH), actions/upload-artifact and download-artifact (a folder),
  `choco install innosetup` (a check that Inno Setup is installed), and `zip` (a bsdtar-based shim,
  Git Bash has none). Nothing is pushed, tagged or released anywhere.

  Scenarios: a (normal tag), b (prerelease), cd (installer job rerun on a draft, then the Homebrew
  step with main moved under the push), e1 (installer test fails), e2 (checksum missing for the
  formula), dry (workflow_dispatch dry run), dispatch (dry_run=false from a branch is refused).

.EXAMPLE
  .\scripts\test-release-flow.ps1                 # every scenario
  .\scripts\test-release-flow.ps1 -Scenario dry   # one scenario
#>
param(
    [ValidateSet('all', 'a', 'b', 'cd', 'e1', 'e2', 'dry', 'dispatch')] [string[]] $Scenario = @('all'),
    [string] $Scratch = (Join-Path ([IO.Path]::GetTempPath()) ("adf-release-flow-" + [Guid]::NewGuid().ToString('N').Substring(0, 8))),
    [string] $PathBackupDir,
    [switch] $Keep
)

$ErrorActionPreference = 'Stop'
$repoRoot = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
$toolsSrc = Join-Path $PSScriptRoot 'test-release-flow'
$ghRepo = 'example-owner/adf-fake'
$script:failures = New-Object System.Collections.ArrayList
$script:checks = 0

function Say([string] $m) { Write-Host $m }
function Assert([bool] $ok, [string] $what) {
    $script:checks++
    if ($ok) { Write-Host "  PASS  $what" } else { Write-Host "  FAIL  $what" -ForegroundColor Red; [void]$script:failures.Add($what) }
}

# Run a native command; return its output lines and set $script:rc. Never throws on stderr.
function Native([string] $exe, [string[]] $argList, [string] $dir) {
    $old = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    $pushed = $false
    if ($dir) { Push-Location $dir; $pushed = $true }
    try { $out = & $exe @argList 2>&1 | ForEach-Object { "$_" }; $script:rc = $LASTEXITCODE }
    finally { if ($pushed) { Pop-Location }; $ErrorActionPreference = $old }
    return $out
}
function Invoke-Git([string[]] $argList, [string] $dir) {
    $out = Native 'git' $argList $dir
    if ($script:rc -ne 0) { throw "git $($argList -join ' ') failed ($script:rc): $($out -join "`n")" }
    return $out
}
function WriteLf([string] $path, [string] $text) {
    [IO.File]::WriteAllText($path, ($text -replace "`r`n", "`n"), (New-Object Text.UTF8Encoding($false)))
}

# ---- the user PATH: raw value and kind, backed up first and compared after every Windows run
function GetUserPath {
    $k = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment')
    try {
        [pscustomobject]@{
            Value = [string]$k.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
            Kind  = [string]$k.GetValueKind('Path')
        }
    } finally { $k.Close() }
}
$pathBefore = GetUserPath
if (-not $PathBackupDir) { $PathBackupDir = $Scratch }
New-Item -ItemType Directory -Force $PathBackupDir | Out-Null
$pathBackup = Join-Path $PathBackupDir ("user-path-" + (Get-Date -Format 'yyyyMMdd-HHmmss') + '.json')
WriteLf $pathBackup ($pathBefore | ConvertTo-Json)
Say "user PATH backed up to $pathBackup"
function AssertPathUnchanged([string] $when) {
    $now = GetUserPath
    Assert (($now.Value -ceq $pathBefore.Value) -and ($now.Kind -eq $pathBefore.Kind)) "user PATH byte-identical $when"
}

# ---- tools
$bin = Join-Path $Scratch 'bin'
$shim = Join-Path $Scratch 'shim'
New-Item -ItemType Directory -Force $bin, $shim | Out-Null
Say 'building the fake gh and the workflow runner'
[void](Native 'go' @('build', '-o', (Join-Path $shim 'gh.exe'), './fakegh') $toolsSrc); if ($script:rc -ne 0) { throw 'go build fakegh failed' }
[void](Native 'go' @('build', '-o', (Join-Path $bin 'wfrun.exe'), './wfrun') $toolsSrc); if ($script:rc -ne 0) { throw 'go build wfrun failed' }
Copy-Item (Join-Path $toolsSrc 'zip') (Join-Path $shim 'zip')
$wfrun = Join-Path $bin 'wfrun.exe'
$bash = @("$env:ProgramFiles\Git\bin\bash.exe", "${env:ProgramFiles(x86)}\Git\bin\bash.exe") | Where-Object { Test-Path $_ } | Select-Object -First 1
if (-not $bash) { throw 'Git Bash was not found' }
$inno = @("$env:LOCALAPPDATA\Programs\Inno Setup 6\ISCC.exe", "${env:ProgramFiles(x86)}\Inno Setup 6\ISCC.exe", "$env:ProgramFiles\Inno Setup 6\ISCC.exe") | Where-Object { Test-Path $_ } | Select-Object -First 1
if (-not $inno) { throw 'Inno Setup 6 is not installed' }
$innoCheck = Join-Path $Scratch 'verify-inno.ps1'
WriteLf $innoCheck "if (-not (Test-Path '$inno')) { throw 'Inno Setup 6 is not installed' }`nWrite-Host 'using the installed Inno Setup: $inno'`n"

# ---- a throwaway origin
function New-Origin([string] $name, [string] $tag, [string] $changelogVersion, [scriptblock] $tweak, [switch] $Hook) {
    $seed = Join-Path $Scratch "seed-$name"
    $origin = Join-Path $Scratch "origin-$name.git"
    New-Item -ItemType Directory -Force $seed | Out-Null
    # the working tree as it is now (tracked and untracked files, not ignored ones)
    foreach ($f in (Invoke-Git @('ls-files', '-co', '--exclude-standard') $repoRoot)) {
        $src = Join-Path $repoRoot $f
        if (-not (Test-Path $src -PathType Leaf)) { continue }
        $dst = Join-Path $seed $f
        New-Item -ItemType Directory -Force (Split-Path $dst) | Out-Null
        Copy-Item $src $dst
    }
    [void](Invoke-Git @('init', '-q', '-b', 'main') $seed)
    foreach ($kv in @(@('user.name', 'seed'), @('user.email', 'seed@example.invalid'), @('core.autocrlf', 'false'))) { [void](Invoke-Git @('config', $kv[0], $kv[1]) $seed) }
    [void](Invoke-Git @('add', '-A') $seed)
    [void](Invoke-Git @('commit', '-q', '-m', 'seed: working tree under test') $seed)
    if ($changelogVersion) {
        $cl = Join-Path $seed 'CHANGELOG.md'
        $text = [IO.File]::ReadAllText($cl) -replace "`r`n", "`n"
        $section = "## [$changelogVersion] - 2026-01-01`n`n### Added`n`n- Notes for the fake release $changelogVersion.`n`n"
        $m = [regex]::Match($text, '(?ms)^## \[Unreleased\].*?^(?=## \[)')
        if (-not $m.Success) { throw 'CHANGELOG.md has no [Unreleased] section followed by a release section' }
        WriteLf $cl ($text.Substring(0, $m.Index + $m.Length) + $section + $text.Substring($m.Index + $m.Length))
        [void](Invoke-Git @('commit', '-q', '-am', "docs: changelog for $changelogVersion") $seed)
    }
    if ($tweak) { & $tweak $seed; [void](Invoke-Git @('add', '-A') $seed); [void](Invoke-Git @('commit', '-q', '-m', 'test: tweak') $seed) }
    if ($tag) { [void](Invoke-Git @('tag', '-a', $tag, '-m', "adf $tag") $seed) }
    [void](Invoke-Git @('clone', '-q', '--bare', $seed, $origin) $Scratch)
    [void](Invoke-Git @('config', 'receive.denyNonFastForwards', 'true') $origin)
    if ($Hook) {
        # On the first push only, move main under the pusher, as a concurrent commit would.
        WriteLf (Join-Path $origin 'hooks\pre-receive') @'
#!/bin/sh
unset GIT_QUARANTINE_PATH GIT_OBJECT_DIRECTORY GIT_ALTERNATE_OBJECT_DIRECTORIES
[ -e hook-fired ] && exit 0
touch hook-fired
parent=$(git rev-parse refs/heads/main)
tree=$(git rev-parse "refs/heads/main^{tree}")
new=$(GIT_AUTHOR_NAME=other GIT_AUTHOR_EMAIL=other@example.invalid GIT_COMMITTER_NAME=other GIT_COMMITTER_EMAIL=other@example.invalid git commit-tree -p "$parent" -m "chore: concurrent commit on main" "$tree")
git update-ref refs/heads/main "$new"
exit 0
'@
    }
    return $origin
}

function Show-Origin([string] $origin, [string] $path) {
    $o = Native 'git' @('--git-dir', $origin, 'show', $path)
    if ($script:rc -ne 0) { return $null }
    return ($o -join "`n")
}
function RefOf([string] $origin, [string] $ref) { ((Invoke-Git @('--git-dir', $origin, 'rev-parse', $ref)) -join '').Trim() }

# ---- running the workflow
$script:runNo = 0
function Invoke-Workflow([string] $name, $env_, [string] $jobs, [string[]] $extra) {
    $script:runNo++
    # The installer test shares the installer's fixed AppId and the user PATH with any other
    # installer test on this machine: wait for one to finish rather than run alongside it.
    if (-not $jobs -or $jobs -match 'windows-installer') {
        for ($i = 0; $i -lt 60; $i++) {
            $busy = @(Get-CimInstance Win32_Process | Where-Object { $_.Name -like 'adf-setup-windows-x64*' -or ($_.CommandLine -like '*test-installer.ps1*') })
            if ($busy.Count -eq 0) { break }
            Say '  another installer test is running; waiting 10 s'
            Start-Sleep -Seconds 10
        }
        if ($busy.Count -gt 0) { throw 'another installer test kept running; not starting ours alongside it' }
    }
    $logs =Join-Path $Scratch 'logs'
    New-Item -ItemType Directory -Force $logs | Out-Null
    $wfFile = Join-Path $env_.Dir 'release.yml'
    # the workflow as it is at the commit the event runs on, like GitHub reads it
    $yml = Invoke-Git @('--git-dir', $env_.Origin, 'show', "$($env_.Sha):.github/workflows/release.yml")
    WriteLf $wfFile (($yml -join "`n") + "`n")
    $result = Join-Path $env_.Dir "result-$script:runNo.json"
    $a = @('-workflow', $wfFile, '-event', $env_.Event, '-ref-name', $env_.RefName, '-ref-type', $env_.RefType,
        '-sha', $env_.Sha, '-github-repo', $ghRepo, '-origin', $env_.Origin, '-work', (Join-Path $env_.Dir 'work'),
        '-store', $env_.Store, '-shim-dir', $shim, '-bash', $bash, '-result', $result,
        '-run-override', "choco install innosetup=>$innoCheck")
    if ($jobs) { $a += @('-jobs', $jobs) }
    $a += $extra
    $log = Join-Path $logs ("{0}-{1}.log" -f $name, $script:runNo)
    Say "  running workflow ($name run $script:runNo, jobs: $(if ($jobs) { $jobs } else { 'all' })); log: $log"
    $out = Native $wfrun $a
    Set-Content -Path $log -Value $out -Encoding UTF8
    if ($script:rc -ne 0) { Say ($out | Select-Object -Last 15 | Out-String); throw "wfrun failed with $script:rc (see $log)" }
    $r = Get-Content -Raw $result | ConvertFrom-Json
    $env_.Logs += $log
    return $r
}
function JobResult($r, [string] $job) { $r.jobs.$job.Result }
function StepOutcome($r, [string] $job, [string] $stepName) {
    $s = $r.jobs.$job.Steps | Where-Object { $_.name -eq $stepName } | Select-Object -First 1
    if ($s) { $s.outcome } else { 'absent' }
}
function LogText($env_) { ($env_.Logs | ForEach-Object { Get-Content -Raw $_ }) -join "`n" }

function New-Env([string] $name, [string] $origin, [string] $event, [string] $refName, [string] $refType, [string] $sha) {
    $dir = Join-Path $Scratch "run-$name"
    $store = Join-Path $dir 'store'
    New-Item -ItemType Directory -Force $store | Out-Null
    [pscustomobject]@{ Name = $name; Dir = $dir; Store = $store; Origin = $origin; Event = $event; RefName = $refName; RefType = $refType; Sha = $sha; Logs = @() }
}
function TagEnv([string] $name, [string] $origin, [string] $tag) {
    $sha = RefOf $origin "refs/tags/$tag^{commit}"
    New-Env $name $origin 'push' $tag 'tag' $sha
}

# ---- store inspection
function Release($env_, [string] $tag) {
    $f = Join-Path $env_.Store "releases\$tag\release.json"
    if (Test-Path $f) { Get-Content -Raw $f | ConvertFrom-Json } else { $null }
}
function Assets($env_, [string] $tag) {
    $d = Join-Path $env_.Store "releases\$tag\assets"
    if (Test-Path $d) { @(Get-ChildItem $d -File | ForEach-Object { $_.Name } | Sort-Object) } else { @() }
}
function Latest($env_) { $f = Join-Path $env_.Store 'latest.txt'; if (Test-Path $f) { (Get-Content -Raw $f).Trim() } else { '' } }
function GhCalls($env_) {
    $f = Join-Path $env_.Store 'gh-calls.log'
    if (Test-Path $f) { @(Get-Content $f | ForEach-Object { ($_ -split "`t", 2)[1] -replace "`t", ' ' }) } else { @() }
}
function Sha256Of([string] $f) { (Get-FileHash -Algorithm SHA256 $f).Hash.ToLower() }

function AssertChecksums($env_, [string] $tag, [string] $version) {
    $dir = Join-Path $env_.Store "releases\$tag\assets"
    $bytes = [IO.File]::ReadAllBytes((Join-Path $dir 'checksums.txt'))
    Assert (-not ($bytes -contains 13)) 'checksums.txt has LF line endings only'
    Assert ($bytes.Length -gt 0 -and $bytes[$bytes.Length - 1] -eq 10) 'checksums.txt ends with a newline'
    $lines = @([Text.Encoding]::UTF8.GetString($bytes).TrimEnd("`n") -split "`n")
    $listed = @{}
    $bad = @()
    foreach ($l in $lines) {
        if ($l -notmatch '^([0-9a-f]{64})  (\S+)$') { $bad += $l; continue }
        if ($listed.ContainsKey($Matches[2])) { $bad += "duplicate $($Matches[2])" }
        $listed[$Matches[2]] = $Matches[1]
    }
    Assert ($bad.Count -eq 0) "checksums.txt lines are all '<sha256>  <name>' without duplicates ($($bad -join '; '))"
    $others = @(Assets $env_ $tag | Where-Object { $_ -ne 'checksums.txt' })
    Assert ((($listed.Keys | Sort-Object) -join ',') -eq ($others -join ',')) 'checksums.txt lists every other asset, and nothing else'
    foreach ($n in $others) {
        Assert ($listed[$n] -eq (Sha256Of (Join-Path $dir $n))) "sha256 of $n matches a recomputed hash"
    }
    return $listed
}
function ExpectedAssets([string] $v) {
    @("adf_${v}_darwin_arm64.tar.gz", "adf_${v}_linux_amd64.tar.gz", "adf_${v}_linux_arm64.tar.gz", "adf_${v}_windows_amd64.zip", 'adf-setup-windows-x64.exe', 'checksums.txt') | Sort-Object
}
function AssertFormula($origin, [string] $version, $listed) {
    $f = Show-Origin $origin 'main:Formula/adf.rb'
    Assert ($null -ne $f -and $f -match "version `"$([regex]::Escape($version))`"") "formula on origin/main has version $version"
    foreach ($p in 'darwin_arm64', 'linux_amd64', 'linux_arm64') {
        $n = "adf_${version}_$p.tar.gz"
        Assert ($null -ne $f -and $f.Contains("releases/download/v$version/$n`"") -and $f.Contains("sha256 `"$($listed[$n])`"")) "formula has the url and the right sha256 for $n"
    }
    Assert ($null -ne $f -and $f -notmatch 'sha256 ""') 'formula has no empty sha256'
}
$allSteps = @('Check the tag and its changelog entry')

# ================================================================= scenarios
$want = $Scenario
if ($want -contains 'all') { $want = @('dispatch', 'a', 'b', 'cd', 'e1', 'e2', 'dry') }

foreach ($sc in $want) {
    Say ''
    Say "=== scenario $sc"
    switch ($sc) {
        'dispatch' {
            $origin = New-Origin $sc $null '9.9.5'
            $e = New-Env $sc $origin 'workflow_dispatch' 'main' 'branch' (RefOf $origin 'refs/heads/main')
            $r = Invoke-Workflow $sc $e 'release' @('-input', 'dry_run=false')
            Assert ((JobResult $r 'release') -eq 'failure') 'dry_run=false from a branch fails the release job'
            Assert ((StepOutcome $r 'release' 'Check the tag and its changelog entry') -eq 'failure') '... at the tag check'
            Assert ((GhCalls $e).Count -eq 0) '... before any gh call'
            Assert ((LogText $e) -match 'is not a version tag') '... with the tag error message'
        }
        'a' {
            $origin = New-Origin $sc 'v9.9.9' '9.9.9'
            $mainBefore = RefOf $origin 'refs/heads/main'
            $e = TagEnv $sc $origin 'v9.9.9'
            $r = Invoke-Workflow $sc $e $null @()
            foreach ($j in 'release', 'windows-installer', 'publish') { Assert ((JobResult $r $j) -eq 'success') "job $j succeeded" }
            $rel = Release $e 'v9.9.9'
            Assert ($rel -and -not $rel.draft -and -not $rel.prerelease) 'release is public and not a prerelease'
            Assert ((Latest $e) -eq 'v9.9.9') 'release is the latest'
            Assert ((Assets $e 'v9.9.9') -join ',' -eq ((ExpectedAssets '9.9.9') -join ',')) 'assets: all platforms + installer + checksums.txt'
            $listed = AssertChecksums $e 'v9.9.9' '9.9.9'
            Assert ($rel.notes -match 'Notes for the fake release 9\.9\.9' -and $rel.notes -notmatch '## \[') 'release notes are exactly the changelog section'
            Assert ($rel.title -eq 'adf v9.9.9') 'release title is "adf v9.9.9"'
            AssertFormula $origin '9.9.9' $listed
            Assert ((RefOf $origin 'refs/heads/main^') -eq $mainBefore) 'origin/main moved by exactly one commit (the formula)'
            Assert ((Show-Origin $origin 'main:Formula/adf.rb') -ne (Show-Origin $origin "$mainBefore`:Formula/adf.rb")) 'the formula changed'
            $calls = GhCalls $e
            $iCreate = [array]::FindIndex($calls, [Predicate[string]] { param($c) $c -like 'release create *' })
            $iEdit = [array]::FindIndex($calls, [Predicate[string]] { param($c) $c -like 'release edit *' })
            Assert ($iCreate -ge 0 -and $iEdit -gt $iCreate) 'gh calls: create happens before edit'
            Assert (($calls | Where-Object { $_ -like 'release create *' }) -match '--draft' ) 'the release was created as a draft'
            AssertPathUnchanged 'after scenario a'
        }
        'b' {
            $origin = New-Origin $sc 'v9.9.9-rc.1' '9.9.9-rc.1'
            $mainBefore = RefOf $origin 'refs/heads/main'
            $e = TagEnv $sc $origin 'v9.9.9-rc.1'
            $r = Invoke-Workflow $sc $e $null @()
            foreach ($j in 'release', 'windows-installer', 'publish') { Assert ((JobResult $r $j) -eq 'success') "job $j succeeded" }
            $rel = Release $e 'v9.9.9-rc.1'
            Assert ($rel -and -not $rel.draft -and $rel.prerelease) 'release is public and a prerelease'
            Assert ((Latest $e) -eq '') 'a prerelease is not the latest'
            Assert ((Assets $e 'v9.9.9-rc.1') -join ',' -eq ((ExpectedAssets '9.9.9-rc.1') -join ',')) 'assets complete'
            [void](AssertChecksums $e 'v9.9.9-rc.1' '9.9.9-rc.1')
            Assert ((RefOf $origin 'refs/heads/main') -eq $mainBefore) 'origin/main untouched: no formula commit'
            Assert ((LogText $e) -match 'prerelease: formula left alone') 'the Homebrew step said it left the formula alone'
            AssertPathUnchanged 'after scenario b'
        }
        'cd' {
            $origin = New-Origin $sc 'v9.9.10' '9.9.10' $null -Hook
            $mainBefore = RefOf $origin 'refs/heads/main'
            $e = TagEnv $sc $origin 'v9.9.10'
            $t = 'v9.9.10'
            $r = Invoke-Workflow $sc $e 'release' @()
            Assert ((JobResult $r 'release') -eq 'success') 'release job succeeded'
            Assert ((Release $e $t).draft -eq $true) 'a draft exists after the release job'
            $r = Invoke-Workflow $sc $e 'windows-installer' @()
            Assert ((JobResult $r 'windows-installer') -eq 'success') 'windows-installer job succeeded (first run)'
            AssertPathUnchanged 'after the first installer run'
            $h1 = Sha256Of (Join-Path $e.Store "releases\$t\assets\adf-setup-windows-x64.exe")
            $r = Invoke-Workflow $sc $e 'windows-installer' @()
            Assert ((JobResult $r 'windows-installer') -eq 'success') 'windows-installer job succeeded again on the same draft'
            AssertPathUnchanged 'after the second installer run'
            Assert ((Release $e $t).draft -eq $true) 'still a draft after the rerun'
            $listed = AssertChecksums $e $t '9.9.10'
            $h2 = Sha256Of (Join-Path $e.Store "releases\$t\assets\adf-setup-windows-x64.exe")
            Assert ($listed['adf-setup-windows-x64.exe'] -eq $h2) 'the installer line in checksums.txt is the re-uploaded installer'
            Assert (@((Assets $e $t) | Where-Object { $_ -eq 'adf-setup-windows-x64.exe' }).Count -eq 1) 'exactly one installer asset'
            Say "  (installer hash run 1 $($h1.Substring(0,12)), run 2 $($h2.Substring(0,12)))"
            $r = Invoke-Workflow $sc $e 'publish' @()
            Assert ((JobResult $r 'publish') -eq 'success') 'publish job succeeded despite main moving under the push'
            $txt = LogText $e
            Assert ($txt -match 'push failed \(attempt 1\)') 'the first formula push was rejected and retried'
            Assert ($txt -notmatch 'attempt 2\)') 'the second push succeeded'
            $head = RefOf $origin 'refs/heads/main'
            Assert ((RefOf $origin 'refs/heads/main^') -ne $mainBefore -and (RefOf $origin 'refs/heads/main~2') -eq $mainBefore) 'origin/main = seed + concurrent commit + formula commit'
            Assert (((Invoke-Git @('--git-dir', $origin, 'log', '-1', '--format=%s', 'main^')) -join '') -eq 'chore: concurrent commit on main') 'the concurrent commit is kept (rebased onto, not overwritten)'
            AssertFormula $origin '9.9.10' $listed
            Assert ((Release $e $t).draft -eq $false -and (Latest $e) -eq $t) 'release public and latest'
        }
        'e1' {
            $origin = New-Origin $sc 'v9.9.7' '9.9.7' { param($seed) WriteLf (Join-Path $seed 'scripts\test-installer.ps1') "throw 'injected failure: the installer test fails'`n" }
            $mainBefore = RefOf $origin 'refs/heads/main'
            $e = TagEnv $sc $origin 'v9.9.7'
            $r = Invoke-Workflow $sc $e $null @()
            Assert ((JobResult $r 'release') -eq 'success') 'release job succeeded'
            Assert ((JobResult $r 'windows-installer') -eq 'failure') 'windows-installer job failed'
            Assert ((StepOutcome $r 'windows-installer' 'Test the installer (install, check, uninstall, check)') -eq 'failure') '... in the installer test step'
            Assert ((StepOutcome $r 'windows-installer' 'Add the installer to the release') -eq 'skipped') '... and the upload step did not run'
            Assert ((JobResult $r 'publish') -eq 'skipped') 'publish never ran'
            Assert ((Release $e 'v9.9.7').draft -eq $true) 'the release stays a draft'
            Assert (@(GhCalls $e | Where-Object { $_ -like 'release edit *' }).Count -eq 0) 'no gh release edit call'
            Assert ((Latest $e) -eq '') 'nothing is latest'
            Assert (-not ((Assets $e 'v9.9.7') -contains 'adf-setup-windows-x64.exe')) 'no installer was attached'
            Assert ((RefOf $origin 'refs/heads/main') -eq $mainBefore) 'origin/main untouched'
            AssertPathUnchanged 'after scenario e1'
        }
        'e2' {
            $origin = New-Origin $sc 'v9.9.6' '9.9.6'
            $mainBefore = RefOf $origin 'refs/heads/main'
            $e = TagEnv $sc $origin 'v9.9.6'
            $t = 'v9.9.6'
            $r = Invoke-Workflow $sc $e 'release,windows-installer' @()
            Assert ((JobResult $r 'release') -eq 'success' -and (JobResult $r 'windows-installer') -eq 'success') 'release and windows-installer succeeded'
            AssertPathUnchanged 'after scenario e2 installer run'
            # lose one archive's checksum from the published checksums.txt
            $f = Join-Path $e.Store "releases\$t\assets\checksums.txt"
            $kept = @(Get-Content $f | Where-Object { $_ -notmatch 'linux_arm64' })
            Assert ($kept.Count -eq 4) 'tampered: the linux_arm64 line was removed from the published checksums.txt'
            WriteLf $f (($kept -join "`n") + "`n")
            $r = Invoke-Workflow $sc $e 'publish' @()
            Assert ((StepOutcome $r 'publish' 'Publish the release') -eq 'success') 'the release step ran (the release is public by design at this point)'
            Assert ((StepOutcome $r 'publish' 'Update the Homebrew formula') -eq 'failure' -and (JobResult $r 'publish') -eq 'failure') 'the Homebrew step failed'
            Assert ((LogText $e) -match 'render-formula: no checksum for adf_9\.9\.6_linux_arm64\.tar\.gz') 'with the missing-checksum message'
            Assert ((RefOf $origin 'refs/heads/main') -eq $mainBefore) 'no formula was pushed: origin/main untouched'
            Assert ((Show-Origin $origin 'main:Formula/adf.rb') -eq (Show-Origin $origin "$mainBefore`:Formula/adf.rb")) 'Formula/adf.rb on origin is unchanged'
        }
        'dry' {
            $origin = New-Origin $sc $null '9.9.5'
            $mainBefore = RefOf $origin 'refs/heads/main'
            $e = New-Env $sc $origin 'workflow_dispatch' 'main' 'branch' $mainBefore
            $r = Invoke-Workflow $sc $e $null @()   # dry_run left at its default
            Assert ((JobResult $r 'release') -eq 'success') 'release job succeeded'
            Assert ((JobResult $r 'windows-installer') -eq 'success') 'windows-installer job succeeded'
            Assert ((JobResult $r 'publish') -eq 'skipped') 'publish was skipped'
            Assert ((StepOutcome $r 'release' 'Publish release') -eq 'skipped') 'the Publish release step was skipped'
            Assert ((StepOutcome $r 'windows-installer' 'Add the installer to the release') -eq 'skipped') 'the Add the installer step was skipped'
            $calls = GhCalls $e
            Assert (@($calls | Where-Object { $_ -match '^release (create|edit|upload)' }).Count -eq 0) 'no release create/edit/upload call reached the shim'
            Assert ($calls.Count -eq 0) 'no gh call of any kind was made'
            Assert (-not (Test-Path (Join-Path $e.Store 'releases'))) 'the release store is empty'
            $art = Join-Path $e.Store 'artifacts'
            $dist = Join-Path $art 'dry-run-dist'
            $v = '0.0.0-dryrun'
            $got = @(Get-ChildItem $dist -File | ForEach-Object { $_.Name } | Sort-Object)
            $exp = @("adf_${v}_darwin_arm64.tar.gz", "adf_${v}_linux_amd64.tar.gz", "adf_${v}_linux_arm64.tar.gz", "adf_${v}_windows_amd64.zip", 'checksums.txt') | Sort-Object
            Assert (($got -join ',') -eq ($exp -join ',')) 'artifact dry-run-dist holds the four archives and checksums.txt'
            $bad = @()
            foreach ($l in (Get-Content (Join-Path $dist 'checksums.txt'))) {
                if ($l -match '^([0-9a-f]{64})  (\S+)$') { if ((Sha256Of (Join-Path $dist $Matches[2])) -ne $Matches[1]) { $bad += $Matches[2] } } else { $bad += $l }
            }
            Assert ($bad.Count -eq 0) 'dry-run checksums.txt matches the archives'
            Assert (Test-Path (Join-Path $art 'dry-run-installer\adf-setup-windows-x64.exe')) 'artifact dry-run-installer holds the installer'
            Assert ((RefOf $origin 'refs/heads/main') -eq $mainBefore) 'origin/main untouched'
            AssertPathUnchanged 'after the dry run'
        }
    }
}

Say ''
AssertPathUnchanged 'at the end'
Say ''
Say "$($script:checks) checks, $($script:failures.Count) failed"
if (-not $Keep) {
    Remove-Item -Recurse -Force $Scratch -ErrorAction SilentlyContinue
} else { Say "kept: $Scratch" }
if ($script:failures.Count -gt 0) { $script:failures | ForEach-Object { Write-Host "FAILED: $_" -ForegroundColor Red }; exit 1 }
exit 0
