<#
.SYNOPSIS
  Build the Windows installer, dist\adf-setup-windows-x64.exe.

.DESCRIPTION
  Stages a built adf.exe together with the smolvm it needs (downloaded at the pinned version
  and checked against its SHA-256), then compiles installer\adf.iss with Inno Setup.

  Run it on Windows with Inno Setup 6 installed (the release workflow does this on a Windows
  runner after scripts/build-release.sh has built adf.exe).

.EXAMPLE
  .\scripts\build-installer.ps1 -Version 0.3.0 -AdfExe .\bin\adf.exe
#>
param(
    [Parameter(Mandatory)] [string] $Version,   # for example 0.3.0, without the v
    [Parameter(Mandatory)] [string] $AdfExe,    # a windows/amd64 adf.exe built with the guest agent embedded
    [string] $OutDir = (Join-Path $PSScriptRoot '..\dist'),
    # Test builds can bundle a smolvm folder that is already unpacked instead of downloading it.
    [string] $SmolvmDir
)

$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'

# The smolvm that adf is tested with on Windows: 1.37.0 to 1.37.7 cannot restart machines there.
# Keep this in step with the ADF_SMOLVM_VERSION default in install.ps1.
$smolvmVersion = '1.35.4'
$smolvmSha256 = '7fd5880bfeb058e36b369d040aec37612dfff0d2a2ab4b8d410ab8c074661a47'
$smolvmUrl = "https://github.com/smol-machines/smolvm/releases/download/v$smolvmVersion/smolvm-$smolvmVersion-windows-x86_64.zip"

$root = Resolve-Path (Join-Path $PSScriptRoot '..')
$AdfExe = Resolve-Path $AdfExe
New-Item -ItemType Directory -Force $OutDir | Out-Null
$OutDir = Resolve-Path $OutDir

$iscc = (Get-Command iscc -ErrorAction SilentlyContinue).Source
if (-not $iscc) {
    foreach ($dir in @("${env:ProgramFiles(x86)}\Inno Setup 6", "$env:ProgramFiles\Inno Setup 6", "$env:LOCALAPPDATA\Programs\Inno Setup 6")) {
        if (Test-Path (Join-Path $dir 'ISCC.exe')) { $iscc = Join-Path $dir 'ISCC.exe'; break }
    }
}
if (-not $iscc) { throw 'Inno Setup 6 is not installed (winget install JRSoftware.InnoSetup, or choco install innosetup)' }

$stage = Join-Path ([IO.Path]::GetTempPath()) ("adf-installer-" + [Guid]::NewGuid())
New-Item -ItemType Directory -Force $stage | Out-Null
try {
    Copy-Item $AdfExe (Join-Path $stage 'adf.exe')
    Copy-Item (Join-Path $root 'LICENSE'), (Join-Path $root 'README.md') $stage

    $smolvmStage = Join-Path $stage 'smolvm'
    if ($SmolvmDir) {
        Copy-Item -Recurse (Resolve-Path $SmolvmDir) $smolvmStage
    } else {
        Write-Host "Downloading smolvm $smolvmVersion"
        $zip = Join-Path $stage 'smolvm.zip'
        Invoke-WebRequest -UseBasicParsing -Headers @{ 'User-Agent' = 'adf-installer-build' } $smolvmUrl -OutFile $zip
        $actual = (Get-FileHash -Algorithm SHA256 $zip).Hash.ToLower()
        if ($actual -ne $smolvmSha256) { throw "smolvm checksum mismatch: got $actual, want $smolvmSha256" }
        $unpack = Join-Path $stage 'smolvm-unpacked'
        Expand-Archive -Force $zip $unpack
        # smolvm.exe needs the files beside it (the ext4 templates), so keep its whole folder.
        $exe = Get-ChildItem -Recurse -Filter 'smolvm.exe' $unpack | Select-Object -First 1
        if (-not $exe) { throw 'the smolvm archive has no smolvm.exe' }
        New-Item -ItemType Directory $smolvmStage | Out-Null
        Copy-Item -Recurse -Force (Join-Path $exe.DirectoryName '*') $smolvmStage
        Remove-Item -Recurse -Force $zip, $unpack
    }
    if (-not (Test-Path (Join-Path $smolvmStage 'smolvm.exe'))) { throw "no smolvm.exe in $smolvmStage" }

    & $iscc "/DAppVersion=$Version" "/DStageDir=$stage" "/DOutDir=$OutDir" (Join-Path $root 'installer\adf.iss')
    if ($LASTEXITCODE -ne 0) { throw "iscc failed with exit code $LASTEXITCODE" }
} finally {
    Remove-Item -Recurse -Force $stage -ErrorAction SilentlyContinue
}

$out = Join-Path $OutDir 'adf-setup-windows-x64.exe'
if (-not (Test-Path $out)) { throw "iscc did not produce $out" }
$hash = (Get-FileHash -Algorithm SHA256 $out).Hash.ToLower()
Write-Host "$hash  adf-setup-windows-x64.exe"
