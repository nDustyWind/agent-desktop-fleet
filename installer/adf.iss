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
  end
  else if not RegValueExists(HKEY_CURRENT_USER, FlagKey, 'PathSuffix') then
  begin
    // Both entries were already on PATH (the user's own): record that this install added
    // nothing, so uninstalling removes nothing.
    RegWriteStringValue(HKEY_CURRENT_USER, FlagKey, 'PathSuffix', '');
    RegWriteDWordValue(HKEY_CURRENT_USER, FlagKey, 'PathWasAbsent', 0);
    Log('PATH: the entries were already there, nothing appended');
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

// RemoveListed removes each entry named in List (entries separated by semicolons) from Paths.
function RemoveListed(var Paths: string; List: string): Boolean;
var
  P: Integer;
  Item: string;
begin
  Result := False;
  while List <> '' do
  begin
    P := Pos(';', List);
    if P = 0 then
    begin
      Item := List;
      List := '';
    end
    else
    begin
      Item := Copy(List, 1, P - 1);
      Delete(List, 1, P);
    end;
    if (Item <> '') and RemoveEntry(Paths, Item) then
      Result := True;
  end;
end;

// RemoveInstallerPath undoes AddInstallerPath for App, removing only what this installer added.
// When the install left a record (PathSuffix, possibly empty): if PATH still ends with the exact
// text appended, that text is cut off; otherwise (the user edited PATH since) only the entries
// named in the record are removed; an empty record removes nothing. Only when there is no record
// at all (an install by an older installer) are App and App\smolvm removed by name. A PATH that
// did not exist before the install is deleted again when nothing else is left in it.
procedure RemoveInstallerPath(App: string);
var
  Cur, Suffix: string;
  ValueType, WasAbsent: Cardinal;
  HasRecord, Changed: Boolean;
begin
  HasRecord := RegValueExists(HKEY_CURRENT_USER, FlagKey, 'PathSuffix');
  if GetPathRaw(Cur, ValueType) then
  begin
    Suffix := '';
    WasAbsent := 0;
    RegQueryStringValue(HKEY_CURRENT_USER, FlagKey, 'PathSuffix', Suffix);
    RegQueryDWordValue(HKEY_CURRENT_USER, FlagKey, 'PathWasAbsent', WasAbsent);
    Changed := False;
    if HasRecord then
    begin
      if EndsWithExact(Cur, Suffix) then
      begin
        Delete(Cur, Length(Cur) - Length(Suffix) + 1, Length(Suffix));
        Changed := True;
      end
      else
        Changed := RemoveListed(Cur, Suffix);
    end
    else
    begin
      if RemoveEntry(Cur, App) then Changed := True;
      if RemoveEntry(Cur, App + '\smolvm') then Changed := True;
    end;
    if Changed then
    begin
      if (Cur = '') and (WasAbsent = 1) then
        RegDeleteValue(HKEY_CURRENT_USER, EnvKey, 'Path')
      else
        SetPathRaw(Cur, ValueType);
      Log('PATH: removed the entries of ' + App);
    end;
  end;
  RegDeleteValue(HKEY_CURRENT_USER, FlagKey, 'PathSuffix');
  RegDeleteValue(HKEY_CURRENT_USER, FlagKey, 'PathWasAbsent');
end;

type
  TShellExecInfo = record
    cbSize: Cardinal;
    fMask: Cardinal;
    Wnd: Cardinal;
    lpVerb: String;
    lpFile: String;
    lpParameters: String;
    lpDirectory: String;
    nShow: Integer;
    hInstApp: Cardinal;
    lpIDList: Cardinal;
    lpClass: String;
    hkeyClass: Cardinal;
    dwHotKey: Cardinal;
    hIconOrMonitor: Cardinal;
    hProcess: Cardinal;
  end;

function ShellExecuteExW(var Info: TShellExecInfo): Boolean;
  external 'ShellExecuteExW@shell32.dll stdcall';
function WaitForSingleObject(hHandle, Milliseconds: Cardinal): Cardinal;
  external 'WaitForSingleObject@kernel32.dll stdcall';
function TerminateProcess(hProcess, ExitCode: Cardinal): Boolean;
  external 'TerminateProcess@kernel32.dll stdcall';
function GetExitCodeProcess(hProcess: Cardinal; var ExitCode: Cardinal): Boolean;
  external 'GetExitCodeProcess@kernel32.dll stdcall';
function CloseHandle(hObject: Cardinal): Boolean;
  external 'CloseHandle@kernel32.dll stdcall';

// RunBounded runs a program hidden and waits at most TimeoutMs for it. A program that is still
// running then is killed (a hung old "daemon stop" or old uninstaller must not hang Setup) and
// the result is False. Setup is a 32-bit program, so the record above has the 32-bit layout.
function RunBounded(FileName, Params: string; TimeoutMs: Cardinal): Boolean;
var
  Info: TShellExecInfo;
  ExitValue: Cardinal;
begin
  Result := False;
  Info.cbSize := 60;
  Info.fMask := $440;   // SEE_MASK_NOCLOSEPROCESS or SEE_MASK_FLAG_NO_UI
  Info.Wnd := 0;
  Info.lpVerb := '';
  Info.lpFile := FileName;
  Info.lpParameters := Params;
  Info.lpDirectory := '';
  Info.nShow := SW_HIDE;
  Info.hInstApp := 0;
  Info.lpIDList := 0;
  Info.lpClass := '';
  Info.hkeyClass := 0;
  Info.dwHotKey := 0;
  Info.hIconOrMonitor := 0;
  Info.hProcess := 0;
  if (not ShellExecuteExW(Info)) or (Info.hProcess = 0) then
  begin
    Log('could not run ' + FileName + ' ' + Params);
    exit;
  end;
  if WaitForSingleObject(Info.hProcess, TimeoutMs) = 0 then
  begin
    ExitValue := 0;
    GetExitCodeProcess(Info.hProcess, ExitValue);
    Log(FileName + ' ' + Params + ' exited with ' + IntToStr(ExitValue));
    Result := True;
  end
  else
  begin
    Log(FileName + ' ' + Params + ' did not finish in ' + IntToStr(TimeoutMs div 1000) + ' s, killed');
    TerminateProcess(Info.hProcess, 1);
  end;
  CloseHandle(Info.hProcess);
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
  I: Integer;
  SkillFlag: Boolean;
  Found: TFindRec;
begin
  Log('retiring the earlier install in ' + OldDir);
  OldExe := OldDir + '\adf.exe';
  if FileExists(OldExe) then
    RunBounded(OldExe, 'daemon stop', 30000);
  RemoveInstallerPath(OldDir);
  // An empty PATH record makes the old uninstaller (which runs next) leave PATH alone.
  RegWriteStringValue(HKEY_CURRENT_USER, FlagKey, 'PathSuffix', '');
  // The old uninstaller would remove the skill the installer added and delete this whole key.
  // The skill is the user's to keep across an upgrade: hide the flag from it, restore it after.
  SkillFlag := SkillAddedByInstaller;
  if SkillFlag then
    RegDeleteValue(HKEY_CURRENT_USER, FlagKey, 'SkillInstalled');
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
    RunBounded(Unins, '/VERYSILENT /SUPPRESSMSGBOXES /NORESTART', 60000);
    // The uninstaller finishes from a copy of itself, a moment after it returns.
    for I := 1 to 150 do
    begin
      if not FileExists(OldExe) then
        break;
      Sleep(200);
    end;
    // Its last step deletes the installer's registry key; wait for that, so it cannot land
    // after the new install has written its own record.
    for I := 1 to 150 do
    begin
      if not RegKeyExists(HKEY_CURRENT_USER, FlagKey) then
        break;
      Sleep(200);
    end;
  end
  else
    Log('no uninstaller in ' + OldDir + ', its files are left as they are');
  if SkillFlag then
    RegWriteDWordValue(HKEY_CURRENT_USER, FlagKey, 'SkillInstalled', 1);
end;

function PrepareToInstall(var NeedsRestart: Boolean): String;
var
  Exe, OldDir: string;
begin
  // An older adf may have a daemon running from the folder being replaced.
  Exe := ExpandConstant('{app}\adf.exe');
  if FileExists(Exe) then
    RunBounded(Exe, 'daemon stop', 30000);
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
