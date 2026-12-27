; Compile with tools/build-installer.ps1 (Inno Setup 6.5+).
[Setup]
AppId={{B8F3A4D2-7E51-4C9A-9D3E-1F6B8C2A4E70}
AppName=LandRemote
AppVersion={#MyAppVersion}
ShowLanguageDialog=yes
UsePreviousLanguage=yes
SetupIconFile=..\..\desktop\qt\landremote.ico
ArchitecturesAllowed=x64compatible
ArchitecturesInstallIn64BitMode=x64compatible
PrivilegesRequired=admin
; Only an interactive or standalone install may change the Setup account's
; HKCU. A supervised upgrade can be authorized by a different administrator.
UsedUserAreasWarning=no
DefaultDirName={autopf}\LandRemote
DefaultGroupName=LandRemote
UsePreviousTasks=yes
CloseApplications=yes
; PrepareToInstall stops LandRemoteService. On WM_ENDSESSION, landremote-qt.exe
; synchronously shuts down and reaps its CREATE_NO_WINDOW landremote.exe desktop-bridge.
; Listing that windowless child separately made Restart Manager fail its first pass.
CloseApplicationsFilter=landremote-qt.exe
RestartApplications=no
OutputDir={#OutputDir}
OutputBaseFilename=LandRemote-Setup-{#MyAppVersion}-x64
UninstallDisplayIcon={app}\landremote-qt.exe
Compression=lzma2
SolidCompression=yes

[Languages]
Name: "chinesesimplified"; MessagesFile: "Languages\ChineseSimplified.isl"
Name: "english"; MessagesFile: "compiler:Default.isl"

[CustomMessages]
english.TaskDesktopIcon=Create a desktop shortcut
english.TaskAutoStart=Start LandRemote when I sign in to Windows
english.TaskInstallService=Install and start LandRemoteService for lock-screen, UAC, and Ctrl+Alt+Del host control (optional; single-user PCs only)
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
english.ServiceStopTimeout=LandRemoteService did not stop within 15 seconds.
english.ServiceActionError=LandRemote %1 failed. Check the service configuration before continuing.
english.ServiceUninstallConfigError=Cannot read LandRemoteService configuration for uninstall.

[Dirs]
Name: "{commonappdata}\LandRemote"; Permissions: users-modify; Flags: uninsneveruninstall

[Tasks]
Name: "desktopicon"; Description: "{cm:TaskDesktopIcon}"
Name: "autostart"; Description: "{cm:TaskAutoStart}"
Name: "installservice"; Description: "{cm:TaskInstallService}"; Flags: unchecked

[Files]
Source: "{#SourceDir}\*"; DestDir: "{app}"; Flags: ignoreversion recursesubdirs createallsubdirs

[Icons]
Name: "{group}\LandRemote"; Filename: "{app}\landremote-qt.exe"
Name: "{autodesktop}\LandRemote"; Filename: "{app}\landremote-qt.exe"; Tasks: desktopicon; Check: ShouldCreateDesktopIcon

[Registry]
Root: HKCU; Subkey: "Software\Microsoft\Windows\CurrentVersion\Run"; ValueName: "LandRemote"; ValueType: string; ValueData: """{app}\landremote-qt.exe"" --autostart"; Tasks: autostart; Check: not IsSupervisedUpdate; Flags: uninsdeletevalue
Root: HKCU; Subkey: "Software\Microsoft\Windows\CurrentVersion\Run"; ValueName: "LandRemote"; Tasks: not autostart; Check: not IsSupervisedUpdate; Flags: deletevalue

[Run]
Filename: "{app}\landremote-qt.exe"; Description: "{cm:LaunchAfterInstall}"; Check: not IsSupervisedUpdate; Flags: postinstall nowait skipifsilent runasoriginaluser

[Code]
const
  UninstallKey = 'Software\Microsoft\Windows\CurrentVersion\Uninstall\{B8F3A4D2-7E51-4C9A-9D3E-1F6B8C2A4E70}_is1';
  ServiceName = 'LandRemoteService';
  ServiceMissing = 1060;
  ServiceStopped = 1;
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

type
  { Inno Setup 6 runs as Win32 even in x64 install mode. OVERLAPPED has
    five 4-byte fields at offsets 0, 4, 8, 12 and 16. }
  TOverlapped = record
    Internal, InternalHigh: DWORD_PTR;
    Offset, OffsetHigh: DWORD;
    hEvent: THandle;
  end;

var
  DesktopTaskResetOnUpgrade: Boolean;
  ServiceWasInstalledBeforeUpgrade, WasRunning, RestoreOnAbort: Boolean;
  StateDir, SASJournal, ServiceArgs: String;
  SessionGuard: THandle;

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

function IsUpgrade: Boolean;
begin
  Result := RegKeyExists(HKLM, UninstallKey) or RegKeyExists(HKCU, UninstallKey);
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

{ Read the arguments written by the Go service CLI. Only paths used by Setup
  are decoded. Keep the original argument string for service-install, including
  quotes, explicit false switches and the absence of --allow-temp-sas. }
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

function ReadServicePaths: Boolean;
var
  P: Integer;
  Command, Flag, Value: String;
begin
  Result := False;
  { sc.exe output can lose Unicode characters in paths. }
  if not RegQueryStringValue(HKLM, 'SYSTEM\CurrentControlSet\Services\' + ServiceName,
      'ImagePath', Command) then exit;
  Command := Trim(Command);
  if NextServiceArgument(Command) = '' then exit;
  if NextServiceArgument(Command) <> 'service-run' then exit;
  ServiceArgs := Command;
  StateDir := ExpandConstant('{commonappdata}\LandRemote');
  SASJournal := '';
  while Command <> '' do begin
    Flag := NextServiceArgument(Command);
    if (Copy(Flag, 1, 1) = '-') and (Copy(Flag, 2, 1) <> '-') then Flag := '-' + Flag;
    P := Pos('=', Flag);
    if P > 0 then begin
      Value := Copy(Flag, P + 1, Length(Flag));
      Flag := Copy(Flag, 1, P - 1);
    end;
    if (Flag = '--redact') or (Flag = '--allow-temp-sas') then continue;
    if P = 0 then Value := NextServiceArgument(Command);
    if Value = '' then RaiseException(CustomMessage('InvalidServicePath'));
    if Flag = '--state-dir' then StateDir := Value
    else if Flag = '--sas-journal' then SASJournal := Value
    else if Flag = '--service-name' then begin
      if CompareText(Value, ServiceName) <> 0 then exit;
    end else if (Flag <> '--worker') and (Flag <> '--signal') and
        (Flag <> '--cert-pin') and (Flag <> '--token-file') and (Flag <> '--host-log') then
      exit;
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

function PrepareToInstall(var NeedsRestart: Boolean): String;
var
  State, Code: Integer;
  ServiceStartType: DWORD;
  Started: Int64;
  Output: TExecOutput;
begin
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
  WasRunning := True;
  Started := GetTickCount64;
  Code := RunSC('stop', Output);
  if (Code <> 0) and (Code <> 1062) then begin
    ReleaseSessionGuard;
    Result := CustomMessage('ServiceStopError');
    exit;
  end;
  RestoreOnAbort := True;
  while GetTickCount64 - Started < 15000 do begin
    if ServiceState = ServiceStopped then exit;
    Sleep(200);
  end;
  ReleaseSessionGuard;
  Result := CustomMessage('ServiceStopTimeout');
  { Restart Manager handles graceful GUI shutdown via CloseApplications. }
end;

function QuotedPath(Path: String): String;
begin
  if Copy(Path, Length(Path), 1) = '\' then Path := Path + '\';
  Result := '"' + Path + '"';
end;

function ShouldStartService: Boolean;
begin
  if ServiceWasInstalledBeforeUpgrade then
    Result := WasRunning
  else
    Result := not IsSupervisedUpdate and WizardIsTaskSelected('installservice');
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
      Params := Action + ' --state-dir ' + QuotedPath(StateDir) + ' --allow-temp-sas --start-type auto';
    if ShouldStartService then
      Params := Params + ' --start';
  end else begin
    Params := Action + ' --state-dir ' + QuotedPath(StateDir);
    if SASJournal <> '' then
      Params := Params + ' --sas-journal ' + QuotedPath(SASJournal);
  end;
  if not Exec(ExpandConstant('{app}\landremote.exe'), Params, ExpandConstant('{app}'),
      SW_HIDE, ewWaitUntilTerminated, Code) or (Code <> 0) then
    RaiseException(FmtMessage(CustomMessage('ServiceActionError'), [Action]));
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

procedure CurStepChanged(CurStep: TSetupStep);
var
  Code: Integer;
begin
  if CurStep = ssPostInstall then begin
    ReleaseSessionGuard;
    if ServiceWasInstalledBeforeUpgrade or
        (not IsSupervisedUpdate and WizardIsTaskSelected('installservice')) then begin
      ManageService('service-install');
      if ShouldStartService then begin
        if ServiceState <> ServiceRunning then
          RaiseException(FmtMessage(CustomMessage('ServiceActionError'), ['service-start']));
        { The supervisor checks readiness as the actual interactive user
          after releasing byte 1. A slow worker must not suppress /RELAUNCH. }
        if not IsSupervisedUpdate then
          if not WaitForWorker then
            Log(CustomMessage('WorkerNotReady'));
      end;
    end;
    RestoreOnAbort := False;
    if ShouldSilentRelaunch then begin
      if not ExecAsOriginalUser(ExpandConstant('{app}\landremote-qt.exe'), '',
          ExpandConstant('{app}'), SW_SHOWNORMAL, ewNoWait, Code) then
        Log(Format('LandRemote relaunch failed (%d)', [Code]));
    end;
  end;
end;

procedure DeinitializeSetup;
var
  Output: TExecOutput;
begin
  ReleaseSessionGuard;
  if RestoreOnAbort then
    if ServiceState = ServiceStopped then RunSC('start', Output);
end;

procedure CurUninstallStepChanged(CurUninstallStep: TUninstallStep);
var
  State: Integer;
begin
  if CurUninstallStep = usUninstall then begin
    State := ServiceState;
    if State = 0 then exit;
    if (State < 0) or not ReadServicePaths then
      RaiseException(CustomMessage('ServiceUninstallConfigError'));
    ManageService('service-uninstall');
  end;
end;
