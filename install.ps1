# Install adf on Windows 10 or 11 (x64), and smolvm if it is missing.
#
#   irm https://raw.githubusercontent.com/nDustyWind/agent-desktop-fleet/main/install.ps1 | iex
#
# Options (environment variables):
#   ADF_VERSION      version to install, such as 0.2.0 (default: the latest release)
#   ADF_INSTALL_DIR  where to put adf (default: %LOCALAPPDATA%\Programs\adf)
#   ADF_SKIP_SMOLVM  set to 1 to skip installing smolvm
#   ADF_SMOLVM_VERSION  smolvm release to install, or "latest" (default: 1.35.4; 1.37.0-1.37.7
#                    cannot restart machines on Windows)
#   ADF_BASE_URL     download from this base URL instead of GitHub Releases (for testing)
#   ADF_REPO         GitHub repository to install from (default: nDustyWind/agent-desktop-fleet)
#   ADF_NO_MODIFY_PATH  set to 1 to leave your PATH alone
#
# No administrator rights are needed, except once to turn on the Windows Hypervisor
# Platform if it is off; the script says how.

$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue' # Invoke-WebRequest is many times faster without the bar

function Fail([string]$msg) { Write-Host "adf install: $msg" -ForegroundColor Red; exit 1 }

$repo = if ($env:ADF_REPO) { $env:ADF_REPO } else { 'nDustyWind/agent-desktop-fleet' }
$installDir = if ($env:ADF_INSTALL_DIR) { $env:ADF_INSTALL_DIR } else { Join-Path $env:LOCALAPPDATA 'Programs\adf' }

if ([Environment]::OSVersion.Version.Major -lt 10) { Fail 'adf needs Windows 10 or later' }
if ($env:PROCESSOR_ARCHITECTURE -ne 'AMD64' -and $env:PROCESSOR_ARCHITEW6432 -ne 'AMD64') {
    Fail "adf runs on x64 Windows only (smolvm supports Windows on x86_64); this is $env:PROCESSOR_ARCHITECTURE"
}
# Windows PowerShell 5.1 may default to TLS 1.0, which GitHub refuses.
[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

$headers = @{ 'User-Agent' = 'adf-installer' }

$version = $env:ADF_VERSION
if (-not $version) {
    # The release GitHub marks as latest: never a draft, a prerelease or a desktop image
    # release (image-vN), so each new adf release is picked up as soon as it is published.
    try {
        $latest = Invoke-RestMethod -Headers $headers "https://api.github.com/repos/$repo/releases/latest"
    } catch { Fail "could not look up the latest release of $repo`: $_" }
    if ($latest.tag_name -notmatch '^v\d+\.\d+\.\d+$') { Fail "the latest release of $repo is $($latest.tag_name), not an adf version" }
    $version = $latest.tag_name
}
$version = $version.TrimStart('v')

$base = if ($env:ADF_BASE_URL) { $env:ADF_BASE_URL } else { "https://github.com/$repo/releases/download/v$version" }
$archive = "adf_${version}_windows_amd64.zip"
$tmp = Join-Path ([IO.Path]::GetTempPath()) ("adf-install-" + [Guid]::NewGuid())
New-Item -ItemType Directory -Force $tmp | Out-Null
try {
    Write-Host "Downloading adf $version for Windows x64"
    try {
        Invoke-WebRequest -UseBasicParsing -Headers $headers "$base/$archive" -OutFile (Join-Path $tmp $archive)
        Invoke-WebRequest -UseBasicParsing -Headers $headers "$base/checksums.txt" -OutFile (Join-Path $tmp 'checksums.txt')
    } catch { Fail "download failed from $base : $_" }

    $line = Get-Content (Join-Path $tmp 'checksums.txt') | Where-Object { ($_ -split '\s+')[1].TrimStart('*') -eq $archive } | Select-Object -First 1
    if (-not $line) { Fail "no checksum published for $archive" }
    $expected = ($line -split '\s+')[0].ToLower()
    $actual = (Get-FileHash -Algorithm SHA256 (Join-Path $tmp $archive)).Hash.ToLower()
    if ($actual -ne $expected) { Fail "checksum mismatch for $archive" }

    Expand-Archive -Force (Join-Path $tmp $archive) $tmp
    New-Item -ItemType Directory -Force $installDir | Out-Null
    # A running daemon holds adf.exe open; stop it so the file can be replaced.
    $existing = Join-Path $installDir 'adf.exe'
    if (Test-Path $existing) { & $existing daemon stop 2>$null | Out-Null }
    Copy-Item -Force (Join-Path $tmp "adf_${version}_windows_amd64\adf.exe") $existing
    Write-Host "Installed adf to $existing"

    # smolvm runs each desktop in a microVM on the Windows Hypervisor Platform.
    $smolvmDir = Join-Path $installDir 'smolvm'
    $haveSmolvm = (Get-Command smolvm -ErrorAction SilentlyContinue) -or (Test-Path (Join-Path $smolvmDir 'smolvm.exe'))
    if ($env:ADF_SKIP_SMOLVM -ne '1' -and -not $haveSmolvm) {
        Write-Host ''
        Write-Host 'Installing smolvm, which runs each desktop in a microVM (https://github.com/smol-machines/smolvm)'
        $smolvmVersion = if ($env:ADF_SMOLVM_VERSION) { $env:ADF_SMOLVM_VERSION } else { '1.35.4' }
        $relPath = if ($smolvmVersion -eq 'latest') { 'latest' } else { "tags/v$($smolvmVersion.TrimStart('v'))" }
        try {
            $rel = Invoke-RestMethod -Headers $headers "https://api.github.com/repos/smol-machines/smolvm/releases/$relPath"
        } catch { Fail "could not look up smolvm release ${smolvmVersion}: $_" }
        $asset = $rel.assets | Where-Object { $_.name -match 'windows' -and $_.name -match 'x86_64' -and $_.name -match '\.zip$' } | Select-Object -First 1
        if (-not $asset) { Fail "smolvm $($rel.tag_name) has no Windows x86_64 zip; install it yourself, then run: adf doctor" }
        $zip = Join-Path $tmp $asset.name
        Invoke-WebRequest -UseBasicParsing -Headers $headers $asset.browser_download_url -OutFile $zip
        $unpack = Join-Path $tmp 'smolvm'
        Expand-Archive -Force $zip $unpack
        # Keep smolvm.exe together with the files it needs beside it (the ext4 templates).
        $exe = Get-ChildItem -Recurse -Filter 'smolvm.exe' $unpack | Select-Object -First 1
        if (-not $exe) { Fail "the smolvm archive $($asset.name) has no smolvm.exe" }
        New-Item -ItemType Directory -Force $smolvmDir | Out-Null
        Copy-Item -Force -Recurse (Join-Path $exe.DirectoryName '*') $smolvmDir
        Write-Host "Installed smolvm $($rel.tag_name) to $smolvmDir"
    }

    # Put adf (and smolvm) on the user's PATH for new terminals.
    $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
    $parts = @($userPath -split ';' | Where-Object { $_ })
    $added = $false
    foreach ($dir in @($installDir, $smolvmDir)) {
        if ((Test-Path $dir) -and ($parts -notcontains $dir)) { $parts += $dir; $added = $true }
    }
    if ($added -and $env:ADF_NO_MODIFY_PATH -ne '1') {
        [Environment]::SetEnvironmentVariable('Path', ($parts -join ';'), 'User')
        Write-Host "Added $installDir to your PATH; open a new terminal to use 'adf'."
    }
    $env:Path = "$installDir;$smolvmDir;$env:Path"
} finally {
    Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
}

Write-Host ''
& (Join-Path $installDir 'adf.exe') doctor
if ($LASTEXITCODE -ne 0) {
    Write-Host ''
    Write-Host 'Fix the problems above, then run: adf doctor' -ForegroundColor Yellow
    Write-Host 'If the Windows Hypervisor Platform is off, turn it on once in an administrator PowerShell:'
    Write-Host '  Enable-WindowsOptionalFeature -Online -FeatureName HypervisorPlatform' -ForegroundColor Cyan
    Write-Host 'and restart Windows.'
}
Write-Host ''
Write-Host 'Next steps:'
Write-Host '  adf init       get the desktop template ready (once, about a minute)'
Write-Host '  adf console    watch every desktop live'
Write-Host ''
Write-Host 'Give your coding agents the adf skill:'
Write-Host '  adf skill install'
Write-Host 'In Claude Code you can instead install the plugin (skill and MCP tools together):'
Write-Host "  /plugin install adf --marketplace $repo"
