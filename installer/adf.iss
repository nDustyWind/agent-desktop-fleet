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
  FlagKey = 'Software\adf-installer';
  REG_SZ_TYPE = 1;
  REG_EXPAND_SZ_TYPE = 2;

function RegOpenKeyExW(hKey: Integer; lpSubKey: String; ulOptions, samDesired: Cardinal; var phkResult: Integer): Longint;
  external 'RegOpenKeyExW@advapi32.dll stdcall';
function RegQueryValueExW(hKey: Integer; lpValueName: String; lpReserved: Cardinal; var lpType: Cardinal; lpData: Cardinal; lpcbData: Cardinal): Longint;
  external 'RegQueryValueExW@advapi32.dll stdcall';
function RegCloseKey(hKey: Integer): Longint;
  external 'RegCloseKey@advapi32.dll stdcall';

// GetPathRaw reads the user's PATH as stored (unexpanded %VARS% kept) together with its registry
// type. It returns False when the value does not exist.
function GetPathRaw(var Value: string; var ValueType: Cardinal): Boolean;
var
  Key: Integer;
begin
  Result := RegQueryStringValue(HKEY_CURRENT_USER, EnvKey, 'Path', Value);
  ValueType := REG_EXPAND_SZ_TYPE;
  if Result then
    if RegOpenKeyExW(HKEY_CURRENT_USER, EnvKey, 0, $20019, Key) = 0 then
    begin
      if RegQueryValueExW(Key, 'Path', 0, ValueType, 0, 0) <> 0 then
        ValueType := REG_EXPAND_SZ_TYPE;
      RegCloseKey(Key);
    end;
end;

procedure SetPathRaw(Value: string; ValueType: Cardinal);
begin
  if ValueType = REG_SZ_TYPE then
    RegWriteStringValue(HKEY_CURRENT_USER, EnvKey, 'Path', Value)
  else
    RegWriteExpandStringValue(HKEY_CURRENT_USER, EnvKey, 'Path', Value);
end;

// PathHasEntry reports whether dir is one of the entries of Paths (whole entries, any case).
function PathHasEntry(Paths, Dir: string): Boolean;
begin
  Result := Pos(';' + Lowercase(Dir) + ';', ';' + Lowercase(Paths) + ';') > 0;
end;

function EndsWithExact(S, Tail: string): Boolean;
begin
  Result := (Tail <> '') and (Length(S) >= Length(Tail)) and
    (CompareStr(Copy(S, Length(S) - Length(Tail) + 1, Length(Tail)), Tail) = 0);
end;

// AddInstallerPath appends App and App\smolvm to the user's PATH, only the ones that are not
// there yet, and records the exact text it appended (PathSuffix) so that uninstalling can take
// out exactly that and leave every other byte, the separators and the value type alone. If the
// PATH did not exist, PathWasAbsent remembers it, so uninstalling deletes it again.
procedure AddInstallerPath(App: string);
var
  Cur, Work, Added, OldSuffix, Dir: string;
  ValueType, OldAbsent, NewAbsent: Cardinal;
  Exists, Chained: Boolean;
  I: Integer;
begin
  Exists := GetPathRaw(Cur, ValueType);
  if not Exists then
  begin
    Cur := '';
    ValueType := REG_EXPAND_SZ_TYPE;
  end;
  OldSuffix := '';
  RegQueryStringValue(HKEY_CURRENT_USER, FlagKey, 'PathSuffix', OldSuffix);
  OldAbsent := 0;
  RegQueryDWordValue(HKEY_CURRENT_USER, FlagKey, 'PathWasAbsent', OldAbsent);
  Work := Cur;
  Added := '';
  for I := 0 to 1 do
  begin
    if I = 0 then Dir := App else Dir := App + '\smolvm';
    if not PathHasEntry(Work, Dir) then
    begin
      if (Work <> '') and (Work[Length(Work)] <> ';') then
        Dir := ';' + Dir;
      Work := Work + Dir;
      Added := Added + Dir;
    end;
  end;
  if Added <> '' then
  begin
    SetPathRaw(Work, ValueType);
    // An earlier install of ours still at the end of PATH: its record carries over.
    Chained := EndsWithExact(Cur, OldSuffix);
    if Chained then
    begin
      Added := OldSuffix + Added;
      NewAbsent := OldAbsent;
    end
    else if Exists then
      NewAbsent := 0
    else
      NewAbsent := 1;
    RegWriteStringValue(HKEY_CURRENT_USER, FlagKey, 'PathSuffix', Added);
    RegWriteDWordValue(HKEY_CURRENT_USER, FlagKey, 'PathWasAbsent', NewAbsent);
    Log('PATH: appended ' + Added);
  end;
  RegWriteStringValue(HKEY_CURRENT_USER, FlagKey, 'InstallDir', App);
end;

// RemoveEntry deletes every whole entry equal to Dir (any case) from Paths together with one
// neighbouring semicolon, and touches nothing else. It reports whether it removed anything.
function RemoveEntry(var Paths: string; Dir: string): Boolean;
var
  Padded: string;
  P: Integer;
begin
  Result := False;
  Padded := ';' + Paths + ';';
  P := Pos(Lowercase(';' + Dir + ';'), Lowercase(Padded));
  while P > 0 do
  begin
    Delete(Padded, P, Length(Dir) + 1);
    Result := True;
    P := Pos(Lowercase(';' + Dir + ';'), Lowercase(Padded));
  end;
  if Result then
  begin
    if Length(Padded) >= 2 then
      Paths := Copy(Padded, 2, Length(Padded) - 2)
    else
      Paths := '';
  end;
end;

// RemoveInstallerPath undoes AddInstallerPath for App. When PATH still ends with the exact text
// the installer appended, that text is cut off. Otherwise (the user edited PATH since, or an
// older installer wrote it) only the entries App and App\smolvm are removed. A PATH that did
// not exist before the install is deleted again when nothing else is left in it.
procedure RemoveInstallerPath(App: string);
var
  Cur, Suffix, RecDir: string;
  ValueType, WasAbsent: Cardinal;
  Changed: Boolean;
begin
  if not GetPathRaw(Cur, ValueType) then
    exit;
  Suffix := '';
  RecDir := '';
  WasAbsent := 0;
  RegQueryStringValue(HKEY_CURRENT_USER, FlagKey, 'PathSuffix', Suffix);
  RegQueryStringValue(HKEY_CURRENT_USER, FlagKey, 'InstallDir', RecDir);
  RegQueryDWordValue(HKEY_CURRENT_USER, FlagKey, 'PathWasAbsent', WasAbsent);
  Changed := False;
  if (RecDir <> '') and SameText(RecDir, App) and EndsWithExact(Cur, Suffix) then
  begin
    Delete(Cur, Length(Cur) - Length(Suffix) + 1, Length(Suffix));
    Changed := True;
  end
  else
  begin
    if RemoveEntry(Cur, App) then Changed := True;
    if RemoveEntry(Cur, App + '\smolvm') then Changed := True;
  end;
  if not Changed then
    exit;
  if (Cur = '') and (WasAbsent = 1) then
    RegDeleteValue(HKEY_CURRENT_USER, EnvKey, 'Path')
  else
    SetPathRaw(Cur, ValueType);
  RegDeleteValue(HKEY_CURRENT_USER, FlagKey, 'PathSuffix');
  RegDeleteValue(HKEY_CURRENT_USER, FlagKey, 'PathWasAbsent');
  Log('PATH: removed the entries of ' + App);
end;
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

// RetireOldInstall is for an install over an existing one with a different folder. Both have
// the same AppId, so Setup overwrites the uninstall entry and the old folder, its PATH entries
// and its shortcut would be orphaned. This stops the old daemon, takes the old PATH entries out
// and runs the old uninstaller silently (it removes the old program files and shortcut).
procedure RetireOldInstall(OldDir: string);
var
  OldExe, Unins: string;
  Code, I: Integer;
  Found: TFindRec;
begin
  Log('retiring the earlier install in ' + OldDir);
  OldExe := OldDir + '\adf.exe';
  if FileExists(OldExe) then
    Exec(OldExe, 'daemon stop', '', SW_HIDE, ewWaitUntilTerminated, Code);
  RemoveInstallerPath(OldDir);
  Unins := '';
  if FindFirst(OldDir + '\unins*.exe', Found) then
  begin
    try
      Unins := OldDir + '\' + Found.Name;
    finally
      FindClose(Found);
    end;
  end;
  if Unins <> '' then
  begin
    Exec(Unins, '/VERYSILENT /SUPPRESSMSGBOXES /NORESTART', '', SW_HIDE, ewWaitUntilTerminated, Code);
    // The uninstaller finishes from a copy of itself, a moment after it returns.
    for I := 1 to 150 do
    begin
      if not FileExists(OldExe) then
        break;
      Sleep(200);
    end;
  end
  else
    Log('no uninstaller in ' + OldDir + ', its files are left as they are');
end;

function PrepareToInstall(var NeedsRestart: Boolean): String;
var
  Exe, OldDir: string;
  Code: Integer;
begin
  // An older adf may have a daemon running from the folder being replaced.
  Exe := ExpandConstant('{app}\adf.exe');
  if FileExists(Exe) then
    Exec(Exe, 'daemon stop', '', SW_HIDE, ewWaitUntilTerminated, Code);
  OldDir := '';
  if RegQueryStringValue(HKEY_CURRENT_USER, FlagKey, 'InstallDir', OldDir) and (OldDir <> '') and
     (not SameText(RemoveBackslash(OldDir), ExpandConstant('{app}'))) then
    RetireOldInstall(RemoveBackslash(OldDir));
  Result := '';
end;

procedure CurStepChanged(CurStep: TSetupStep);
begin
  if CurStep = ssPostInstall then
  begin
    AddInstallerPath(ExpandConstant('{app}'));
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
    RemoveInstallerPath(ExpandConstant('{app}'));
    RegDeleteKeyIncludingSubkeys(HKEY_CURRENT_USER, FlagKey);
  end;
end;
