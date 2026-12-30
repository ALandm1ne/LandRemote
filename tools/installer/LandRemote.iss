; Compile with tools/build-installer.ps1 (Inno Setup 6.5+).
#define AudioCapabilities "hostAudioPolicyV1,hostAudioRevocationV1,audioDuplexLeaseV1,hostAudioStatusV1,safeAudioRecoveryV1"
#define HostHash LowerCase(GetSHA256OfFile(SourceDir + "\landremote.exe"))
#define QtHash LowerCase(GetSHA256OfFile(SourceDir + "\landremote-qt.exe"))
#define HelperHash LowerCase(GetSHA256OfFile(SourceDir + "\landremote-update.exe"))
#ifdef B2Channel
  #define ManagerHash LowerCase(GetSHA256OfFile(SourceDir + "\landremote-service.exe"))
#else
  #define ManagerHash "-"
#endif
[Setup]
AppId={{B8F3A4D2-7E51-4C9A-9D3E-1F6B8C2A4E70}
AppName=LandRemote
AppVersion={#MyAppVersion}
; The release signature covers these fixed-size resources. K1 commits to
; the five capabilities and the exact hashes of this package's role images.
VersionInfoDescription=LandRemote Setup K1
VersionInfoCopyright=LandRemote K1 SHA256 {#LowerCase(GetSHA256OfString(AudioCapabilities + "|" + MyAppVersion + "|" + HostHash + "|" + QtHash + "|" + HelperHash + "|" + ManagerHash))}
ShowLanguageDialog=yes
UsePreviousLanguage=yes
SetupIconFile=..\..\desktop\qt\landremote.ico
ArchitecturesAllowed=x64compatible
ArchitecturesInstallIn64BitMode=x64compatible
PrivilegesRequired=admin
; Only an interactive or standalone install may change the Setup account's
; HKCU. A supervised upgrade can be authorized by a different administrator.
UsedUserAreasWarning=no
#ifdef B2Channel
DefaultDirName={autopf}\LandRemote\{#MyAppVersion}
UsePreviousAppDir=no
DisableDirPage=yes
#else
DefaultDirName={autopf}\LandRemote
#endif
DefaultGroupName=LandRemote
UsePreviousTasks=yes
CloseApplications=yes
; PrepareToInstall stops LandRemoteService. On WM_ENDSESSION, landremote-qt.exe
; synchronously shuts down and reaps its CREATE_NO_WINDOW landremote.exe desktop-bridge.
; Listing that windowless child separately made Restart Manager fail its first pass.
CloseApplicationsFilter=landremote-qt.exe
RestartApplications=no
OutputDir={#OutputDir}
#ifdef B2Channel
OutputBaseFilename=LandRemote-B2-Setup-{#MyAppVersion}-x64
#else
OutputBaseFilename=LandRemote-Setup-{#MyAppVersion}-x64
#endif
UninstallDisplayIcon={app}\landremote-qt.exe
Compression=lzma2
SolidCompression=yes

[Languages]
Name: "chinesesimplified"; MessagesFile: "Languages\ChineseSimplified.isl"
Name: "english"; MessagesFile: "compiler:Default.isl"

[CustomMessages]
english.UpgradeModeTitle=Choose how to reinstall LandRemote
english.UpgradeModeDescription=An existing installation was found.
english.UpgradeModePrompt=Choose an installation mode. Clean installation permanently removes device pairings and local settings.
english.UpgradeInPlace=Upgrade in place (recommended)
english.UpgradeInPlaceNote=Keep device keys, paired devices, signaling configuration and preferences. Upgrade and restart the background service.
english.CleanReinstall=Uninstall completely and install fresh
english.CleanReinstallNote=Remove the old program, service, firewall rules, cache, local settings and pairings. You will need to pair again.
english.CleanConfirm=All local pairings, device keys and configuration will be deleted. This cannot be undone. Continue with a clean installation?
english.CleanCancelled=Clean installation was cancelled. Your existing LandRemote installation was not modified.
english.CleanFailed=Clean installation stopped. Check the previous installation, service and pending display or SAS recovery before retrying.
english.TaskDesktopIcon=Create a desktop shortcut
english.TaskAutoStart=Start LandRemote when I sign in to Windows
english.LaunchAfterInstall=Launch LandRemote
english.InvalidQuotedServicePath=Invalid quoted service path.
english.InvalidServicePath=Invalid service path.
english.ServiceStateUnknown=Cannot determine a stable LandRemoteService state. Retry when the service is running or stopped.
english.ServiceConfigError=Cannot read the existing LandRemoteService configuration.
english.ServiceRunningDisabled=LandRemoteService is running but its startup type is Disabled. Setup left it running. Change the startup type to Manual or Automatic before retrying.
english.ActiveSessionBlocked=A remote session or update is in progress. Wait for it to finish, then try again.
english.SessionGuardError=Setup cannot check for active LandRemote sessions. Check the state directory permissions and try again.
english.WorkerNotReady=Warning: LandRemote could not confirm worker readiness within 15 seconds. Setup will continue.
english.ServiceStopError=Cannot stop LandRemoteService.
english.ServiceStopTimeout=LandRemoteService did not stop within 45 seconds plus up to 15 seconds for a pending stop.
english.B2InvalidOperation=Invalid supervised update operation. Start the update again from LandRemote.
english.B2Recovery=LandRemote could not verify the installation or service state. An administrator must review the offline recovery journal before retrying.
#ifdef B2Channel
english.B2InstallService=Install the managed LandRemoteService and protect this computer's device identity
#endif
english.ServiceActionError=LandRemote %1 failed. Check the service configuration before continuing.
english.ServiceUninstallConfigError=Cannot read LandRemoteService configuration for uninstall.
english.UninstallAppRunning=LandRemote is currently running. Quit LandRemote from the system tray, then click Retry to continue uninstalling, or click Cancel to exit.
english.UninstallCheckFailed=LandRemote could not verify whether application or service processes have exited. Close LandRemote and retry uninstalling.
english.UninstallPurgeInstruction=Remove configuration and paired device data?
english.UninstallPurgeText=LandRemote is ready to finish uninstalling. You can keep your local configuration and paired devices for future reinstalls, or delete shared machine data (ProgramData\LandRemote), portable app data, and per-user data for account "%1".
english.UninstallKeepDataTitle=Keep configuration and paired device data (Recommended)
english.UninstallKeepDataNote=Preserve device keys, paired devices, signaling configuration, and preferences for future reinstalls.
english.UninstallPurgeDataTitle=Also delete configuration and paired device data
english.UninstallPurgeDataNote=Delete LandRemote folders under ProgramData, AppData, LocalAppData, and app-local state. You will need to pair again if you reinstall.
english.UninstallPurgeIncomplete=Some configuration, cache, or pending system recovery files could not be removed automatically (they may be in use, access-restricted, or still awaiting system restoration). You can inspect and remove any remaining LandRemote folders manually.
english.AudioRecoveryRequired=Setup could not verify the audio safety capabilities of the installation and its recovery package.
chinesesimplified.AudioRecoveryRequired=无法确认安装文件和回滚包均支持本机声音共享策略，已停止安装。

#ifndef B2Channel
[Dirs]
Name: "{commonappdata}\LandRemote"; Permissions: users-modify; Flags: uninsneveruninstall
#endif

[Tasks]
Name: "desktopicon"; Description: "{cm:TaskDesktopIcon}"
Name: "autostart"; Description: "{cm:TaskAutoStart}"

[Files]
#ifdef B2Channel
Source: "{#B2Helper}"; Flags: dontcopy
Source: "{#B2Helper}"; DestDir: "{app}"; Flags: ignoreversion
#endif
Source: "{#SourceDir}\landremote.exe"; DestName: "audio-install-check.exe"; Flags: dontcopy
Source: "{#SourceDir}\*"; DestDir: "{app}"; Flags: ignoreversion recursesubdirs createallsubdirs
; Keep the old package available throughout replacement, including abort recovery.
Source: "{srcexe}"; DestDir: "{app}"; DestName: "LandRemote-recovery-{#HostHash}-{code:AudioSetupHash}.exe"; Flags: external ignoreversion; Check: ShouldCopyAudioSetup

[Icons]
Name: "{group}\LandRemote"; Filename: "{app}\landremote-qt.exe"
Name: "{autodesktop}\LandRemote"; Filename: "{app}\landremote-qt.exe"; Tasks: desktopicon; Check: ShouldCreateDesktopIcon

[Registry]
Root: HKCU; Subkey: "Software\Microsoft\Windows\CurrentVersion\Run"; ValueName: "LandRemote"; ValueType: string; ValueData: """{app}\landremote-qt.exe"" --autostart"; Tasks: autostart; Check: not IsSupervisedUpdate;
Root: HKCU; Subkey: "Software\Microsoft\Windows\CurrentVersion\Run"; ValueName: "LandRemote"; Tasks: not autostart; Check: not IsSupervisedUpdate; Flags: deletevalue

[Run]
Filename: "{app}\landremote-qt.exe"; Description: "{cm:LaunchAfterInstall}"; Check: not IsSupervisedUpdate; BeforeInstall: CheckAudioRelaunch; Flags: postinstall nowait skipifsilent runasoriginaluser

[Code]
const
  UninstallKey = 'Software\Microsoft\Windows\CurrentVersion\Uninstall\{B8F3A4D2-7E51-4C9A-9D3E-1F6B8C2A4E70}_is1';
  ServiceName = 'LandRemoteService';
  ServiceMissing = 1060;
  ServiceStopped = 1;
  ServiceStopPending = 3;
  ServiceRunning = 4;
  ServiceDisabled = 4;
  GENERIC_READ = $80000000;
  GENERIC_WRITE = $40000000;
  FILE_SHARE_READ = 1;
  FILE_SHARE_WRITE = 2;
  OPEN_EXISTING = 3;
  OPEN_ALWAYS = 4;
  FILE_FLAG_OPEN_REPARSE_POINT = $00200000;
  DRIVE_FIXED = 3;
  LOCKFILE_FAIL_IMMEDIATELY = 1;
  LOCKFILE_EXCLUSIVE_LOCK = 2;
  ERROR_SHARING_VIOLATION = 32;
  ERROR_LOCK_VIOLATION = 33;
  UninstallExitPartial = 2;
  UninstallExitNoData = 3;
  UninstallExitBusy = 10;
  UninstallCheckClear = 0;
  UninstallCheckBusy = 1;
  UninstallCheckFailed = 2;

type
  { Inno Setup 6 runs as Win32 even in x64 install mode. OVERLAPPED has
    five 4-byte fields at offsets 0, 4, 8, 12 and 16. }
  TOverlapped = record
    Internal, InternalHigh: DWORD_PTR;
    Offset, OffsetHigh: DWORD;
    hEvent: THandle;
  end;

var
  UpgradeModePage: TWizardPage;
  CleanReinstallRadio: TNewRadioButton;
  CleanPrepared: Boolean;
  DesktopTaskResetOnUpgrade: Boolean;
  ServiceWasInstalledBeforeUpgrade, RestoreOnAbort: Boolean;
  StateDir, SASJournal, ServiceArgs: String;
  SessionGuard: THandle;
  PreviousImagePath: String;
#ifdef B2Channel
  B2Operation: String;
  B2Failed: Boolean;
#endif

function CreateFileW(FileName: String; Access, Share: DWORD; Security: DWORD_PTR;
  Creation, Attributes: DWORD; Template: THandle): THandle;
  external 'CreateFileW@kernel32.dll stdcall';
function LockFileEx(FileHandle: THandle; Flags, Reserved, BytesLow, BytesHigh: DWORD;
  var Overlapped: TOverlapped): BOOL;
  external 'LockFileEx@kernel32.dll stdcall';
function UnlockFileEx(FileHandle: THandle; Reserved, BytesLow, BytesHigh: DWORD;
  var Overlapped: TOverlapped): BOOL;
  external 'UnlockFileEx@kernel32.dll stdcall';
function CloseHandle(Handle: THandle): BOOL;
  external 'CloseHandle@kernel32.dll stdcall';
function GetDriveTypeW(Root: String): UINT;
  external 'GetDriveTypeW@kernel32.dll stdcall';

function HasSetupSwitch(Name: String): Boolean;
var
  I: Integer;
begin
  Result := False;
  for I := 1 to ParamCount do
    if Uppercase(ParamStr(I)) = Name then
      Result := True;
end;

function IsSupervisedUpdate: Boolean;
begin
  Result := HasSetupSwitch('/SUPERVISEDUPDATE');
end;

#ifdef B2Channel
function ValidB2Operation(Value: String): Boolean;
var
  I: Integer;
begin
  Result := False;
  if Length(Value) <> 32 then exit;
  for I := 1 to Length(Value) do
    if Pos(Value[I], '0123456789abcdefABCDEF') = 0 then exit;
  Result := Value <> '00000000000000000000000000000000';
end;

function ReadB2Operation: Boolean;
var
  I: Integer;
  Arg: String;
begin
  Result := False;
  B2Operation := '';
  for I := 1 to ParamCount do begin
    Arg := ParamStr(I);
    if Pos('/B2OP', Uppercase(Arg)) = 1 then begin
      if (B2Operation <> '') or (Pos('/B2OP=', Uppercase(Arg)) <> 1) then exit;
      B2Operation := Lowercase(Copy(Arg, 7, Length(Arg)));
      if not ValidB2Operation(B2Operation) then exit;
    end;
  end;
  Result := IsSupervisedUpdate = (B2Operation <> '');
end;

function InitializeSetup: Boolean;
begin
  Result := ReadB2Operation;
  if not Result then SuppressibleMsgBox(CustomMessage('B2InvalidOperation'), mbError, MB_OK, IDOK);
end;

function UpdateReadyMemo(Space, NewLine, UserInfo, DirInfo, TypeInfo, ComponentsInfo,
  GroupInfo, TasksInfo: String): String;
begin
  Result := DirInfo + NewLine + GroupInfo + NewLine + TasksInfo + NewLine + Space +
    CustomMessage('B2InstallService');
end;

{ The helper verifies UpdateIntent against the original Setup file, takes
  only X0 under the supervisor's X1 and reconciles CURRENT before activation. }
function RunB2Setup(Action: String): Boolean;
var
  Code: Integer;
  Params: String;
begin
  Params := Action + ' "' + ExpandConstant('{srcexe}') + '" "' + B2Operation + '"';
  Result := Exec(ExpandConstant('{tmp}\b2-setup.exe'), Params,
    ExpandConstant('{tmp}'), SW_HIDE, ewWaitUntilTerminated, Code) and (Code = 0);
  if not Result then Log(Format('B2 %s stopped at stage %d', [Action, Code]));
end;

function GetCustomSetupExitCode: Integer;
begin
  Result := 0;
  if B2Failed then Result := 1;
  { /RESTARTEXITCODE=3010 stays under Inno's control on successful installs. }
end;
#endif

function IsUpgrade: Boolean;
begin
  Result := RegKeyExists(HKLM, UninstallKey) or RegKeyExists(HKCU, UninstallKey);
end;

function InteractiveUpgrade: Boolean;
begin
  Result := IsUpgrade and not WizardSilent and not IsSupervisedUpdate;
end;

function CreateUpgradeRadio(const Title: String): TNewRadioButton;
begin
  Result := TNewRadioButton.Create(UpgradeModePage);
  Result.Parent := UpgradeModePage.Surface;
  Result.Width := UpgradeModePage.SurfaceWidth;
  Result.Height := ScaleY(22);
  Result.Font.Style := [fsBold];
  Result.Caption := Title;
end;

procedure UpgradeNoteClick(Sender: TObject);
var
  Radio: TNewRadioButton;
begin
  Radio := TNewRadioButton(TNewStaticText(Sender).FocusControl);
  Radio.Checked := True;
  WizardForm.ActiveControl := Radio;
end;

function CreateUpgradeText(const Text: String; Radio: TNewRadioButton): TNewStaticText;
begin
  Result := TNewStaticText.Create(UpgradeModePage);
  Result.Parent := UpgradeModePage.Surface;
  Result.WordWrap := True;
  Result.AutoSize := True;
  if Radio <> nil then begin
    Result.Left := ScaleX(22);
    Result.Top := Radio.Top + Radio.Height + ScaleY(4);
    Result.FocusControl := Radio;
    Result.OnClick := @UpgradeNoteClick;
  end;
  { Set the wrap width before the caption so AutoSize measures the final height. }
  Result.Width := UpgradeModePage.SurfaceWidth - Result.Left;
  Result.Caption := Text;
end;

procedure InitializeWizard;
var
  Prompt, UpgradeInPlaceNote: TNewStaticText;
  UpgradeInPlaceRadio: TNewRadioButton;
begin
  if not InteractiveUpgrade then exit;
  UpgradeModePage := CreateCustomPage(wpWelcome, CustomMessage('UpgradeModeTitle'),
    CustomMessage('UpgradeModeDescription'));
  Prompt := CreateUpgradeText(CustomMessage('UpgradeModePrompt'), nil);

  UpgradeInPlaceRadio := CreateUpgradeRadio(CustomMessage('UpgradeInPlace'));
  UpgradeInPlaceRadio.Top := Prompt.Top + Prompt.Height + ScaleY(16);
  UpgradeInPlaceNote := CreateUpgradeText(CustomMessage('UpgradeInPlaceNote'), UpgradeInPlaceRadio);

  CleanReinstallRadio := CreateUpgradeRadio(CustomMessage('CleanReinstall'));
  CleanReinstallRadio.Top := UpgradeInPlaceNote.Top + UpgradeInPlaceNote.Height + ScaleY(20);
  CreateUpgradeText(CustomMessage('CleanReinstallNote'), CleanReinstallRadio);
  UpgradeInPlaceRadio.Checked := True;
end;

function CleanRequested: Boolean;
begin
  Result := False;
  if WizardSilent or IsSupervisedUpdate or (UpgradeModePage = nil) then exit;
  Result := CleanReinstallRadio.Checked;
end;

function ShouldCreateDesktopIcon: Boolean;
begin
  { Older updaters may leave the saved desktop task selected. }
  Result := not (IsSupervisedUpdate or (WizardSilent and IsUpgrade));
end;

function HasExplicitTasks: Boolean;
var
  I: Integer;
  Arg: String;
begin
  Result := True;
  for I := 1 to ParamCount do begin
    Arg := Uppercase(ParamStr(I));
    if (Pos('/TASKS=', Arg) = 1) or (Pos('/MERGETASKS=', Arg) = 1) then exit;
  end;
  Result := False;
end;

procedure CurPageChanged(CurPageID: Integer);
begin
  if (CurPageID = wpSelectTasks) and CleanRequested then begin
    WizardForm.TasksList.Checked[0] := True;
    DesktopTaskResetOnUpgrade := False;
    exit;
  end;
  { Keep a manual selection when returning to this page via Back. }
  if (CurPageID = wpSelectTasks) and not WizardSilent and not DesktopTaskResetOnUpgrade and
      IsUpgrade and not HasExplicitTasks then begin
    WizardSelectTasks('!desktopicon');
    DesktopTaskResetOnUpgrade := True;
  end;
end;

function ShouldSilentRelaunch: Boolean;
begin
  Result := WizardSilent and not IsSupervisedUpdate and HasSetupSwitch('/RELAUNCH');
end;

function RunSC(Action: String; var Output: TExecOutput): Integer;
var
  Code: Integer;
begin
  Result := -1;
  if ExecAndCaptureOutput(ExpandConstant('{sys}\sc.exe'), Action + ' ' + ServiceName,
      '', SW_HIDE, ewWaitUntilTerminated, Code, Output) then
    if not Output.Error then
      Result := Code;
end;

function ServiceState: Integer;
var
  Output: TExecOutput;
  Code, I, P, Value: Integer;
  Line: String;
begin
  Code := RunSC('query', Output);
  if Code = ServiceMissing then begin
    Result := 0;
    exit;
  end;
  Result := -1;
  if Code <> 0 then exit;
  { TYPE for a Win32 process is 10 or 20. STATE is the first value in 1..7. }
  for I := 0 to GetArrayLength(Output.StdOut) - 1 do begin
    Line := Output.StdOut[I];
    P := Pos(':', Line);
    if P > 0 then begin
      Line := Trim(Copy(Line, P + 1, Length(Line)));
      Value := StrToIntDef(Copy(Line, 1, Pos(' ', Line + ' ') - 1), -1);
      if (Value >= 1) and (Value <= 7) then begin
        Result := Value;
        exit;
      end;
    end;
  end;
end;

{ Accept the canonical Windows quoting used by the Go service CLI. }
function NextServiceArgument(var Command: String): String;
var
  I: Integer;
  Quoted: Boolean;
begin
  Result := '';
  Quoted := False;
  I := 1;
  while I <= Length(Command) do begin
    if Command[I] = '"' then begin
      if Quoted and (Copy(Result, Length(Result) - 1, 2) = '\\') then
        Delete(Result, Length(Result), 1);
      Quoted := not Quoted;
    end else if not Quoted and ((Command[I] = ' ') or (Command[I] = #9)) then
      break
    else
      Result := Result + Command[I];
    I := I + 1;
  end;
  if Quoted then RaiseException(CustomMessage('InvalidQuotedServicePath'));
  Command := Trim(Copy(Command, I, Length(Command)));
end;

function QuotedPath(Path: String): String;
var
  I: Integer;
begin
  I := Length(Path);
  while Copy(Path, I, 1) = '\' do begin
    Path := Path + '\';
    I := I - 1;
    if I = 0 then break;
  end;
  Result := '"' + Path + '"';
end;

function ReadServicePaths: Boolean;
var
  P: Integer;
  Command, Flag, Value, Seen: String;
begin
  Result := False;
  { sc.exe output can lose Unicode characters in paths. }
  if not RegQueryStringValue(HKLM, 'SYSTEM\CurrentControlSet\Services\' + ServiceName,
      'ImagePath', Command) then exit;
  PreviousImagePath := Command;
  Command := Trim(Command);
  if NextServiceArgument(Command) = '' then exit;
  if NextServiceArgument(Command) <> 'service-run' then exit;
  ServiceArgs := '';
  Seen := '|';
  StateDir := ExpandConstant('{commonappdata}\LandRemote');
  SASJournal := '';
  while Command <> '' do begin
    Flag := NextServiceArgument(Command);
    Value := '';
    if (Copy(Flag, 1, 1) = '-') and (Copy(Flag, 2, 1) <> '-') then Flag := '-' + Flag;
    P := Pos('=', Flag);
    if P > 0 then begin
      Value := Copy(Flag, P + 1, Length(Flag));
      Flag := Copy(Flag, 1, P - 1);
    end;
    if Pos('|' + Flag + '|', Seen) <> 0 then exit;
    Seen := Seen + Flag + '|';
    if (Flag = '--redact') or (Flag = '--allow-temp-sas') then begin
      if P = 0 then Value := 'true';
      if (Value <> 'true') and (Value <> 'false') then exit;
      ServiceArgs := ServiceArgs + ' ' + Flag + '=' + Value;
      continue;
    end;
    if P = 0 then Value := NextServiceArgument(Command);
    if (Value = '') or (Pos('"', Value) <> 0) or (Pos(#13, Value) <> 0) or
        (Pos(#10, Value) <> 0) then RaiseException(CustomMessage('InvalidServicePath'));
    if Flag = '--state-dir' then StateDir := Value
    else if Flag = '--sas-journal' then SASJournal := Value
    else if Flag = '--service-name' then begin
      if CompareText(Value, ServiceName) <> 0 then exit;
    end else if (Flag <> '--worker') and (Flag <> '--signal') and
        (Flag <> '--cert-pin') and (Flag <> '--token-file') and (Flag <> '--host-log') then
      exit;
    ServiceArgs := ServiceArgs + ' ' + Flag + '=' + QuotedPath(Value);
  end;
  Result := True;
end;

function GetTickCount64: Int64;
  external 'GetTickCount64@kernel32.dll stdcall';

procedure ZeroOverlapped(var Ov: TOverlapped);
begin
  Ov.Internal := 0;
  Ov.InternalHigh := 0;
  Ov.Offset := 0;
  Ov.OffsetHigh := 0;
  Ov.hEvent := 0;
end;

procedure ReleaseSessionGuard;
var
  Ov: TOverlapped;
begin
  if SessionGuard = 0 then exit;
  ZeroOverlapped(Ov);
  if not UnlockFileEx(SessionGuard, 0, 1, 0, Ov) then
    Log(Format('Session unlock failed (%d)', [DLLGetLastError]));
  CloseHandle(SessionGuard);
  SessionGuard := 0;
end;

{ Match lockSessionActivity in cmd/landremote/update_guard_windows.go.
  The supervisor keeps byte 1 while Setup holds byte 0. A standalone
  supervisor may use a custom state directory with no SCM entry. }
function AcquireSessionGuard: String;
var
  H: THandle;
  Ov: TOverlapped;
  Creation, Attributes: DWORD;
  ErrorCode, TimeoutMs: Integer;
  Started: Int64;
begin
  Result := CustomMessage('SessionGuardError');
  if IsSupervisedUpdate and not ServiceWasInstalledBeforeUpgrade then begin
    StateDir := GetEnv('LANDREMOTE_UPDATE_STATE_DIR');
    if (Pos(Uppercase(Copy(StateDir, 1, 1)), 'ABCDEFGHIJKLMNOPQRSTUVWXYZ') = 0) or
        (Copy(StateDir, 2, 2) <> ':\') then exit;
    if (GetDriveTypeW(Copy(StateDir, 1, 3)) <> DRIVE_FIXED) or
        (ExpandFileName(StateDir) <> StateDir) or (not DirExists(StateDir)) then exit;
    { Never create directories or files based on an environment variable. }
    Creation := OPEN_EXISTING;
    Attributes := FILE_FLAG_OPEN_REPARSE_POINT;
  end else begin
    if not DirExists(StateDir) then
      if not ForceDirectories(StateDir) then exit;
    Creation := OPEN_ALWAYS;
    Attributes := FILE_ATTRIBUTE_NORMAL;
  end;
  if WizardSilent then TimeoutMs := 8000 else TimeoutMs := 2000;
  Started := GetTickCount64;
  repeat
    H := CreateFileW(AddBackslash(StateDir) + 'session-activity.lock',
      GENERIC_READ or GENERIC_WRITE, FILE_SHARE_READ or FILE_SHARE_WRITE,
      0, Creation, Attributes, 0);
    if H = THandle(-1) then
      ErrorCode := DLLGetLastError
    else begin
      ZeroOverlapped(Ov);
      if LockFileEx(H, LOCKFILE_FAIL_IMMEDIATELY or LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, Ov) then begin
        SessionGuard := H;
        Result := '';
        exit;
      end;
      ErrorCode := DLLGetLastError;
      CloseHandle(H);
    end;
    if (ErrorCode <> ERROR_LOCK_VIOLATION) and (ErrorCode <> ERROR_SHARING_VIOLATION) then begin
      Log(Format('Session guard failed (%d)', [ErrorCode]));
      exit;
    end;
    Sleep(100);
  until GetTickCount64 - Started >= TimeoutMs;
  Result := CustomMessage('ActiveSessionBlocked');
end;

function AudioSetupHash(Param: String): String;
begin
  Result := LowerCase(GetSHA256OfFile(ExpandConstant('{srcexe}')));
end;

function ShouldCopyAudioSetup: Boolean;
begin
  { When the recovery package itself is run, never overwrite it in place. }
  Result := CompareText(ExpandConstant('{srcexe}'),
    ExpandConstant('{app}\LandRemote-recovery-{#HostHash}-') + AudioSetupHash('') + '.exe') <> 0;
end;

{ Always run the verifier embedded in this Setup, even on an aborted upgrade. }
function CheckAudioInstall(Phase: String): Boolean;
var
  Verifier, Params: String;
  Code: Integer;
begin
  Result := False;
  Verifier := ExpandConstant('{tmp}\audio-install-check.exe');
  if not FileExists(Verifier) then ExtractTemporaryFile('audio-install-check.exe');
  if CompareText(GetSHA256OfFile(Verifier), '{#HostHash}') <> 0 then exit;
  Params := 'audio-install-check ' + Phase + ' "' + ExpandConstant('{app}') +
    '" "' + ExpandConstant('{srcexe}') + '" {#HostHash} {#QtHash} {#HelperHash} {#ManagerHash}';
  Result := Exec(Verifier, Params, ExpandConstant('{tmp}'), SW_HIDE, ewWaitUntilTerminated, Code)
    and (Code = 0);
  if not Result then Log(Format('Audio install check %s failed (%d)', [Phase, Code]));
end;

procedure CheckAudioRelaunch;
begin
  if not CheckAudioInstall('installed') then
    RaiseException(CustomMessage('AudioRecoveryRequired'));
end;

{ Only bundled, verified helpers run elevated. Never execute a previous
  uninstaller or recursively delete a directory supplied by the wizard. }
function RunCleanHelper(Exe, Params: String): Integer;
begin
  if not Exec(Exe, Params, ExpandConstant('{tmp}'), SW_HIDE, ewWaitUntilTerminated, Result) then begin
    Log(Format('Clean installation helper failed to start (%d)', [Result]));
    Result := -1;
  end else if Result <> 0 then
    Log(Format('Clean installation helper exited with code %d', [Result]));
end;

function CheckCleanProcesses(Exe, AppArgs: String; IgnoreService: Boolean): String;
var
  Params: String;
  Code: Integer;
begin
  Params := 'uninstall-cleanup --action check-running' + AppArgs;
  if IgnoreService then Params := Params + ' --ignore-service-pid';
  repeat
    Code := RunCleanHelper(Exe, Params);
    if Code = 0 then begin
      Result := '';
      exit;
    end;
    Result := CustomMessage('UninstallCheckFailed');
    if Code <> UninstallExitBusy then exit;
    Result := CustomMessage('UninstallAppRunning');
  until MsgBox(Result, mbConfirmation, MB_RETRYCANCEL) <> IDRETRY;
end;

function PrepareCleanReinstall: String;
var
  OldDir, Exe, Cleanup, AppArgs, DataArgs, ServiceParams, Stage: String;
  State: Integer;
  Managed: Boolean;
begin
  Result := '';
  if CleanPrepared then exit;
  if not CleanRequested then exit;
  Result := CustomMessage('CleanFailed');
  try
    { Never trust an HKCU path for elevated deletion. }
    Stage := 'read InstallLocation';
    if not RegQueryStringValue(HKLM, UninstallKey, 'InstallLocation', OldDir) then exit;
    OldDir := RemoveBackslashUnlessRoot(OldDir);
    Stage := 'validate InstallLocation';
    if (Length(OldDir) <= 3) or (Pos('"', OldDir) <> 0) or (ExpandFileName(OldDir) <> OldDir) then exit;
    Stage := 'check Setup location';
    if Pos(Uppercase(AddBackslash(OldDir)), Uppercase(ExpandConstant('{srcexe}'))) = 1 then exit;
    Stage := 'verify audio compatibility';
    if not CheckAudioInstall('clean') then begin
      Result := CustomMessage('AudioRecoveryRequired');
      exit;
    end;
    Exe := ExpandConstant('{tmp}\landremote.exe');
    Stage := 'copy cleanup helper';
    if not FileCopy(ExpandConstant('{tmp}\audio-install-check.exe'), Exe, False) then exit;
    Stage := 'verify cleanup helper hash';
    if CompareText(GetSHA256OfFile(Exe), '{#HostHash}') <> 0 then exit;
    Managed := RegKeyExists(HKLM, 'Software\LandRemote\B2');
    Cleanup := Exe;
#ifdef B2Channel
    { Managed dispatch rejects legacy CLI actions. Use the bundled privileged helper. }
    if Managed then Cleanup := ExpandConstant('{tmp}\b2-setup.exe');
#else
    Stage := 'reject managed installation on classic channel';
    if Managed then exit;
#endif
    AppArgs := ' --app-dir ' + QuotedPath(OldDir);
    Stage := 'check-install';
    if RunCleanHelper(Cleanup, 'uninstall-cleanup --action check-install' + AppArgs) <> 0 then exit;
    Stage := 'check-running before service removal';
    Result := CheckCleanProcesses(Cleanup, AppArgs, True);
    if Result <> '' then exit;
    Result := CustomMessage('CleanFailed');
    Stage := 'query service state';
    State := ServiceState;
    if (State <> 0) and (State <> ServiceStopped) and (State <> ServiceRunning) then exit;
    StateDir := ExpandConstant('{commonappdata}\LandRemote');
    SASJournal := '';
    if not Managed and (State <> 0) then begin
      Stage := 'read service paths';
      if not ReadServicePaths then exit;
      Stage := 'verify service state directory';
      if CompareText(StateDir, ExpandConstant('{commonappdata}\LandRemote')) <> 0 then exit;
    end;
    DataArgs := ' --state-dir ' + QuotedPath(StateDir);
    if SASJournal <> '' then DataArgs := DataArgs + ' --sas-journal ' + QuotedPath(SASJournal);
    if MsgBox(CustomMessage('CleanConfirm'), mbConfirmation, MB_YESNO or MB_DEFBUTTON2) <> IDYES then begin
      Log('Clean installation cancelled at confirmation');
      Result := CustomMessage('CleanCancelled');
      exit;
    end;
    RestoreOnAbort := False;
#ifdef B2Channel
    if Managed then begin
      Stage := 'B2 uninstall';
      if (State <> 0) and (RunCleanHelper(Cleanup, 'uninstall ' + QuotedPath(OldDir)) <> 0) then exit;
    end else
#endif
    begin
      Stage := 'acquire session guard';
      Result := AcquireSessionGuard;
      if Result <> '' then exit;
      Result := CustomMessage('CleanFailed');
      try
        Stage := 'record-recovery';
        if SASJournal <> '' then
          if RunCleanHelper(Exe, 'uninstall-cleanup --action record-recovery' + AppArgs + DataArgs) <> 0 then exit;
        if State <> 0 then begin
          Stage := 'service-uninstall';
          ServiceParams := 'service-uninstall' + DataArgs;
          if RunCleanHelper(Exe, ServiceParams) <> 0 then exit;
        end;
      finally
        ReleaseSessionGuard;
      end;
    end;
    Stage := 'verify service removal';
    if ServiceState <> 0 then exit;
    Stage := 'check-running after service removal';
    Result := CheckCleanProcesses(Cleanup, AppArgs, False);
    if Result <> '' then exit;
    Result := CustomMessage('CleanFailed');
    { Reconcile DisplayRecovery, Super Screen and SAS before purging anything.
      A partial result vetoes removal of the old binaries and recovery package. }
    Stage := 'cleanup-data';
    if RunCleanHelper(Cleanup, 'uninstall-cleanup --action cleanup-data' + AppArgs + DataArgs) <> 0 then exit;
    Stage := 'cleanup-autostart';
    if RunCleanHelper(Cleanup, 'uninstall-cleanup --action cleanup-autostart' + AppArgs) <> 0 then exit;
    Stage := 'cleanup-firewall';
    if RunCleanHelper(Cleanup, 'uninstall-cleanup --action cleanup-firewall' + AppArgs) <> 0 then exit;
    Stage := 'cleanup-data --purge';
    if RunCleanHelper(Cleanup, 'uninstall-cleanup --action cleanup-data --purge' + AppArgs + DataArgs) <> 0 then exit;
#ifdef B2Channel
    Stage := 'B2 purge-removed';
    if Managed then
      if RunCleanHelper(Cleanup, 'purge-removed ' + QuotedPath(OldDir)) <> 0 then exit;
#endif
    Stage := 'cleanup-program';
    if RunCleanHelper(Cleanup, 'uninstall-cleanup --action cleanup-program' + AppArgs) <> 0 then exit;
    if not RemoveDir(OldDir) then Log('Clean installation left the previous directory in place');
    StateDir := ExpandConstant('{commonappdata}\LandRemote');
    ServiceWasInstalledBeforeUpgrade := False;
    PreviousImagePath := '';
    SASJournal := '';
    ServiceArgs := '';
    CleanPrepared := True;
    Result := '';
  finally
    if (Result <> '') and (Result <> CustomMessage('CleanCancelled')) then
      Log('Clean installation stopped at ' + Stage);
  end;
end;

function PrepareToInstall(var NeedsRestart: Boolean): String;
var
  State, Code: Integer;
  ServiceStartType: DWORD;
  Started: Int64;
  Output: TExecOutput;
begin
#ifdef B2Channel
  Result := CustomMessage('B2Recovery');
  if CompareText(ExpandConstant('{app}'), ExpandConstant('{autopf}\LandRemote\{#MyAppVersion}')) <> 0 then exit;
  ExtractTemporaryFile('b2-setup.exe');
  Result := PrepareCleanReinstall;
  if Result <> '' then exit;
  Result := CustomMessage('B2Recovery');
  if RunB2Setup('prepare') then Result := '';
  exit;
#else
  if RegKeyExists(HKLM, 'Software\LandRemote\B2') then begin
    Result := CustomMessage('B2Recovery');
    exit;
  end;
#endif
  Result := PrepareCleanReinstall;
  if Result <> '' then exit;
  { The wizard can retry preparation after a stop failure. }
  ReleaseSessionGuard;
  State := ServiceState;
  if (State <> 0) and (State <> ServiceStopped) and (State <> ServiceRunning) then begin
    Result := CustomMessage('ServiceStateUnknown');
    exit;
  end;
  ServiceWasInstalledBeforeUpgrade := State <> 0;
  if State = 0 then begin
    StateDir := ExpandConstant('{commonappdata}\LandRemote');
    SASJournal := '';
    ServiceArgs := '';
  end else if not ReadServicePaths then begin
    Result := CustomMessage('ServiceConfigError');
    exit;
  end;
  if not CheckAudioInstall('prepare') then begin
    Result := CustomMessage('AudioRecoveryRequired');
    exit;
  end;
  Result := AcquireSessionGuard;
  if Result <> '' then exit;
  if State <> ServiceRunning then exit;
  { Check the SCM configuration immediately before stopping. A disabled
    service could not be restarted on either completion or rollback. }
  if not RegQueryDWordValue(HKLM, 'SYSTEM\CurrentControlSet\Services\' + ServiceName,
      'Start', ServiceStartType) then begin
    ReleaseSessionGuard;
    Result := CustomMessage('ServiceConfigError');
    exit;
  end;
  if ServiceStartType = ServiceDisabled then begin
    ReleaseSessionGuard;
    Result := CustomMessage('ServiceRunningDisabled');
    exit;
  end;
  Started := GetTickCount64;
  Code := RunSC('stop', Output);
  if (Code <> 0) and (Code <> 1062) then begin
    ReleaseSessionGuard;
    Result := CustomMessage('ServiceStopError');
    exit;
  end;
  RestoreOnAbort := Code = 0;
  while GetTickCount64 - Started < 45000 do begin
    if ServiceState = ServiceStopped then exit;
    Sleep(200);
  end;
  while GetTickCount64 - Started < 45000 + 15000 do begin
    State := ServiceState;
    if State = ServiceStopped then exit;
    if State <> ServiceStopPending then break;
    Sleep(200);
  end;
  ReleaseSessionGuard;
  Result := CustomMessage('ServiceStopTimeout');
  { Restart Manager handles graceful GUI shutdown via CloseApplications. }
end;

function ShouldStartService: Boolean;
begin
  Result := True;
end;

procedure ManageService(Action: String);
var
  Code: Integer;
  Params: String;
begin
  if Action = 'service-install' then begin
    if ServiceWasInstalledBeforeUpgrade then
      Params := Action + ' ' + ServiceArgs + ' --preserve-start-type'
    else
      Params := Action + ' --state-dir ' + QuotedPath(StateDir) + ' --start-type auto';
    if ShouldStartService then
      Params := Params + ' --start';
  end else begin
    Params := Action + ' --state-dir ' + QuotedPath(StateDir);
    if SASJournal <> '' then
      Params := Params + ' --sas-journal ' + QuotedPath(SASJournal);
  end;
  if not Exec(ExpandConstant('{app}\landremote.exe'), Params, ExpandConstant('{app}'),
      SW_HIDE, ewWaitUntilTerminated, Code) or (Code <> 0) then begin
    if (Action = 'service-uninstall') and UninstallSilent then begin
      Log(FmtMessage(CustomMessage('ServiceActionError'), [Action]));
      Abort;
    end;
    RaiseException(FmtMessage(CustomMessage('ServiceActionError'), [Action]));
  end;
end;

function WaitForWorker: Boolean;
var
  Code, Attempt, TimeoutMs: Integer;
  Started: Int64;
  Probe: String;
begin
  Result := False;
  Probe := 'service-wait-ready --state-dir ' + QuotedPath(StateDir);
  Started := GetTickCount64;
  if not ExecAsOriginalUser(ExpandConstant('{app}\landremote.exe'), Probe + ' --timeout 15s',
      ExpandConstant('{app}'), SW_HIDE, ewWaitUntilTerminated, Code) then exit;
  Result := Code = 0;
  { Older CLI builds reject timeouts over five seconds. Retry only within
    the original budget, allowing for time spent launching each process. }
  for Attempt := 1 to 3 do begin
    TimeoutMs := 15000 - (GetTickCount64 - Started);
    if Result or (TimeoutMs <= 0) then exit;
    if TimeoutMs > 5000 then TimeoutMs := 5000;
    if not ExecAsOriginalUser(ExpandConstant('{app}\landremote.exe'), Probe + ' --timeout ' + IntToStr(TimeoutMs) + 'ms',
        ExpandConstant('{app}'), SW_HIDE, ewWaitUntilTerminated, Code) then exit;
    Result := Code = 0;
  end;
end;

function RunUninstallCleanup(const Params: String; var Code: Integer): Boolean;
var
  Exe: String;
begin
  Code := -1;
#ifdef B2Channel
  Exe := ExpandConstant('{app}\b2-setup.exe');
#else
  Exe := ExpandConstant('{app}\landremote.exe');
#endif
  if not FileExists(Exe) then begin
    Result := False;
    exit;
  end;
  Result := Exec(Exe, 'uninstall-cleanup ' + Params, ExpandConstant('{app}'),
    SW_HIDE, ewWaitUntilTerminated, Code);
end;

procedure CurStepChanged(CurStep: TSetupStep);
var
  Code: Integer;
begin
  if CurStep = ssPostInstall then begin
#ifdef B2Channel
    if not CheckAudioInstall('staged') then
      RaiseException(CustomMessage('AudioRecoveryRequired'));
#else
    CheckAudioRelaunch;
    ReleaseSessionGuard;
#endif
    if (not RunUninstallCleanup('--action setup-firewall --app-dir ' +
        QuotedPath(ExpandConstant('{app}')), Code)) or (Code <> 0) then
      Log(Format('LandRemote firewall setup returned %d', [Code]));
#ifdef B2Channel
    B2Failed := not RunB2Setup('commit');
    if B2Failed then RaiseException(CustomMessage('B2Recovery'));
    CheckAudioRelaunch;
    { The supervisor performs its own interactive probe after the handoff. }
    if not IsSupervisedUpdate and (ServiceState = ServiceRunning) then
      if not ExecAsOriginalUser(ExpandConstant('{app}\b2-setup.exe'), 'wait-ready',
          ExpandConstant('{app}'), SW_HIDE, ewWaitUntilTerminated, Code) or (Code <> 0) then
        Log(CustomMessage('WorkerNotReady'));
#else
    ManageService('service-install');
    if ServiceState <> ServiceRunning then
      RaiseException(FmtMessage(CustomMessage('ServiceActionError'), ['service-start']));
    { The supervisor checks readiness as the actual interactive user
      after releasing byte 1. A slow worker must not suppress /RELAUNCH. }
    if not IsSupervisedUpdate then
      if not WaitForWorker then
        Log(CustomMessage('WorkerNotReady'));
    RestoreOnAbort := False;
#endif
    if ShouldSilentRelaunch then begin
      CheckAudioRelaunch;
      if not ExecAsOriginalUser(ExpandConstant('{app}\landremote-qt.exe'), '',
          ExpandConstant('{app}'), SW_SHOWNORMAL, ewNoWait, Code) then
        Log(Format('LandRemote relaunch failed (%d)', [Code]));
    end;
  end;
end;

procedure DeinitializeSetup;
var
  Output: TExecOutput;
  CurrentPath: String;
begin
  ReleaseSessionGuard;
  if RestoreOnAbort and RegQueryStringValue(HKLM, 'SYSTEM\CurrentControlSet\Services\' + ServiceName,
      'ImagePath', CurrentPath) and (CurrentPath = PreviousImagePath) then
    if CheckAudioInstall('recover') then
      if ServiceState = ServiceStopped then RunSC('start', Output);
end;

procedure AbortUninstall(const Message: String);
begin
  Log('Uninstall aborted: ' + Message);
  if UninstallSilent then
    Abort
  else
    RaiseException(Message);
end;

function CheckAppRunningState(IgnoreServicePID: Boolean): Integer;
var
  Code: Integer;
  Params: String;
begin
  if not FileExists(ExpandConstant('{app}\landremote.exe')) then begin
    if FileExists(ExpandConstant('{app}\landremote-qt.exe')) then
      Result := UninstallCheckFailed
    else
      Result := UninstallCheckClear;
    exit;
  end;
  Params := '--action check-running --app-dir ' + QuotedPath(ExpandConstant('{app}'));
  if IgnoreServicePID then
    Params := Params + ' --ignore-service-pid';
  if not RunUninstallCleanup(Params, Code) then begin
    Log('LandRemote process check failed to execute.');
    Result := UninstallCheckFailed;
    exit;
  end;
  if Code = 0 then
    Result := UninstallCheckClear
  else if Code = UninstallExitBusy then
    Result := UninstallCheckBusy
  else begin
    Log(Format('LandRemote process check returned unexpected code %d', [Code]));
    Result := UninstallCheckFailed;
  end;
end;

function WaitForAppProcessesExit(TimeoutMs: Integer): Integer;
var
  Started: Int64;
begin
  Started := GetTickCount64;
  Result := CheckAppRunningState(False);
  while (Result = UninstallCheckBusy) and (GetTickCount64 - Started < TimeoutMs) do begin
    Sleep(150);
    Result := CheckAppRunningState(False);
  end;
end;

function EnsureAppClosedForUninstall(IgnoreServicePID: Boolean): Boolean;
var
  CheckState, Choice: Integer;
begin
  Result := True;
  while True do begin
    CheckState := CheckAppRunningState(IgnoreServicePID);
    if CheckState = UninstallCheckClear then exit;
    if CheckState = UninstallCheckFailed then begin
      Log('Uninstall aborted because running-process verification failed.');
      if not UninstallSilent then
        SuppressibleMsgBox(CustomMessage('UninstallCheckFailed'), mbError, MB_OK, IDOK);
      Result := False;
      exit;
    end;
    if UninstallSilent then begin
      Log('Silent uninstall aborted because LandRemote processes are still running.');
      Result := False;
      exit;
    end;
    Choice := SuppressibleMsgBox(CustomMessage('UninstallAppRunning'), mbConfirmation,
      MB_RETRYCANCEL, IDCANCEL);
    if Choice <> IDRETRY then begin
      Result := False;
      exit;
    end;
    Sleep(250);
  end;
end;

#ifdef B2Channel
function InitializeUninstall: Boolean;
var
  Code: Integer;
begin
  Result := EnsureAppClosedForUninstall(True);
  if not Result then exit;
  { No service changes before the user confirms removal. }
  Result := Exec(ExpandConstant('{app}\b2-setup.exe'), 'check-uninstall',
    ExpandConstant('{app}'), SW_HIDE, ewWaitUntilTerminated, Code) and (Code = 0);
  if not Result then SuppressibleMsgBox(CustomMessage('B2Recovery'), mbError, MB_OK, IDOK);
end;
#else
function InitializeUninstall: Boolean;
begin
  Result := EnsureAppClosedForUninstall(True);
end;
#endif

function HasLocalDataToPurge(const TargetStateDir: String): Boolean;
var
  Code: Integer;
  Params: String;
begin
  Params := '--action has-data --app-dir ' + QuotedPath(ExpandConstant('{app}')) +
    ' --state-dir ' + QuotedPath(TargetStateDir);
  Result := RunUninstallCleanup(Params, Code) and (Code = 0);
end;

function ShouldPurgeUserData(const TargetStateDir: String): Boolean;
var
  KeepButton, PurgeButton, PromptText: String;
begin
  if HasSetupSwitch('/PURGEDATA') then begin
    Result := True;
    exit;
  end;
  Result := False;
  if UninstallSilent then exit;
  if not HasLocalDataToPurge(TargetStateDir) then exit;
  KeepButton := CustomMessage('UninstallKeepDataTitle') + #13#10 + CustomMessage('UninstallKeepDataNote');
  PurgeButton := CustomMessage('UninstallPurgeDataTitle') + #13#10 + CustomMessage('UninstallPurgeDataNote');
  PromptText := FmtMessage(CustomMessage('UninstallPurgeText'), [GetUserNameString]);
  Result := SuppressibleTaskDialogMsgBox(CustomMessage('UninstallPurgeInstruction'),
    PromptText, mbConfirmation,
    MB_YESNO, [KeepButton, PurgeButton], 0, IDYES) = IDNO;
end;

procedure CurUninstallStepChanged(CurUninstallStep: TUninstallStep);
var
  State, CheckState, Code: Integer;
  Params: String;
begin
  if CurUninstallStep = usUninstall then begin
#ifdef B2Channel
    StateDir := ExpandConstant('{commonappdata}\LandRemote');
    SASJournal := '';
    if not Exec(ExpandConstant('{app}\b2-setup.exe'), 'uninstall',
        ExpandConstant('{app}'), SW_HIDE, ewWaitUntilTerminated, Code) or (Code <> 0) then
      RaiseException(CustomMessage('B2Recovery'));
#else
    State := ServiceState;
    if State = 0 then begin
      StateDir := ExpandConstant('{commonappdata}\LandRemote');
      SASJournal := '';
    end else begin
      if (State < 0) or not ReadServicePaths then
        AbortUninstall(CustomMessage('ServiceUninstallConfigError'));
      if (SASJournal <> '') or
          (CompareText(StateDir, ExpandConstant('{commonappdata}\LandRemote')) <> 0) then begin
        Params := '--action record-recovery --app-dir ' + QuotedPath(ExpandConstant('{app}')) +
          ' --state-dir ' + QuotedPath(StateDir);
        if SASJournal <> '' then
          Params := Params + ' --sas-journal ' + QuotedPath(SASJournal);
        if (not RunUninstallCleanup(Params, Code)) or (Code <> 0) then
          AbortUninstall(CustomMessage('ServiceUninstallConfigError'));
      end;
      ManageService('service-uninstall');
    end;
#endif
    CheckState := WaitForAppProcessesExit(5000);
    if CheckState = UninstallCheckFailed then
      AbortUninstall(CustomMessage('UninstallCheckFailed'))
    else if CheckState <> UninstallCheckClear then begin
      if not EnsureAppClosedForUninstall(False) then
        AbortUninstall(CustomMessage('UninstallAppRunning'));
    end;
    if FileExists(ExpandConstant('{app}\landremote.exe')) then begin
      if not RunUninstallCleanup('--action cleanup-autostart --app-dir ' +
          QuotedPath(ExpandConstant('{app}')), Code) or (Code <> 0) then
        Log(Format('LandRemote autostart cleanup returned %d', [Code]));
      if (not RunUninstallCleanup('--action cleanup-firewall --app-dir ' +
          QuotedPath(ExpandConstant('{app}')), Code)) or (Code <> 0) then
        Log(Format('LandRemote firewall cleanup returned %d', [Code]));
      Params := '--action cleanup-data --app-dir ' + QuotedPath(ExpandConstant('{app}')) +
        ' --state-dir ' + QuotedPath(StateDir);
      if SASJournal <> '' then
        Params := Params + ' --sas-journal ' + QuotedPath(SASJournal);
      if ShouldPurgeUserData(StateDir) then
        Params := Params + ' --purge';
      if (not RunUninstallCleanup(Params, Code)) or (Code <> 0) then begin
        Log(Format('LandRemote uninstall data cleanup returned %d', [Code]));
        if not UninstallSilent then
          SuppressibleMsgBox(CustomMessage('UninstallPurgeIncomplete'), mbInformation, MB_OK, IDOK);
      end;
    end;
  end;
end;
