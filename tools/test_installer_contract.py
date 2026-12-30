"""Offline checks for the Windows release and silent upgrade contract."""
from pathlib import Path
import base64
import json
import re
import shutil
import subprocess
import unittest


TOOLS = Path(__file__).resolve().parent
ROOT = TOOLS.parent
POWERSHELL = shutil.which('powershell.exe') or shutil.which('pwsh')
VERSION = '0.3.5'


def installer_source(b2):
    """Read the selected channel of the Inno script, including its Pascal code."""
    lines = []
    active = [True]
    for line in (TOOLS / 'installer/LandRemote.iss').read_text(encoding='utf-8-sig').splitlines():
        if line in ('#ifdef B2Channel', '#ifndef B2Channel'):
            active.append(b2 == line.startswith('#ifdef'))
        elif line == '#else':
            active[-1] = not active[-1]
        elif line == '#endif':
            active.pop()
        elif all(active):
            lines.append(line)
    if active != [True]:
        raise ValueError('Unbalanced Inno channel directives')
    return '\n'.join(lines)


ISS = installer_source(False)
CODE = ISS.split('[Code]', 1)[1]


def section(name):
    return [line.strip() for line in ISS.split(f'[{name}]', 1)[1].split('\n[', 1)[0].splitlines()
            if line.strip() and not line.lstrip().startswith(';')]


class InstallerContract(unittest.TestCase):
    def assert_order(self, source, *steps):
        cursor = 0
        for step in steps:
            index = source.find(step, cursor)
            self.assertGreaterEqual(index, 0, f'Missing or out of order: {step}')
            cursor = index + len(step)

    def test_restart_manager(self):
        setup = dict(line.split('=', 1) for line in section('Setup'))
        self.assertNotRegex(ISS, r'(?im)^\s*AppMutex\s*=')
        self.assertEqual(setup['CloseApplications'], 'yes')
        self.assertEqual(setup['CloseApplicationsFilter'], 'landremote-qt.exe')
        self.assertEqual(setup['RestartApplications'], 'no')
        self.assertIn("WizardSilent and not IsSupervisedUpdate and HasSetupSwitch('/RELAUNCH')", CODE)

    def test_audio_release_and_recovery_share_capabilities(self):
        source = (ROOT / 'cmd/landremote/update_install_windows.go').read_text(encoding='utf-8')
        capabilities = ('hostAudioPolicyV1,hostAudioRevocationV1,audioDuplexLeaseV1,'
                        'hostAudioStatusV1,safeAudioRecoveryV1')
        self.assertIn(f'#define AudioCapabilities "{capabilities}"', ISS)
        self.assertIn(f'const hostAudioCapabilities = "{capabilities}"', source)
        self.assertIn('VersionInfoDescription=LandRemote Setup K1', section('Setup'))
        b2 = installer_source(True)
        self.assertIn('#define ManagerHash "-"', ISS)
        for role, image in [('Host', 'landremote'), ('Qt', 'landremote-qt'),
                            ('Helper', 'landremote-update'), ('Manager', 'landremote-service')]:
            self.assertIn(f'#define {role}Hash LowerCase(GetSHA256OfFile(SourceDir + "\\{image}.exe"))', b2 if role == "Manager" else ISS)
        self.assertIn('GetSHA256OfString(AudioCapabilities + "|" + MyAppVersion + "|" + HostHash + "|" + '
                      'QtHash + "|" + HelperHash + "|" + ManagerHash)', ISS)
        self.assertIn('Source: "{srcexe}"; DestDir: "{app}"; '
                      'DestName: "LandRemote-recovery-{#HostHash}-{code:AudioSetupHash}.exe"; '
                      'Flags: external ignoreversion; Check: ShouldCopyAudioSetup', section('Files'))
        self.assertIn("LowerCase(GetSHA256OfFile(ExpandConstant('{srcexe}')))", CODE)
        self.assertIn('audioMaintenanceReady(ctx)', source)
        self.assert_order(source, 'func checkAudioUpdatePair(', 'cacheDirectory(parent, false)', 'cacheHandle(path,',
                          'verifyInstaller(', 'readAudioSetup(',
                          'installedAudioRelease(', 'audioRollbackAllowed(')

    def test_audio_floor_guards_stop_restore_and_relaunch(self):
        managed = installer_source(True).split('[Code]', 1)[1]
        self.assert_order(managed, "if CurStep = ssPostInstall then begin", "if not CheckAudioInstall('staged')",
                          "RaiseException(CustomMessage('AudioRecoveryRequired'))", "RunB2Setup('commit')",
                          "if B2Failed then RaiseException", 'CheckAudioRelaunch;', 'if ShouldSilentRelaunch then')
        verifier = CODE.split('function CheckAudioInstall', 1)[1].split('procedure CheckAudioRelaunch', 1)[0]
        self.assert_order(verifier, "ExtractTemporaryFile('audio-install-check.exe')",
                          "GetSHA256OfFile(Verifier), '{#HostHash}'", "'audio-install-check ' + Phase",
                          "'{srcexe}'", '{#HostHash} {#QtHash} {#HelperHash} {#ManagerHash}',
                          'Exec(Verifier, Params', 'ewWaitUntilTerminated', 'Code = 0')
        self.assert_order(CODE, 'procedure CheckAudioRelaunch;', "if not CheckAudioInstall('installed')",
                          "RaiseException(CustomMessage('AudioRecoveryRequired'))",
                          'function PrepareToInstall', "if not CheckAudioInstall('prepare')",
                          "Result := CustomMessage('AudioRecoveryRequired');", 'exit;',
                          'Result := AcquireSessionGuard;', "RunSC('stop'",
                          'if CurStep = ssPostInstall then begin', 'CheckAudioRelaunch;',
                          "ManageService('service-install')", 'if ShouldSilentRelaunch then begin',
                          'CheckAudioRelaunch;', 'ExecAsOriginalUser(', r'{app}\landremote-qt.exe',
                          'procedure DeinitializeSetup;', 'if RestoreOnAbort and RegQueryStringValue', 'CurrentPath = PreviousImagePath',
                          "if CheckAudioInstall('recover') then", "RunSC('start'")
        self.assertIn('BeforeInstall: CheckAudioRelaunch;', section('Run')[0])

    def test_running_disabled_service_is_never_stopped(self):
        prepare = CODE.split('function PrepareToInstall', 1)[1].split('function QuotedPath', 1)[0]
        self.assertIn('ServiceDisabled = 4;', CODE)
        self.assertEqual(prepare.count("RunSC('stop'"), 1)
        self.assert_order(prepare, 'if State <> ServiceRunning then exit;',
                          "if not RegQueryDWordValue(HKLM, 'SYSTEM\\CurrentControlSet\\Services\\' + ServiceName",
                          "'Start', ServiceStartType)", 'ReleaseSessionGuard;',
                          "Result := CustomMessage('ServiceConfigError');", 'exit;',
                          'if ServiceStartType = ServiceDisabled then begin', 'ReleaseSessionGuard;',
                          "Result := CustomMessage('ServiceRunningDisabled');", 'exit;',
                          "RunSC('stop'")

    def test_upgrade_preserves_service_arguments(self):
        paths = CODE.split('function ReadServicePaths', 1)[1].split('function GetTickCount64', 1)[0]
        # Reconstruct only recognized arguments. Never pass through the SCM tail.
        self.assertNotIn('ServiceArgs := Command', paths)
        self.assert_order(paths, "RegQueryStringValue(HKLM", "'ImagePath', Command)",
                          "NextServiceArgument(Command) <> 'service-run'", "ServiceArgs := '';",
                          "while Command <> '' do", "P := Pos('=', Flag);",
                          "if Pos('|' + Flag + '|', Seen) <> 0 then exit;",
                          "(Flag = '--redact') or (Flag = '--allow-temp-sas') then begin",
                          "if P = 0 then Value := 'true';",
                          "if (Value <> 'true') and (Value <> 'false') then exit;",
                          "Flag + '=' + Value;", "continue;",
                          'if P = 0 then Value := NextServiceArgument(Command);',
                          "if Flag = '--state-dir' then StateDir := Value",
                          "if Flag = '--sas-journal' then SASJournal := Value",
                          "if Flag = '--service-name' then", "CompareText(Value, ServiceName)",
                          "Flag + '=' + QuotedPath(Value);")
        for flag in ('--host-log', '--signal', '--cert-pin', '--token-file', '--worker'):
            self.assertIn(f"(Flag <> '{flag}')", paths)
        prepare = CODE.split('function PrepareToInstall', 1)[1].split('function QuotedPath', 1)[0]
        self.assert_order(prepare, 'State := ServiceState;', 'ServiceWasInstalledBeforeUpgrade := State <> 0;',
                          'if State = 0 then', "ServiceArgs := '';", 'else if not ReadServicePaths',
                          'if State <> ServiceRunning then exit;', "RunSC('stop'")
        manage = CODE.split('procedure ManageService', 1)[1].split('function WaitForWorker', 1)[0]
        self.assert_order(manage, "if Action = 'service-install' then begin",
                          'if ServiceWasInstalledBeforeUpgrade then', "Params := Action + ' ' + ServiceArgs",
                          "+ ' --preserve-start-type'", "else",
                          "QuotedPath(StateDir) + ' --start-type auto';",
                          "if ShouldStartService then", "Params := Params + ' --start';", 'end else begin',
                          "Params := Action + ' --state-dir ' + QuotedPath(StateDir);",
                          "Params := Params + ' --sas-journal ' + QuotedPath(SASJournal);")
        self.assertNotIn('--allow-temp-sas', manage)
        self.assertEqual(manage.count('ServiceArgs'), 1)
        self.assertEqual(manage.count('--start-type'), 1)
        self.assertEqual(manage.count("' --start'"), 1)
        start = CODE.split('function ShouldStartService: Boolean;', 1)[1].split('end;', 1)[0]
        self.assertEqual(' '.join(start.split()), 'begin Result := True;')

    def test_run_and_autostart(self):
        entries = [line for line in section('Registry') if line.startswith('Root: HKCU;')]
        self.assertCountEqual([entry.split('Tasks: ')[1].split(';')[0] for entry in entries],
                              ['autostart', 'not autostart'])
        for entry in entries:
            self.assertIn(r'Subkey: "Software\Microsoft\Windows\CurrentVersion\Run"; ValueName: "LandRemote";', entry)
            self.assertIn("Check: not IsSupervisedUpdate;", entry)
        self.assertIn('Flags: deletevalue', next(entry for entry in entries if 'Tasks: not autostart;' in entry))
        run = section('Run')
        self.assertEqual(len(run), 1)
        self.assertIn(r'Filename: "{app}\landremote-qt.exe"', run[0])
        for flag in ('postinstall', 'skipifsilent', 'runasoriginaluser'):
            self.assertIn(flag, run[0].split('Flags:')[1].split())
        self.assertIn(r'ValueData: """{app}\landremote-qt.exe"" --autostart"; Tasks: autostart',
                      next(entry for entry in entries if 'ValueData:' in entry))

    def test_lock_abi_and_range(self):
        for name in ('CreateFileW', 'LockFileEx', 'UnlockFileEx', 'CloseHandle'):
            self.assertIn(f"external '{name}@kernel32.dll stdcall'", CODE)
        self.assertIn('function CreateFileW(FileName: String;', CODE)
        self.assertEqual(CODE.count('var Overlapped: TOverlapped): BOOL;'), 2)
        fields = CODE.split('TOverlapped = record', 1)[1].split('end;', 1)[0]
        self.assertEqual(' '.join(fields.split()),
                         'Internal, InternalHigh: DWORD_PTR; Offset, OffsetHigh: DWORD; hEvent: THandle;')
        for field in ('Internal', 'InternalHigh', 'Offset', 'OffsetHigh', 'hEvent'):
            self.assertIn(f'Ov.{field} := 0;', CODE)
        for constant, value in (('GENERIC_READ', '$80000000'), ('GENERIC_WRITE', '$40000000'),
                                ('FILE_SHARE_READ', 1), ('FILE_SHARE_WRITE', 2), ('OPEN_ALWAYS', 4),
                                ('LOCKFILE_FAIL_IMMEDIATELY', 1), ('LOCKFILE_EXCLUSIVE_LOCK', 2),
                                ('ERROR_SHARING_VIOLATION', 32), ('ERROR_LOCK_VIOLATION', 33)):
            self.assertIn(f'{constant} = {value};', CODE)
        guard = CODE.split('function AcquireSessionGuard', 1)[1].split('\nend;', 1)[0]
        self.assertIn("CreateFileW(AddBackslash(StateDir) + 'session-activity.lock', "
                      "GENERIC_READ or GENERIC_WRITE, FILE_SHARE_READ or FILE_SHARE_WRITE, "
                      "0, Creation, Attributes, 0)", ' '.join(guard.split()))
        self.assert_order(guard, 'ZeroOverlapped(Ov)',
                          'LockFileEx(H, LOCKFILE_FAIL_IMMEDIATELY or LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, Ov)',
                          'SessionGuard := H;', "Result := '';", 'exit;')
        release = CODE.split('procedure ReleaseSessionGuard', 1)[1].split('function AcquireSessionGuard', 1)[0]
        self.assert_order(release, 'if SessionGuard = 0 then exit;', 'ZeroOverlapped(Ov)',
                          'UnlockFileEx(SessionGuard, 0, 1, 0, Ov)', 'CloseHandle(SessionGuard)', 'SessionGuard := 0')

    def test_guard_handoff_and_errors(self):
        guard = CODE.split('function AcquireSessionGuard', 1)[1].split('\nend;', 1)[0]
        self.assert_order(guard, "Result := CustomMessage('SessionGuardError')",
                          'if not DirExists(StateDir)', 'if not ForceDirectories(StateDir) then exit;',
                          'Creation := OPEN_ALWAYS;', 'Attributes := FILE_ATTRIBUTE_NORMAL;',
                          'if WizardSilent then TimeoutMs := 8000 else TimeoutMs := 2000;',
                          'Started := GetTickCount64;', 'repeat', 'CreateFileW(', 'if H = THandle(-1)',
                          'ErrorCode := DLLGetLastError', 'LockFileEx(', 'ErrorCode := DLLGetLastError;',
                          'CloseHandle(H);', '(ErrorCode <> ERROR_LOCK_VIOLATION) and '
                          '(ErrorCode <> ERROR_SHARING_VIOLATION)', 'exit;', 'Sleep(100);',
                          'until GetTickCount64 - Started >= TimeoutMs;',
                          "Result := CustomMessage('ActiveSessionBlocked')")
        self.assertEqual(guard.count("Result := '';"), 1)

    def test_supervised_standalone_uses_existing_lock_and_installs_service(self):
        guard = CODE.split('function AcquireSessionGuard', 1)[1].split('\nend;', 1)[0]
        self.assert_order(guard, 'if IsSupervisedUpdate and not ServiceWasInstalledBeforeUpgrade then',
                          "StateDir := GetEnv('LANDREMOTE_UPDATE_STATE_DIR');",
                          'GetDriveTypeW(Copy(StateDir, 1, 3))', 'ExpandFileName(StateDir) <> StateDir',
                          'not DirExists(StateDir)', 'Creation := OPEN_EXISTING;',
                          'Attributes := FILE_FLAG_OPEN_REPARSE_POINT;', 'end else begin', 'ForceDirectories(')
        post = CODE.split('procedure CurStepChanged', 1)[1].split('procedure DeinitializeSetup', 1)[0]
        self.assertEqual(post.count("ManageService('service-install')"), 1)
        self.assertIn("Log(Format('LandRemote firewall setup returned %d', [Code])); "
                      "ManageService('service-install'); if ServiceState <> ServiceRunning then "
                      "RaiseException(FmtMessage(CustomMessage('ServiceActionError'), ['service-start']));",
                      ' '.join(post.split()))
        self.assertNotRegex(post, 'ServiceWasInstalledBeforeUpgrade|ShouldStartService|WizardIsTaskSelected')

    def test_guard_before_stop_and_abort_recovery(self):
        prepare = CODE.split('function PrepareToInstall', 1)[1].split('function QuotedPath', 1)[0]
        self.assertEqual(CODE.count("RunSC('stop'"), 1)
        self.assert_order(prepare, 'State := ServiceState;', 'if State = 0 then',
                          r"StateDir := ExpandConstant('{commonappdata}\LandRemote')", 'else if not ReadServicePaths',
                          'Result := AcquireSessionGuard;', "if Result <> '' then exit;",
                          'if State <> ServiceRunning then exit;', "RunSC('stop'", 'RestoreOnAbort := Code = 0;',
                          'while GetTickCount64 - Started < 45000 do', 'if ServiceState = ServiceStopped then exit;',
                          'while GetTickCount64 - Started < 45000 + 15000 do',
                          'if State <> ServiceStopPending then break;',
                          "CustomMessage('ServiceStopTimeout')")
        before_stop = prepare.split('Result := AcquireSessionGuard;')[1].split("RunSC('stop'")[0]
        # Only failed startup checks may drop the guard before the stop call.
        continuing = re.sub(r"ReleaseSessionGuard;\s+Result := CustomMessage\('Service(?:ConfigError|RunningDisabled)'\);\s+exit;",
                            "", before_stop)
        self.assertNotIn('ReleaseSessionGuard', continuing)
        abort = CODE.split('procedure DeinitializeSetup', 1)[1].split('procedure CurUninstallStepChanged', 1)[0]
        self.assert_order(abort, 'ReleaseSessionGuard;', 'if RestoreOnAbort and RegQueryStringValue',
                          'CurrentPath = PreviousImagePath',
                          "if ServiceState = ServiceStopped then RunSC('start'")

    def test_first_run_launch_does_not_require_worker(self):
        launch, = section('Run')
        self.assertIn('Check: not IsSupervisedUpdate;', launch)
        self.assertIn('postinstall', launch)
        self.assertIn('skipifsilent', launch)

    def test_supervisor_owns_relaunch_even_with_relaunch_switch(self):
        self.assertIn("Result := HasSetupSwitch('/SUPERVISEDUPDATE');", CODE)
        self.assertIn('Uppercase(ParamStr(I)) = Name', CODE)
        relaunch = CODE.split('function ShouldSilentRelaunch', 1)[1].split('end;', 1)[0]
        self.assertIn("WizardSilent and not IsSupervisedUpdate and HasSetupSwitch('/RELAUNCH')", relaunch)
        self.assertEqual(CODE.count(r"ExecAsOriginalUser(ExpandConstant('{app}\landremote-qt.exe')"), 1)

    def test_worker_probe_uses_gui_user(self):
        self.assertIn('runasoriginaluser', section('Run')[0])
        probe = CODE.split('function WaitForWorker', 1)[1].split('procedure CurStepChanged', 1)[0]
        self.assert_order(probe, "Probe := 'service-wait-ready --state-dir ' + QuotedPath(StateDir);",
                          r"ExecAsOriginalUser(ExpandConstant('{app}\landremote.exe'), Probe + ' --timeout 15s'",
                          'ewWaitUntilTerminated, Code)', 'Result := Code = 0;',
                          'for Attempt := 1 to 3 do', 'TimeoutMs := 15000 - (GetTickCount64 - Started);',
                          'if Result or (TimeoutMs <= 0) then exit;', 'if TimeoutMs > 5000 then TimeoutMs := 5000;',
                          "Probe + ' --timeout ' + IntToStr(TimeoutMs) + 'ms'")

    def test_slow_worker_does_not_suppress_silent_relaunch(self):
        manage = CODE.split('procedure ManageService', 1)[1].split('function WaitForWorker', 1)[0]
        for check in ("' --start'", 'ewWaitUntilTerminated', 'Code <> 0', 'RaiseException'):
            self.assertIn(check, manage)
        post = CODE.split('procedure CurStepChanged', 1)[1].split('procedure DeinitializeSetup', 1)[0]
        self.assertNotRegex(post.split('if not WaitForWorker')[0], 'ShouldSilentRelaunch|WizardSilent')
        self.assert_order(post, 'CurStep = ssPostInstall', 'ReleaseSessionGuard;',
                          "ManageService('service-install')",
                          'ServiceState <> ServiceRunning', 'RaiseException',
                          'if not IsSupervisedUpdate then', "if not WaitForWorker then", "Log(CustomMessage('WorkerNotReady'))",
                          'RestoreOnAbort := False', 'if ShouldSilentRelaunch then',
                          'ExecAsOriginalUser(', r'{app}\landremote-qt.exe')
        self.assertNotRegex(post.split('if not WaitForWorker')[1], r'(?i)\b(exit|RaiseException|abort)\b')

    def test_package_builds_detached_helper(self):
        package = (TOOLS / 'package-qt-windows.ps1').read_text(encoding='utf-8-sig')
        self.assert_order(package, r'"$PSScriptRoot\media-go.ps1"', "'./cmd/landremote'",
                          '$oldCgo = $env:CGO_ENABLED', '$oldGoPath = $env:GOPATH', 'try {',
                          "$env:CGO_ENABLED = '0'", r"$env:GOPATH = Join-Path $root '.local\gopath'",
                          "Invoke-Step $go @('build','-trimpath','-ldflags','-H=windowsgui -s -w','-o',",
                          r'"$stage\landremote-update.exe"', "'./cmd/landremote-update'", '} finally {',
                          '$env:CGO_ENABLED = $oldCgo', '$env:GOPATH = $oldGoPath',
                          "$executables = @(Get-ChildItem -LiteralPath $stage -Recurse -File -Filter '*.exe')",
                          '$executables.Count -ne 3')
        for name in ('landremote.exe', 'landremote-qt.exe', 'landremote-update.exe'):
            self.assertIn(rf'$executables.FullName -notcontains "$stage\{name}"', package)
        self.assert_order(package, "'./cmd/landremote-update'", 'if ($OfficialRelease)',
                          r'if (!(Test-Path -LiteralPath "$stage\landremote-update.exe" -PathType Leaf))', 'throw ',
                          r'& "$stage\landremote-update.exe" --protocol-version | Out-String',
                          '$LASTEXITCODE -ne 0 -or', ".Trim() -cne '2'", 'throw ', 'Compress-Archive')
        self.assertTrue(any(r'Source: "{#SourceDir}\*"; DestDir: "{app}"' in line for line in section('Files')))

    def test_default_update_settings_are_forwarded_to_go(self):
        build = (TOOLS / 'build-installer.ps1').read_text(encoding='utf-8-sig')
        package = (TOOLS / 'package-qt-windows.ps1').read_text(encoding='utf-8-sig')
        for suffix in ('Repo', 'Mirror', 'PublicKey'):
            name = f'DefaultUpdate{suffix}'
            for script in (build, package):
                self.assertIn(f"[string]${name} = ''", script)
            self.assert_order(build, '$package = @{', f'{name} = ${name}', 'package-qt-windows.ps1" @package')
            self.assert_order(package, '$link = "', f'-X main.defaultUpdate{suffix}=${name}',
                              "'-ldflags',$link", "'./cmd/landremote'")
        for switch in ('OfficialRelease', 'DefaultUpdateRepoPublic'):
            for script in (build, package):
                self.assertIn(f'[switch]${switch}', script)
            self.assert_order(build, '$package = @{', f'{switch} = ${switch}', 'package-qt-windows.ps1" @package')
        self.assert_order(package, 'if ($OfficialRelease)', '$DefaultUpdateRepoPublic = $true',
                          '$link = "', 'if ($DefaultUpdateRepoPublic)', '$link +=', '-X main.updateRepoPublicCapability=true',
                          "'-ldflags',$link", "'./cmd/landremote'")
        source = (ROOT / 'cmd/landremote/update_source.go').read_text(encoding='utf-8')
        self.assertIn('var defaultUpdateRepoPublic = updateRepoPublicCapability == "true"', source)

    def test_default_signal_settings_are_forwarded_to_go(self):
        build = (TOOLS / 'build-installer.ps1').read_text(encoding='utf-8-sig')
        package = (TOOLS / 'package-qt-windows.ps1').read_text(encoding='utf-8-sig')
        for name in ('DefaultSignalURL', 'DefaultSignalCertPin', 'DefaultSignalTokenFile'):
            for script in (build, package):
                self.assertIn(f"[string]${name} = ''", script)
            self.assert_order(build, '$package = @{', f'{name} = ${name}', 'package-qt-windows.ps1" @package')
        self.assert_order(package,
                          'if ($DefaultSignalURL) { $link += " -X main.defaultSignalURL=$DefaultSignalURL" }',
                          'if ($DefaultSignalCertPin) { $link += " -X main.defaultSignalCertPin=$DefaultSignalCertPin" }',
                          'if ($defaultSignalToken) { $link += " -X main.defaultSignalToken=$defaultSignalToken" }',
                          "'-ldflags',$link", "'./cmd/landremote'")

    @unittest.skipUnless(POWERSHELL, 'PowerShell is required to exercise default signal validation')
    def test_package_validates_default_signal_settings(self):
        import tempfile
        pin = 'sha256:' + 'aB' * 32
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            tok_ok = tmp_path / 'token.txt'
            tok_ok.write_text('  valid-beta-token-1234  \n', encoding='utf-8')
            tok_empty = tmp_path / 'empty.txt'
            tok_empty.write_text('   \n', encoding='utf-8')
            tok_bad = tmp_path / 'bad.txt'
            tok_bad.write_text('bad token with space', encoding='utf-8')
            cases = [
                ({'DefaultSignalCertPin': pin}, 'require -DefaultSignalURL'),
                ({'DefaultSignalTokenFile': str(tok_ok)}, 'require -DefaultSignalURL'),
                ({'DefaultSignalURL': 'ws://signal.example:8443/v1/ws'}, 'Invalid default signal URL'),
                ({'DefaultSignalURL': 'https://signal.example:8443/v1/ws'}, 'Invalid default signal URL'),
                ({'DefaultSignalURL': 'wss://user:pass@signal.example/v1/ws'}, 'Invalid default signal URL'),
                ({'DefaultSignalURL': 'wss://signal.example/v1/ws?tok=1'}, 'Invalid default signal URL'),
                ({'DefaultSignalURL': 'wss://signal.example:8443/v1/ws', 'DefaultSignalCertPin': 'bad-pin'}, 'Invalid default signal cert pin'),
                ({'DefaultSignalURL': 'wss://signal.example:8443/v1/ws', 'DefaultSignalTokenFile': str(tmp_path / 'missing.txt')}, 'not found'),
                ({'DefaultSignalURL': 'wss://signal.example:8443/v1/ws', 'DefaultSignalTokenFile': str(tok_empty)}, 'Invalid default signal token'),
                ({'DefaultSignalURL': 'wss://signal.example:8443/v1/ws', 'DefaultSignalTokenFile': str(tok_bad)}, 'Invalid default signal token'),
                ({'DefaultSignalURL': 'wss://signal.example:8443/v1/ws', 'DefaultSignalCertPin': pin, 'DefaultSignalTokenFile': str(tok_ok)}, 'Provide -QtRoot'),
            ]
            messages = self.validation_messages('package-qt-windows.ps1', [args for args, _ in cases])
            for (args, expected), actual in zip(cases, messages, strict=True):
                with self.subTest(args=args):
                    self.assertIn(expected, actual)

    def test_release_signing_key_derivation_and_self_verification(self):
        build = (TOOLS / 'build-installer.ps1').read_text(encoding='utf-8-sig')
        self.assertIn("[string]$ReleaseSigningKey = ''", build)
        self.assertEqual(build.count("Invoke-ReleaseSign @('sign'"), 1)
        self.assert_order(build, 'DefaultUpdatePublicKey = $DefaultUpdatePublicKey',
                          'package-qt-windows.ps1" @package -ValidateOnly',
                          "$env:CGO_ENABLED = '0'", r"$env:GOPATH = Join-Path $root '.local\gopath'",
                          '& $go run ./tools/release-sign @Arguments',
                          'Test-Path -LiteralPath $ReleaseSigningKey -PathType Leaf',
                          "Invoke-ReleaseSign @('pubkey', '-key', $resolvedKey)",
                          '$DefaultUpdatePublicKey = $derivedPublicKey',
                          '$package.DefaultUpdatePublicKey = $derivedPublicKey',
                          "($DefaultUpdatePublicKey -split ',') -cnotcontains $derivedPublicKey",
                          'package-qt-windows.ps1" @package\n',
                          "Join-Path $output 'SHA256SUMS.txt'", 'Set-Content -LiteralPath $sums',
                          "Join-Path $output 'SHA256SUMS.txt.sig'",
                          "Invoke-ReleaseSign @('sign', '-key', $resolvedKey, '-version', $Version, '-sums', $sums, '-out', $signature)",
                          "Invoke-ReleaseSign @('verify', '-pub', $DefaultUpdatePublicKey, '-version', $Version, '-sums', $sums, '-sig', $signature)")

    def test_release_sign_defaults_to_v1_and_reserves_security_critical_for_v2(self):
        # The installer invokes sign without a format so v0.2.0 can verify this release.
        signer = (TOOLS / 'release-sign/main.go').read_text(encoding='utf-8')
        flags = signer.split('case "sign":', 1)[1].split('case "verify":', 1)[0]
        self.assert_order(flags, 'flags.String("format", "v1",', 'flags.Visit(',
                          'if f.Name == "security-critical" {', 'specified = true',
                          'if *format != "v1" && *format != "v2" {',
                          'if *format == "v1" && specified {',
                          'return errors.New("-security-critical requires -format v2")', 'return sign(')
        self.assert_order(signer, 'func sign(', 'if format == "v2" {', 'releasesig.SignManifestV2(',
                          '} else {', 'releasesig.SignSums(')

    def validation_messages(self, filename, cases):
        # A missing SDK and existing output paths stop valid cases before any build or file write.
        script = r'''
            $settings = ConvertFrom-Json -InputObject ([Console]::In.ReadToEnd())
            $directories = @{ Commit = 'test' }
            if ($settings.filename -eq 'build-installer.ps1') {
                $directories.OutputDir = '.'
            } else {
                $directories.BuildDirectory = '.'
                $directories.PackageDirectory = '.'
            }
            $messages = foreach ($case in $settings.cases) {
                $options = @{ QtRoot = '' }
                foreach ($param in $case.PSObject.Properties) { $options[$param.Name] = $param.Value }
                try {
                    & (Join-Path . $settings.filename) @directories @options
                    'Packaging unexpectedly succeeded.'
                } catch {
                    $_.Exception.Message
                }
            }
            ConvertTo-Json -InputObject @($messages) -Compress
        '''
        result = subprocess.run(
            [POWERSHELL, '-NoProfile', '-NonInteractive', '-ExecutionPolicy', 'Bypass', '-Command', script],
            cwd=TOOLS, input=json.dumps({'filename': filename, 'cases': cases}),
            capture_output=True, text=True, timeout=15,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        return json.loads(result.stdout)

    def assert_package_setting(self, name, invalid, valid, error):
        cases = [{name: value, 'QtRoot': '.', 'MingwBin': '.'} for value in invalid + valid]
        messages = self.validation_messages('package-qt-windows.ps1', cases)
        expected = ([error] * len(invalid) +
                    ['Build and package must be separate, non-nested directories.'] * len(valid))
        for value, actual, wanted in zip(invalid + valid, messages, expected, strict=True):
            with self.subTest(value=value):
                self.assertEqual(actual, wanted)

    @unittest.skipUnless(POWERSHELL, 'PowerShell is required to exercise official release validation')
    def test_official_release_requires_stable_version_and_valid_update_defaults(self):
        official = dict(OfficialRelease=True, DefaultUpdateRepo='owner/project',
                        DefaultUpdateMirror='https://updates.example.com/latest.json',
                        DefaultUpdatePublicKey=base64.b64encode(bytes(32)).decode('ascii'))
        cases = [
            ({'Version': f'{VERSION}-dev'}, 'Provide -QtRoot'),
            ({'DefaultUpdateRepo': 'owner/project', 'DefaultUpdateRepoPublic': True}, 'Provide -QtRoot'),
            (official, 'Provide -QtRoot'),
            (dict(official, Version=f'v{VERSION}+build-42'), 'Provide -QtRoot'),
            (dict(official, Version=f'v{VERSION}-rc.1+build.42'), 'prerelease'),
            (dict(official, Version='0.02.1'), 'Invalid semantic version'),
            (dict(official, DefaultUpdateRepo='owner/..'), 'Invalid update repository'),
            (dict(official, DefaultUpdatePublicKey='bad'), 'Invalid update public key'),
        ]
        for mirror in ('http://updates.example.com/latest.json', 'https://github.com/latest.json',
                       'https://API.GitHub.com./latest.json', 'https://updates.example.com/a%2flatest.json',
                       'https://updates.example.com/a%252flatest.json'):
            cases.append((dict(official, DefaultUpdateMirror=mirror), 'Invalid update mirror'))
        for name in ('DefaultUpdateRepo', 'DefaultUpdateMirror', 'DefaultUpdatePublicKey'):
            cases.append(({k: v for k, v in official.items() if k != name}, name))
        for filename in ('package-qt-windows.ps1', 'build-installer.ps1'):
            messages = self.validation_messages(filename, [args for args, _ in cases])
            for (args, expected), actual in zip(cases, messages, strict=True):
                with self.subTest(filename=filename, args=args):
                    self.assertIn(expected, actual)

    @unittest.skipUnless(POWERSHELL, 'PowerShell is required to exercise public key validation')
    def test_package_validates_default_update_public_key(self):
        key = base64.b64encode(bytes(32)).decode('ascii')
        other = base64.b64encode(bytes([255]) * 32).decode('ascii')
        invalid = (
            'not-base64',
            base64.b64encode(bytes(31)).decode('ascii'),
            base64.b64encode(bytes(33)).decode('ascii'),
            key[:-2] + 'B=',  # Noncanonical base64 pad bits.
            key.rstrip('='),
            f' {key}', f'{key} ', f'{key}\n', f'"{key}"', f"'{key}'", f'{key};',
            f',{key}', f'{key},', f'{key},,{other}', f'{key}, {other}', f'{key},bad',
        )
        self.assert_package_setting('DefaultUpdatePublicKey', invalid, ('', key, f'{key},{other}'),
                                    'Invalid update public key.')

    @unittest.skipUnless(POWERSHELL, 'PowerShell is required to exercise package URL validation')
    def test_package_validates_default_update_mirror(self):
        invalid = (
            'http://updates.example.com/latest.json',
            'https:///latest.json',
            'https://bad host/latest.json',
            'https://updates.example.com:abc/latest.json',
            'https://user:password@updates.example.com/latest.json',
            'https://@updates.example.com/latest.json',
            'https://updates.example.com/latest.json?file=x',
            'https://updates.example.com/latest.json#preview',
            'https://updates.example.com/',
            'https://updates.example.com/index.html',
            'https://updates.example.com/update notes.json',
            "https://updates.example.com/update'notes.json",
            'https://updates.example.com/update"notes.json',
            'https://updates.example.com//latest.json',
            'https://updates.example.com/releases/../latest.json',
            'https://updates.example.com/releases/%2e%2e/latest.json',
            r'https://updates.example.com/releases\latest.json',
            'https://updates.example.com/releases%5Clatest.json',
            'https://updates.example.com/%zz.json',
            'https://updates.example.com/' + 'a' * 512 + '.json',
        )
        valid = (
            '',
            'https://updates.example.com/latest.json',
            'https://mirror.example:8443/windows/stable.json',
        )
        self.assert_package_setting('DefaultUpdateMirror', invalid, valid, 'Invalid update mirror URL.')

    def test_tasks_languages(self):
        self.assertEqual(ISS.splitlines()[0], '; Compile with tools/build-installer.ps1 (Inno Setup 6.5+).')
        for option in ('ShowLanguageDialog', 'UsePreviousLanguage', 'UsePreviousTasks'):
            self.assertIn(f'{option}=yes', section('Setup'))
        tasks = section('Tasks')
        self.assertCountEqual([line.split('"')[1] for line in tasks], ['desktopicon', 'autostart'])
        for line in tasks:
            self.assertNotIn('unchecked', line.lower())
        self.assertNotIn('installservice', ISS.lower())
        self.assertNotIn('TaskInstallService', (TOOLS / 'installer/Languages/ChineseSimplified.isl').read_text(encoding='utf-8-sig'))
        self.assertEqual({line.split('"')[1] for line in section('Languages')}, {'chinesesimplified', 'english'})

    def test_desktop_shortcut_on_silent_upgrade(self):
        icon, = [line for line in section('Icons') if line.startswith(r'Name: "{autodesktop}\LandRemote";')]
        self.assertIn('Tasks: desktopicon; Check: ShouldCreateDesktopIcon', icon)
        self.assertNotIn(r'{autodesktop}', ISS.replace(icon, ''))

        app_id = dict(line.split('=', 1) for line in section('Setup'))['AppId'].removeprefix('{')
        self.assertIn(rf"UninstallKey = 'Software\Microsoft\Windows\CurrentVersion\Uninstall\{app_id}_is1';", CODE)
        upgrade = CODE.split('function IsUpgrade: Boolean;', 1)[1].split('end;', 1)[0]
        self.assertIn('RegKeyExists(HKLM, UninstallKey) or RegKeyExists(HKCU, UninstallKey)', upgrade)
        check = CODE.split('function ShouldCreateDesktopIcon: Boolean;', 1)[1].split('end;', 1)[0]
        self.assertIn('Result := not (IsSupervisedUpdate or (WizardSilent and IsUpgrade));', check)

    def test_interactive_upgrade_resets_only_desktop_once(self):
        explicit = CODE.split('function HasExplicitTasks', 1)[1].split('procedure CurPageChanged', 1)[0]
        self.assert_order(explicit, 'Arg := Uppercase(ParamStr(I));', "Pos('/TASKS=', Arg) = 1",
                          "Pos('/MERGETASKS=', Arg) = 1")
        page = CODE.split('procedure CurPageChanged(CurPageID: Integer);', 1)[1].split('\nend;', 1)[0]
        self.assert_order(' '.join(page.split()),
                          'if (CurPageID = wpSelectTasks) and not WizardSilent and not DesktopTaskResetOnUpgrade '
                          'and IsUpgrade and not HasExplicitTasks then begin',
                          "WizardSelectTasks('!desktopicon');", 'DesktopTaskResetOnUpgrade := True;')
        self.assertEqual(CODE.count('WizardSelectTasks('), 1)

    def test_updater_skips_desktop_task(self):
        process = (ROOT / 'internal/winupdate/process_windows.go').read_text(encoding='utf-8')
        args = process.split('var setupArgs = []string{', 1)[1].split('}', 1)[0]
        self.assertIn('"/SUPERVISEDUPDATE"', args)
        self.assertIn('"/MERGETASKS=!desktopicon"', args)
        service = (ROOT / 'cmd/landremote/service_cli_windows.go').read_text(encoding='utf-8')
        launch = service.split('func launchInstallerWith(', 1)[1].split('\n}', 1)[0]
        self.assertIn('/MERGETASKS=!desktopicon', launch)

    def test_guard_translations(self):
        raw = (TOOLS / 'installer/Languages/ChineseSimplified.isl').read_bytes()
        self.assertTrue(raw.startswith(b'\xef\xbb\xbf'))
        chinese = raw.decode('utf-8-sig').split('[CustomMessages]', 1)[1]
        english = dict(line.split('=', 1) for line in section('CustomMessages'))
        for key in ('ActiveSessionBlocked', 'SessionGuardError', 'WorkerNotReady', 'ServiceRunningDisabled',
                    'UninstallAppRunning', 'UninstallCheckFailed', 'UninstallPurgeInstruction', 'UninstallPurgeText',
                    'UninstallKeepDataTitle', 'UninstallKeepDataNote', 'UninstallPurgeDataTitle',
                    'UninstallPurgeDataNote', 'UninstallPurgeIncomplete'):
            self.assertTrue(english['english.' + key].strip())
            self.assertRegex(chinese, rf'(?m)^{key}=.*[\u4e00-\u9fff]')
            self.assertIn(f"CustomMessage('{key}')", CODE)

    def test_firewall_lifecycle_is_best_effort(self):
        post = CODE.split('procedure CurStepChanged', 1)[1].split('procedure DeinitializeSetup', 1)[0]
        uninstall = CODE.split('procedure CurUninstallStepChanged', 1)[1]
        self.assert_order(post, 'CurStep = ssPostInstall', '--action setup-firewall',
                          "ManageService('service-install')", 'ShouldSilentRelaunch')
        self.assert_order(uninstall, 'CurUninstallStep = usUninstall', 'WaitForAppProcessesExit',
                          '--action cleanup-autostart', '--action cleanup-firewall', '--action cleanup-data')
        for block, action in ((post, 'setup'), (uninstall, 'cleanup')):
            hook = f"if (not RunUninstallCleanup('--action {action}-firewall --app-dir ' + " \
                   "QuotedPath(ExpandConstant('{app}')), Code)) or (Code <> 0) then " \
                   f"Log(Format('LandRemote firewall {action} returned %d', [Code]));"
            self.assertIn(hook, ' '.join(block.split()))

    def test_interactive_upgrade_mode_and_silent_bypass(self):
        for b2 in (False, True):
            code = installer_source(b2).split('[Code]', 1)[1]
            self.assert_order(code, 'function InteractiveUpgrade',
                              'IsUpgrade and not WizardSilent and not IsSupervisedUpdate',
                              'procedure InitializeWizard', 'if not InteractiveUpgrade then exit;',
                              'CreateCustomPage(wpWelcome', "CustomMessage('UpgradeInPlace')",
                              "CustomMessage('CleanReinstall')", 'UpgradeInPlaceRadio.Checked := True;',
                              'function CleanRequested', 'Result := False;',
                              'if WizardSilent or IsSupervisedUpdate or (UpgradeModePage = nil) then exit;',
                              'Result := CleanReinstallRadio.Checked;', 'and CleanRequested then begin',
                              'WizardForm.TasksList.Checked[0] := True;')
            self.assertIn("HasSetupSwitch('/SUPERVISEDUPDATE')", code)
        chinese = (TOOLS / 'installer/Languages/ChineseSimplified.isl').read_text(encoding='utf-8-sig')
        for text in ('UpgradeInPlace=在原基础上升级（推荐）', 'CleanReinstall=完全卸载后全新安装',
                     '永久清除本机已有配对关系与配置', '安装后需要重新配对', 'CleanConfirm=', 'CleanFailed='):
            self.assertIn(text, chinese)

    def test_upgrade_mode_layout_uses_wrapped_note_height(self):
        for b2 in (False, True):
            code = installer_source(b2).split('[Code]', 1)[1]
            layout = code.split('function CreateUpgradeRadio', 1)[1].split('function CleanRequested', 1)[0]
            self.assertNotIn('#13#10', layout)
            self.assert_order(layout, 'TNewRadioButton.Create(UpgradeModePage)',
                              'Result.Parent := UpgradeModePage.Surface;',
                              'Result.Width := UpgradeModePage.SurfaceWidth;', 'Result.Height := ScaleY(22);',
                              'Result.Font.Style := [fsBold];', 'Result.Caption := Title;',
                              'TNewStaticText.Create(UpgradeModePage)', 'Result.Parent := UpgradeModePage.Surface;',
                              'Result.WordWrap := True;', 'Result.AutoSize := True;', 'Result.Left := ScaleX(22);',
                              'Result.Top := Radio.Top + Radio.Height + ScaleY(4);',
                              'Result.Width := UpgradeModePage.SurfaceWidth - Result.Left;', 'Result.Caption := Text;')
            self.assert_order(layout, "Prompt := CreateUpgradeText(CustomMessage('UpgradeModePrompt'), nil);",
                              "UpgradeInPlaceRadio := CreateUpgradeRadio(CustomMessage('UpgradeInPlace'));",
                              'UpgradeInPlaceRadio.Top := Prompt.Top + Prompt.Height + ScaleY(16);',
                              'UpgradeInPlaceNote := CreateUpgradeText(',
                              "CleanReinstallRadio := CreateUpgradeRadio(CustomMessage('CleanReinstall'));",
                              'CleanReinstallRadio.Top := UpgradeInPlaceNote.Top + UpgradeInPlaceNote.Height + ScaleY(20);',
                              "CreateUpgradeText(CustomMessage('CleanReinstallNote'),")

    def test_upgrade_mode_notes_select_their_own_radio(self):
        for b2 in (False, True):
            code = installer_source(b2).split('[Code]', 1)[1]
            self.assert_order(code, 'procedure UpgradeNoteClick(Sender: TObject);',
                              'Radio := TNewRadioButton(TNewStaticText(Sender).FocusControl);',
                              'Radio.Checked := True;', 'WizardForm.ActiveControl := Radio;',
                              'function CreateUpgradeText', 'if Radio <> nil then begin',
                              'Result.FocusControl := Radio;', 'Result.OnClick := @UpgradeNoteClick;')
            for option in ('UpgradeInPlace', 'CleanReinstall'):
                self.assertIn(f"CreateUpgradeText(CustomMessage('{option}Note'), {option}Radio);", code)

    def test_clean_reinstall_cancellation_and_logging(self):
        chinese = (TOOLS / 'installer/Languages/ChineseSimplified.isl').read_bytes()
        self.assertTrue(chinese.startswith(b'\xef\xbb\xbf'))
        self.assertIn('CleanCancelled=已取消全新安装，原有 LandRemote 安装与配置未被修改。', chinese.decode('utf-8-sig'))
        for b2 in (False, True):
            source = installer_source(b2)
            self.assertIn('english.CleanCancelled=Clean installation was cancelled. '
                          'Your existing LandRemote installation was not modified.', source)
            self.assert_order(source, 'function RunCleanHelper', "Log(Format('Clean installation helper exited with code %d'",
                              'function PrepareCleanReinstall', "CustomMessage('CleanConfirm')", '<> IDYES then begin',
                              'Log(', "Result := CustomMessage('CleanCancelled');", 'exit;', 'RestoreOnAbort := False;',
                              'AcquireSessionGuard', 'ReleaseSessionGuard', 'if ServiceState <> 0 then exit;',
                              'CleanPrepared := True;', 'finally', "Log('Clean installation stopped at ' + Stage)")

    def test_clean_reinstall_before_staging(self):
        for b2 in (False, True):
            code = installer_source(b2).split('[Code]', 1)[1]
            self.assert_order(code, 'function CheckCleanProcesses', '--action check-running',
                              '--ignore-service-pid', 'UninstallExitBusy', 'MB_RETRYCANCEL',
                              'function PrepareCleanReinstall', 'if not CleanRequested then exit;',
                              "RegQueryStringValue(HKLM, UninstallKey, 'InstallLocation'",
                              "CheckAudioInstall('clean')", r"ExpandConstant('{tmp}\landremote.exe')",
                              "GetSHA256OfFile(Exe), '{#HostHash}'", '--action check-install',
                              'CheckCleanProcesses(Cleanup, AppArgs, True)', 'ReadServicePaths',
                              "CustomMessage('CleanConfirm')", 'AcquireSessionGuard',
                              '--action record-recovery', "'service-uninstall' + DataArgs",
                              'ReleaseSessionGuard', 'if ServiceState <> 0 then exit;',
                              'CheckCleanProcesses(Cleanup, AppArgs, False)', '--action cleanup-data',
                              '--action cleanup-autostart', '--action cleanup-firewall',
                              '--action cleanup-data --purge', '--action cleanup-program',
                              'ServiceWasInstalledBeforeUpgrade := False', "SASJournal := ''",
                              "ServiceArgs := ''", 'CleanPrepared := True;', 'function PrepareToInstall',
                              'Result := PrepareCleanReinstall;', "if Result <> '' then exit;",
                              "RunB2Setup('prepare')" if b2 else "CheckAudioInstall('prepare')",
                              'procedure CurStepChanged', '--action setup-firewall',
                              "RunB2Setup('commit')" if b2 else "ManageService('service-install')")
        cleanup = (ROOT / 'cmd/landremote/uninstall_cleanup_windows.go').read_text(encoding='utf-8')
        self.assert_order(cleanup, 'func runCleanupData', 'reconcileSASOnce', 'SuperScreenJournalFilename',
                          'windisplay.JournalFilename', 'if purge {', 'purgeTreePinned(')
        program = (ROOT / 'cmd/landremote/clean_install_windows.go').read_text(encoding='utf-8')
        self.assert_order(program, 'protectedAudioInstallDir', 'registry.LOCAL_MACHINE', 'InstallLocation',
                          'DisplayRecovery', 'sas-policy-journal.json', 'packagedEntry(', 'purgeTreePinned(')

    def test_clean_uninstall_checks_running_app_and_purges_safely(self):
        self.assertNotIn('DelTree(', CODE)
        self.assertNotIn('uninsdeletevalue', '\n'.join(section('Registry')))
        self.assert_order(CODE, 'function RunUninstallCleanup', r"Exe := ExpandConstant('{app}\landremote.exe');",
                          "Exec(Exe, 'uninstall-cleanup ' + Params",
                          'procedure AbortUninstall', 'if UninstallSilent then', 'Abort',
                          'else', 'RaiseException(Message);',
                          'function CheckAppRunningState', "'--action check-running --app-dir '",
                          "' --ignore-service-pid'", 'if not RunUninstallCleanup(Params, Code) then begin',
                          'Result := UninstallCheckFailed;', 'if Code = 0 then', 'Result := UninstallCheckClear',
                          'else if Code = UninstallExitBusy then', 'Result := UninstallCheckBusy',
                          'Result := UninstallCheckFailed;',
                          'function WaitForAppProcessesExit', 'Result := CheckAppRunningState(False);',
                          'while (Result = UninstallCheckBusy)',
                          'function EnsureAppClosedForUninstall',
                          'CheckState := CheckAppRunningState(IgnoreServicePID);',
                          'if CheckState = UninstallCheckClear then exit;',
                          'if CheckState = UninstallCheckFailed then begin',
                          'if not UninstallSilent then', "CustomMessage('UninstallCheckFailed')",
                          'if UninstallSilent then begin', 'Result := False;',
                          "CustomMessage('UninstallAppRunning')", 'MB_RETRYCANCEL, IDCANCEL',
                          'function InitializeUninstall: Boolean;', 'Result := EnsureAppClosedForUninstall(True);',
                          'function HasLocalDataToPurge', "'--action has-data --app-dir '",
                          'function ShouldPurgeUserData', "if HasSetupSwitch('/PURGEDATA') then begin",
                          'Result := True;', 'Result := False;', 'if UninstallSilent then exit;',
                          'if not HasLocalDataToPurge(TargetStateDir) then exit;',
                          "FmtMessage(CustomMessage('UninstallPurgeText'), [GetUserNameString])",
                          'SuppressibleTaskDialogMsgBox(', 'MB_YESNO, [KeepButton, PurgeButton], 0, IDYES) = IDNO;')
        uninstall = CODE.split('procedure CurUninstallStepChanged', 1)[1]
        self.assert_order(uninstall, 'if CurUninstallStep = usUninstall then begin',
                          'State := ServiceState;',
                          "AbortUninstall(CustomMessage('ServiceUninstallConfigError'));",
                          "'--action record-recovery --app-dir '",
                          "ManageService('service-uninstall');",
                          'CheckState := WaitForAppProcessesExit(5000);',
                          'if CheckState = UninstallCheckFailed then',
                          "AbortUninstall(CustomMessage('UninstallCheckFailed'))",
                          'else if CheckState <> UninstallCheckClear then begin',
                          'if not EnsureAppClosedForUninstall(False) then',
                          "AbortUninstall(CustomMessage('UninstallAppRunning'));",
                          "'--action cleanup-autostart --app-dir '",
                          "'--action cleanup-data --app-dir '",
                          "if ShouldPurgeUserData(StateDir) then",
                          "Params := Params + ' --purge';",
                          'if (not RunUninstallCleanup(Params, Code)) or (Code <> 0) then begin',
                          'if not UninstallSilent then',
                          "CustomMessage('UninstallPurgeIncomplete')")

    def test_release_version(self):
        build = (TOOLS / 'build-installer.ps1').read_text(encoding='utf-8-sig')
        package = (TOOLS / 'package-qt-windows.ps1').read_text(encoding='utf-8-sig')
        go = (ROOT / 'cmd/landremote/version.go').read_text(encoding='utf-8')
        qt = (ROOT / 'desktop/qt/CMakeLists.txt').read_text(encoding='utf-8')
        default = re.search(r'var appVersion = "([^"]+)"', go).group(1)
        self.assertEqual(default, VERSION)
        self.assertIn(f'project(landremote_qt VERSION {default} LANGUAGES CXX)', qt)
        self.assertIn('set(LANDREMOTE_VERSION "${PROJECT_VERSION}" CACHE STRING', qt)
        for script in (package, build):
            self.assertIn(f"[string]$Version = '{default}'", script)
            self.assertIn("$Version = $Version -creplace '^v', ''", script)
        for item in ('Version = $Version', 'package-qt-windows.ps1" @package', '/DMyAppVersion=$Version',
                     'LandRemote-Setup-$Version-x64.exe', 'SHA256SUMS.txt'):
            self.assertIn(item, build)
        self.assertIn('OutputBaseFilename=LandRemote-Setup-{#MyAppVersion}-x64', section('Setup'))
        self.assertIn('-DLANDREMOTE_VERSION=$Version', package)
        self.assertIn('-X main.appVersion=$Version', package)
        self.assertIn("'-ldflags',$link", package)


if __name__ == '__main__':
    unittest.main()
