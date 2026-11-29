; Inno Setup script for the adf Windows installer. Built by scripts/build-installer.ps1, which
; stages adf.exe and the smolvm it needs in StageDir and passes the version:
;
;   iscc /DAppVersion=0.3.0 /DStageDir=C:\stage /DOutDir=C:\out installer\adf.iss
;
; The installer is per-user (no administrator rights, nothing outside the user's profile). It
; puts adf and smolvm in %LOCALAPPDATA%\Programs\adf, adds both to the user's PATH, and offers to
; install the adf skill and prepare the desktop template. Both are ticked by default, in a
; silent install too. Silent installs:
;
;   adf-setup-windows-x64.exe /VERYSILENT /SUPPRESSMSGBOXES                              everything
;   adf-setup-windows-x64.exe /VERYSILENT /SUPPRESSMSGBOXES /MERGETASKS="!skill,!init"   programs only

#ifndef AppVersion
  #define AppVersion "0.0.0"
#endif
#ifndef StageDir
  #define StageDir "stage"
#endif
#ifndef OutDir
  #define OutDir "..\dist"
#endif

[Setup]
; Fixed for good: it is how a newer installer finds and replaces an older install.
AppId={{6D1B2C84-3F0A-4E6B-9C57-A1D8E4F7B203}
AppName=adf
AppVersion={#AppVersion}
AppVerName=adf {#AppVersion}
AppPublisher=adf
AppPublisherURL=https://github.com/nDustyWind/agent-desktop-fleet
AppSupportURL=https://github.com/nDustyWind/agent-desktop-fleet/issues
DefaultDirName={localappdata}\Programs\adf
DisableProgramGroupPage=yes
DisableDirPage=auto
PrivilegesRequired=lowest
ArchitecturesAllowed=x64compatible
ArchitecturesInstallIn64BitMode=x64compatible
MinVersion=10.0
LicenseFile={#StageDir}\LICENSE
OutputDir={#OutDir}
OutputBaseFilename=adf-setup-windows-x64
Compression=lzma2/max
SolidCompression=yes
WizardStyle=modern
ChangesEnvironment=yes
UninstallDisplayName=adf {#AppVersion}
UninstallDisplayIcon={app}\adf.exe
; A running daemon has adf.exe open; PrepareToInstall stops it politely instead of letting
; Windows kill it (which would stop the desktops without saving them).
CloseApplications=no
RestartApplications=no
SetupLogging=yes

[Languages]
Name: "english"; MessagesFile: "compiler:Default.isl"

[Tasks]
Name: "skill"; Description: "Add the adf skill to the coding agents I have (Claude Code, Copilot, Codex, Cursor and others adf finds)"; GroupDescription: "Get ready to use adf:"
Name: "init"; Description: "Prepare the desktop template now (a few minutes, one-time download)"; GroupDescription: "Get ready to use adf:"

[Files]
Source: "{#StageDir}\adf.exe"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#StageDir}\LICENSE"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#StageDir}\README.md"; DestDir: "{app}"; Flags: ignoreversion
; smolvm runs each desktop in a microVM. It is bundled at the version adf is tested with, and
; stays in its own folder with the files it needs beside it.
Source: "{#StageDir}\smolvm\*"; DestDir: "{app}\smolvm"; Flags: ignoreversion recursesubdirs createallsubdirs

[Icons]
Name: "{autoprograms}\adf console"; Filename: "{app}\adf.exe"; Parameters: "console"; Comment: "Watch every adf desktop live"; Flags: runminimized

[Run]
; The skill task is not here: InstallSkill (in [Code]) checks whether the user already had the
; skill before it installs it, and only then remembers that the installer added it.
Filename: "{app}\adf.exe"; Parameters: "init"; StatusMsg: "Preparing the desktop template (about a minute)..."; Flags: runhidden; Tasks: init
Filename: "{cmd}"; Parameters: "/k """"{app}\adf.exe"" doctor"""; Description: "Check that this computer can run desktops (adf doctor)"; Flags: postinstall nowait skipifsilent
Filename: "{app}\adf.exe"; Parameters: "console"; Description: "Open the adf console"; Flags: postinstall nowait skipifsilent unchecked runminimized

[UninstallRun]
Filename: "{app}\adf.exe"; Parameters: "daemon stop"; Flags: runhidden; RunOnceId: "StopDaemon"
; "skill uninstall" is run by CurUninstallStepChanged, only when the installer added the skill.
; (A Check here would be evaluated at install time, before the flag exists.)

[UninstallDelete]
Type: filesandordirs; Name: "{app}\smolvm"

[Code]
const
  EnvKey = 'Environment';

// PathContains reports whether dir is one of the entries of the user's PATH.
function PathContains(Dir: string): Boolean;
var
  Paths: string;
begin
  if not RegQueryStringValue(HKEY_CURRENT_USER, EnvKey, 'Path', Paths) then
    Paths := '';
  Result := Pos(';' + Lowercase(Dir) + ';', ';' + Lowercase(Paths) + ';') > 0;
end;

procedure AddToPath(Dir: string);
var
  Paths: string;
begin
  if PathContains(Dir) then
    exit;
  if not RegQueryStringValue(HKEY_CURRENT_USER, EnvKey, 'Path', Paths) then
    Paths := '';
  if (Paths <> '') and (Paths[Length(Paths)] <> ';') then
    Paths := Paths + ';';
  RegWriteExpandStringValue(HKEY_CURRENT_USER, EnvKey, 'Path', Paths + Dir);
end;

procedure RemoveFromPath(Dir: string);
var
  Paths, Needle: string;
  P: Integer;
begin
  if not RegQueryStringValue(HKEY_CURRENT_USER, EnvKey, 'Path', Paths) then
    exit;
  // Search with a semicolon on both ends so only whole entries match.
  Paths := ';' + Paths + ';';
  Needle := ';' + Dir + ';';
  P := Pos(Lowercase(Needle), Lowercase(Paths));
  while P > 0 do
  begin
    Delete(Paths, P, Length(Needle) - 1);
    P := Pos(Lowercase(Needle), Lowercase(Paths));
  end;
  if (Length(Paths) > 0) and (Paths[1] = ';') then
    Delete(Paths, 1, 1);
  if (Length(Paths) > 0) and (Paths[Length(Paths)] = ';') then
    Delete(Paths, Length(Paths), 1);
  RegWriteExpandStringValue(HKEY_CURRENT_USER, EnvKey, 'Path', Paths);
end;

const
  FlagKey = 'Software\adf-installer';

function SkillAddedByInstaller: Boolean;
var
  Value: Cardinal;
begin
  Result := RegQueryDWordValue(HKEY_CURRENT_USER, FlagKey, 'SkillInstalled', Value) and (Value = 1);
  Log('skill flag set by the installer: ' + IntToStr(Ord(Result)));
end;

// InstallSkill runs "adf skill install" and remembers that the installer added the skill, so
// uninstalling removes only what it added. If the user already had the skill, it is theirs: the
// flag stays unset. "adf skill status" exits 0 when the skill is installed and 1 when it is
// not; any other result (it could not run) counts as "theirs", the safe side. A flag left by
// an earlier install of ours is kept, so an upgrade does not forget it.
procedure InstallSkill;
var
  Exe: string;
  Code: Integer;
  Already, Ran: Boolean;
begin
  Exe := ExpandConstant('{app}\adf.exe');
  Ran := Exec(Exe, 'skill status', '', SW_HIDE, ewWaitUntilTerminated, Code);
  Already := not (Ran and (Code = 1));
  Log('adf skill status: ran=' + IntToStr(Ord(Ran)) + ' exit=' + IntToStr(Code) + ' already installed=' + IntToStr(Ord(Already)));
  if Exec(Exe, 'skill install', '', SW_HIDE, ewWaitUntilTerminated, Code) and (Code = 0) then
  begin
    if (not Already) or SkillAddedByInstaller then
      RegWriteDWordValue(HKEY_CURRENT_USER, FlagKey, 'SkillInstalled', 1);
  end
  else
    Log('adf skill install failed, exit ' + IntToStr(Code));
end;

function PrepareToInstall(var NeedsRestart: Boolean): String;
var
  Exe: string;
  Code: Integer;
begin
  // An older adf may have a daemon running from the folder being replaced.
  Exe := ExpandConstant('{app}\adf.exe');
  if FileExists(Exe) then
    Exec(Exe, 'daemon stop', '', SW_HIDE, ewWaitUntilTerminated, Code);
  Result := '';
end;

procedure CurStepChanged(CurStep: TSetupStep);
begin
  if CurStep = ssPostInstall then
  begin
    AddToPath(ExpandConstant('{app}'));
    AddToPath(ExpandConstant('{app}\smolvm'));
    if WizardIsTaskSelected('skill') then
      InstallSkill;
  end;
end;

procedure CurUninstallStepChanged(CurUninstallStep: TUninstallStep);
var
  Code: Integer;
begin
  if CurUninstallStep = usUninstall then
  begin
    if SkillAddedByInstaller then
      Exec(ExpandConstant('{app}\adf.exe'), 'skill uninstall', '', SW_HIDE, ewWaitUntilTerminated, Code);
  end;
  if CurUninstallStep = usPostUninstall then
  begin
    RemoveFromPath(ExpandConstant('{app}'));
    RemoveFromPath(ExpandConstant('{app}\smolvm'));
    RegDeleteKeyIncludingSubkeys(HKEY_CURRENT_USER, FlagKey);
  end;
end;
