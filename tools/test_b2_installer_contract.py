"""Offline checks for the two Windows installer channels and B2 packaging."""

import base64
import json
import re
import subprocess
import unittest

import test_installer_contract as legacy
from test_installer_contract import POWERSHELL, ROOT, TOOLS, installer_source


ISS = installer_source(True)
CODE = ISS.split('[Code]', 1)[1]
BUILD = (TOOLS / 'build-installer.ps1').read_text(encoding='utf-8-sig')
PACKAGE = (TOOLS / 'package-qt-windows.ps1').read_text(encoding='utf-8-sig')
HELPER = BUILD.split("    $source = @'\n", 1)[1].split("\n'@", 1)[0]


def helper_body(name):
    """Limit ordering checks to a single top-level Go function in the overlay."""
    body = HELPER.split(f'func {name}(', 1)[1].split('\n}', 1)[0]
    return ' '.join(body.split())


def section(name):
    return [line.strip() for line in ISS.split(f'[{name}]', 1)[1].split('\n[', 1)[0].splitlines()
            if line.strip() and not line.lstrip().startswith(';')]


class B2InstallerContract(unittest.TestCase):
    assert_order = legacy.InstallerContract.assert_order

    def test_isolated_setup_and_versioned_image_directory(self):
        self.assertEqual([s for s in section('Setup') if s.startswith('OutputBaseFilename=')],
                         ['OutputBaseFilename=LandRemote-B2-Setup-{#MyAppVersion}-x64'])
        self.assertIn('OutputBaseFilename=LandRemote-Setup-{#MyAppVersion}-x64', legacy.section('Setup'))
        self.assertNotIn('B2Operation', legacy.CODE)
        for setting in (r'DefaultDirName={autopf}\LandRemote\{#MyAppVersion}', 'UsePreviousAppDir=no',
                        'DisableDirPage=yes', 'PrivilegesRequired=admin', 'RestartApplications=no'):
            self.assertIn(setting, section('Setup'))
        self.assertNotIn('users-modify', ISS.lower())
        self.assertNotRegex(ISS, r'(?im)^Name:.*\{commonappdata\}\\LandRemoteService')
        self.assertFalse(any('"installservice"' in line for line in section('Tasks')))
        self.assertIn('Source: "{#B2Helper}"; Flags: dontcopy', section('Files'))
        self.assertIn('Source: "{#B2Helper}"; DestDir: "{app}"; Flags: ignoreversion', section('Files'))
        self.assert_order(BUILD, '/DMyAppVersion=$Version', 'if ($B2Channel)', 'New-B2SetupHelper',
                          '/DB2Channel=1', r'/DB2Helper=$scratch\b2-setup.exe', '& $compiler @defines')

    def test_supervision_requires_one_valid_operation(self):
        self.assert_order(CODE, "Result := HasSetupSwitch('/SUPERVISEDUPDATE');",
                          'function ValidB2Operation', 'Result := False;', 'if Length(Value) <> 32 then exit;',
                          'for I := 1 to Length(Value) do', "if Pos(Value[I], '0123456789abcdefABCDEF') = 0 then exit;",
                          "Result := Value <> '00000000000000000000000000000000';",
                          'function ReadB2Operation', "B2Operation := '';", 'for I := 1 to ParamCount do',
                          'Arg := ParamStr(I);', "if Pos('/B2OP', Uppercase(Arg)) = 1",
                          "if (B2Operation <> '') or (Pos('/B2OP=', Uppercase(Arg)) <> 1) then exit;",
                          'B2Operation := Lowercase(Copy(Arg, 7, Length(Arg)));',
                          'if not ValidB2Operation(B2Operation) then exit;',
                          "Result := IsSupervisedUpdate = (B2Operation <> '');",
                          'function InitializeSetup', 'Result := ReadB2Operation;')

    def test_setup_dispatch_and_uninstall_veto(self):
        self.assert_order(CODE, 'function RunB2Setup', "ExpandConstant('{srcexe}')", 'B2Operation',
                          r"Exec(ExpandConstant('{tmp}\b2-setup.exe')", 'ewWaitUntilTerminated, Code) and (Code = 0)',
                          'function InitializeUninstall', r"Exec(ExpandConstant('{app}\b2-setup.exe'), 'check-uninstall'",
                          'ewWaitUntilTerminated, Code) and (Code = 0)', 'procedure CurUninstallStepChanged',
                          'if CurUninstallStep = usUninstall then', r"Exec(ExpandConstant('{app}\b2-setup.exe'), 'uninstall'",
                          "RaiseException(CustomMessage('B2Recovery'))")
        self.assert_order(CODE, 'function PrepareToInstall', "Result := CustomMessage('B2Recovery');",
                          r"ExpandConstant('{autopf}\LandRemote\{#MyAppVersion}')", 'then exit;',
                          "ExtractTemporaryFile('b2-setup.exe');", "if RunB2Setup('prepare') then Result := '';",
                          'exit;', 'procedure CurStepChanged', 'if CurStep = ssPostInstall',
                          "B2Failed := not RunB2Setup('commit');", 'if B2Failed then RaiseException',
                          'if ShouldSilentRelaunch then')
        self.assertNotIn("ManageService('service-install')", CODE)
        self.assertNotIn("ManageService('service-uninstall')", CODE)
        self.assert_order(legacy.CODE, 'function PrepareToInstall', r"RegKeyExists(HKLM, 'Software\LandRemote\B2')",
                          "Result := CustomMessage('B2Recovery');", 'exit;', 'State := ServiceState;')

    def test_native_cleanup_on_both_channels(self):
        for code in (legacy.CODE, CODE):
            self.assertEqual(code.count('function InitializeUninstall:'), 1)
            self.assert_order(code, '--action setup-firewall', 'function InitializeUninstall:',
                              'EnsureAppClosedForUninstall(True)', 'procedure CurUninstallStepChanged',
                              'WaitForAppProcessesExit(5000)', '--action cleanup-autostart',
                              '--action cleanup-firewall', '--action cleanup-data', 'ShouldPurgeUserData')
        self.assertIn(r"Exe := ExpandConstant('{app}\b2-setup.exe')", CODE)
        self.assert_order(helper_body('init'), 'setupRequire(windows.GetCurrentProcessToken().IsElevated())',
                          'uninstallCleanupCommand(', 'os.Exit(coded.ExitCode())')
        for flag in ('DefaultSignalURL', 'DefaultSignalCertPin', 'DefaultSignalTokenFile'):
            self.assertIn(f'{flag} = $' + flag, BUILD)
            self.assertIn(f'[string]$' + flag, PACKAGE)

    def test_supervised_hkcu_and_reboot_exit(self):
        entries = [line for line in section('Registry') if line.startswith('Root: HKCU;')]
        self.assertEqual(len(entries), 2)
        for line in entries + section('Run'):
            self.assertIn('Check: not IsSupervisedUpdate;', line)
        self.assertIn("WizardSilent and not IsSupervisedUpdate and HasSetupSwitch('/RELAUNCH')", CODE)
        launch = (ROOT / 'internal/winupdate/process_windows.go').read_text(encoding='utf-8')
        self.assert_order(launch, 'var setupArgs', '"/NORESTART"', '"/SUPERVISEDUPDATE"', '"/RESTARTEXITCODE=3010"')
        apply = (ROOT / 'internal/winupdate/apply_windows.go').read_text(encoding='utf-8')
        self.assert_order(apply, 'args := setupArgs', 'if req.B2Evidence != nil', '"/B2OP="+req.TransactionID',
                          'ops.setup(', 'reply.RebootRequired = code == 3010', 'if code != 0 && !reply.RebootRequired')
        self.assert_order(CODE, 'function GetCustomSetupExitCode', 'Result := 0;', 'if B2Failed then Result := 1;')

    def test_known_service_arguments_and_abort_ownership(self):
        paths = legacy.CODE.split('function ReadServicePaths', 1)[1].split('function GetTickCount64', 1)[0]
        self.assertNotIn('ServiceArgs := Command', paths)
        self.assertEqual(set(re.findall(r"'(--[a-z-]+)'", paths)), {
            '--state-dir', '--sas-journal', '--service-name', '--worker', '--signal',
            '--cert-pin', '--token-file', '--host-log', '--redact', '--allow-temp-sas',
        })
        self.assertNotIn('--allow-temp-sas', legacy.CODE.split('procedure ManageService', 1)[1])
        self.assert_order(legacy.CODE, 'PreviousImagePath := Command;', 'function PrepareToInstall',
                          'if ServiceStartType = ServiceDisabled then begin', "CustomMessage('ServiceRunningDisabled')",
                          'exit;', "Code := RunSC('stop'", 'RestoreOnAbort := Code = 0;',
                          'procedure DeinitializeSetup', 'if RestoreOnAbort and', 'CurrentPath = PreviousImagePath',
                          "if ServiceState = ServiceStopped then RunSC('start'")

    def test_separate_stop_and_worker_readiness_budgets(self):
        self.assert_order(legacy.CODE, 'function PrepareToInstall', 'Started := GetTickCount64;', "RunSC('stop'",
                          'while GetTickCount64 - Started < 45000 do', 'if ServiceState = ServiceStopped then exit;',
                          'while GetTickCount64 - Started < 45000 + 15000 do', 'State := ServiceState;',
                          'if State <> ServiceStopPending then break;', "CustomMessage('ServiceStopTimeout')",
                          'function WaitForWorker', 'Started := GetTickCount64;', "Probe + ' --timeout 15s'",
                          'TimeoutMs := 15000 - (GetTickCount64 - Started);', 'if Result or (TimeoutMs <= 0) then exit;')

    def test_localized_recovery_and_setup_notices(self):
        chinese = (TOOLS / 'installer/Languages/ChineseSimplified.isl').read_text(encoding='utf-8-sig')
        english = dict(line.split('=', 1) for line in section('CustomMessages'))
        for key in ('B2Recovery', 'B2InvalidOperation', 'B2InstallService'):
            self.assertTrue(english['english.' + key].strip())
            self.assertRegex(chinese, rf'(?m)^{key}=.*[\u4e00-\u9fff]')
            self.assertIn(f"CustomMessage('{key}')", CODE)
        self.assertRegex(chinese, r'(?m)^ServiceStopTimeout=.*45.*15')
        self.assertRegex(chinese, r'(?m)^WorkerNotReady=.*15')

    def test_b2_trust_and_manager_build(self):
        for script in (BUILD, PACKAGE):
            self.assertIn('[switch]$B2Channel', script)
            self.assertIn("[string]$B2ReleasePublicKeys = ''", script)
            self.assertIn(f"[string]$Version = '{legacy.VERSION}'", script)
            self.assertNotIn("!$PSBoundParameters.ContainsKey('Version')", script)
        self.assert_order(BUILD, '$package = @{', 'B2Channel = $B2Channel', 'B2ReleasePublicKeys = $B2ReleasePublicKeys',
                          'package-qt-windows.ps1" @package -ValidateOnly', 'if ($B2Channel -and !$ReleaseSigningKey)',
                          "($B2ReleasePublicKeys -split ',') -cnotcontains $derivedPublicKey",
                          '$package.B2ReleasePublicKeys = $B2ReleasePublicKeys', 'package-qt-windows.ps1" @package')
        self.assert_order(PACKAGE, '-X main.appVersion=$Version', '-X main.defaultUpdatePublicKey=$DefaultUpdatePublicKey',
                          'if ($B2Channel)', '$trust = "-X landremote/internal/winupdate.ReleasePublicKeys=$B2ReleasePublicKeys"',
                          '-X main.updateReleaseChannel=b2 $trust', "'-ldflags',$link", "'./cmd/landremote'",
                          "$env:CGO_ENABLED = '0'", 'if ($B2Channel)', '$link -X main.serviceImageRole=manager',
                          r'"$stage\landremote-service.exe"', "'./cmd/landremote'",
                          r'Assert-ManagerRole "$stage\landremote-service.exe"', '-H=windowsgui -s -w $trust',
                          r'"$stage\landremote-update.exe"', "'./cmd/landremote-update'")
        self.assertIn('!$B2Channel -and $executables.Count -ne 3', PACKAGE)
        self.assertIn('$B2Channel -and ($executables.Count -ne 4', PACKAGE)
        for name in ('landremote', 'landremote-qt', 'landremote-service', 'landremote-update'):
            self.assertIn(rf'$executables.FullName -notcontains "$stage\{name}.exe"', PACKAGE)

    def test_role_probe_and_official_protocols(self):
        self.assert_order(PACKAGE, 'function Assert-ManagerRole', 'Test-Path -LiteralPath $Manager -PathType Leaf',
                          'Copy-Item -LiteralPath $Manager -Destination $renamed', 'foreach ($image in @($Manager, $renamed))',
                          "'desktop-bridge --help'", '$process.WaitForExit(', '$process.ExitCode -ne 1',
                          "$stderr.Result.Trim() -cne 'managed service unavailable'", 'throw ')
        self.assert_order(PACKAGE, r'Assert-ManagerRole "$stage\landremote-service.exe"', 'if ($OfficialRelease)',
                          '--protocol-version | Out-String', "$LASTEXITCODE -ne 0 -or $protocol.Trim() -cne '2'", 'throw ',
                          'if ($B2Channel)', '--managed-protocol-version | Out-String',
                          "$LASTEXITCODE -ne 0 -or $managedProtocol.Trim() -cne '1'", 'throw ', 'Compress-Archive')

    def test_issuer_and_updater_verify_the_same_bundle(self):
        self.assert_order(BUILD, "$sums = Join-Path $output 'SHA256SUMS.txt'", 'if ($B2Channel)',
                          'LandRemote-B2-Setup-$Version-x64.exe', 'LandRemote-B2-Release-$Version-x64.json',
                          "Join-Path $output 'SHA256SUMS.txt.sig'", 'Invoke-ReleaseSign @(',
                          "'sign', '-key', $resolvedKey, '-version', $Version, '-sums', $sums, '-out', $signature",
                          "'-format', 'v1', '-b2-installer', $installer", 'Invoke-ReleaseSign @(',
                          "'verify', '-pub', $DefaultUpdatePublicKey, '-version', $Version, '-sums', $sums",
                          "'-sig', $signature, '-b2-installer', $installer",
                          r'"$stage\landremote-update.exe" --verify-b2 $Version $output',
                          'if ($LASTEXITCODE -ne 0)', 'throw ', '$assets.Count -ne 4', 'return',
                          'LandRemote-Setup-$Version-x64.exe')
        signer = (TOOLS / 'release-sign/main.go').read_text(encoding='utf-8')
        self.assert_order(signer, 'func sign(', 'describeInstaller(', 'json.MarshalIndent(release',
                          'release.SHA256, release.Installer, sha256.Sum256(descriptor)', 'releasesig.VerifyB2Release(')
        release = (ROOT / 'internal/releasesig/releasesig.go').read_text(encoding='utf-8')
        self.assert_order(release, 'type B2Release struct', 'json:"layout"', 'json:"minimum_reader"',
                          'Schema: 1', 'Channel: "official"', 'Platform: "windows/amd64"', 'Layout: 2',
                          'MinimumReader: 2', 'Installer: B2InstallerName(version)', 'Size: size', 'SHA256: digest')

    @unittest.skipUnless(POWERSHELL, 'PowerShell is required for script validation')
    def test_validate_only_in_both_entry_points(self):
        key = base64.b64encode(bytes(range(32))).decode('ascii')
        other = base64.b64encode(bytes([255]) * 32).decode('ascii')
        official = dict(B2Channel=True, OfficialRelease=True, DefaultUpdatePublicKey=key,
                        DefaultUpdateRepo='example/desktop-b2', DefaultUpdateMirror='https://example.invalid/b2/latest.json')
        cases = [
            ({'B2Channel': False}, 'valid'),
            ({'B2Channel': True}, 'valid'),
            (official, 'valid'),
            (dict(official, Version='v0.2.2', B2ReleasePublicKeys=f'{other},{key}'), 'valid'),
            (dict(official, Version='0.2.1'), '0.2.2 or newer'),
            (dict(official, DefaultUpdateRepo='ALandm1ne/LandRemote'), 'separate update repository'),
            (dict(official, DefaultUpdateMirror='http://example.invalid/b2.json'), 'Invalid update mirror'),
            (dict(official, B2ReleasePublicKeys=f'{key},bad'), 'Invalid update public key'),
            (dict(official, B2ReleasePublicKeys=other), 'common signing key'),
            ({'B2ReleasePublicKeys': key}, 'requires -B2Channel'),
        ]
        script = r'''
            $inputCases = ConvertFrom-Json -InputObject ([Console]::In.ReadToEnd())
            $messages = foreach ($case in $inputCases) {
                $options = @{}
                foreach ($p in $case.PSObject.Properties) { $options[$p.Name] = $p.Value }
                try {
                    & .\SCRIPT_NAME -ValidateOnly @options
                    'valid'
                } catch { $_.Exception.Message }
            }
            ConvertTo-Json -InputObject @($messages) -Compress
        '''
        for filename in ('package-qt-windows.ps1', 'build-installer.ps1'):
            result = subprocess.run(
                [POWERSHELL, '-NoProfile', '-NonInteractive', '-ExecutionPolicy', 'Bypass', '-Command',
                 script.replace('SCRIPT_NAME', filename)],
                cwd=TOOLS, input=json.dumps([args for args, _ in cases]), capture_output=True, text=True, timeout=30,
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            for (args, expected), actual in zip(cases, json.loads(result.stdout), strict=True):
                with self.subTest(script=filename, args=args):
                    if expected == 'valid':
                        self.assertEqual(actual, expected)
                    else:
                        self.assertIn(expected, actual)


class B2SetupHelperContract(unittest.TestCase):
    assert_order = legacy.InstallerContract.assert_order

    def test_setup_only_overlay_and_elevation(self):
        self.assertNotIn('b2-setup.exe', legacy.ISS)
        self.assertNotIn('b2-setup.exe', PACKAGE)
        self.assert_order(BUILD, 'function New-B2SetupHelper', 'setup-overlay.json', 'aaa_b2_setup_windows.go',
                          '$entry = $file', '"-overlay=$overlay"', '-X main.appVersion=$Version',
                          r'"$Directory\b2-setup.exe"', './cmd/landremote', 'if ($B2Channel) {',
                          'New-B2SetupHelper -Directory $scratch', '/DB2Channel=1')
        self.assert_order(helper_body('init'), 'os.Exit(setupStage)', 'os.Args[1] == "wait-ready"',
                          'setupRequire(!windows.GetCurrentProcessToken().IsElevated())', 'setupWaitReady()', 'os.Exit(0)',
                          'setupRequire(windows.GetCurrentProcessToken().IsElevated())', 'setupRun(os.Args[1:])', 'os.Exit(0)')
        self.assert_order(helper_body('setupRun'), 'args[0] == "check-uninstall"', 'args[0] == "prepare"',
                          'args[0] == "commit"', 'manageipc.ValidID(op)', 'windows.FOLDERID_ProgramFilesX64',
                          'windows.FOLDERID_ProgramData', 'dir := filepath.Join(root, appVersion)')

    def test_protected_locator_and_machine_store(self):
        self.assert_order(helper_body('setupOpenKey'), 'private := path == setupPrivate', 'registry.LOCAL_MACHINE',
                          'setupRequire(!exists)', '"O:BAD:P(A;;KA;;;SY)(A;;KA;;;BA)"', 'if !private',
                          'dacl += "(A;;KR;;;BU)"', 'setupProtect(', 'protectedInstallKey(key, private)')
        self.assertIn('windows.PROTECTED_DACL_SECURITY_INFORMATION', helper_body('setupProtect'))
        self.assert_order(helper_body('setupWriteValue'), 'SetBinaryValue(', 'GetBinaryValue(', 'bytes.Equal(', 'setupFlush(k)')
        self.assert_order(helper_body('setupRun'), 'setupOpenKey(installKey, false)', 'setupOpenKey(setupPrivate, false)',
                          'readAnchorValue(e.public, "Locator", &e.loc)', 'manageipc.ValidID(e.loc.ID)',
                          'e.loc.MinimumReader == managedstate.MinimumReader', 'openMachineStore(e.loc)',
                          'managedstate.DecodeCurrent(', 'setupDigest(manifest) == current.ManifestSHA256',
                          'info.Generation == current.Generation', 'info.InstallationID == e.loc.ID',
                          'CompareAppVersion(appVersion, info.AcceptedVersion)) > 0',
                          'CompareAppVersion(appVersion, info.MinimumVersion)) >= 0',
                          'previous.CreateReplacement(e.loc.ID)', 'winsecurestore.CreateStore(e.loc.ID)',
                          'setupWriteValue(e.key, "Store", e.store.Binding())')

    def test_supervised_intent_matches_updater_and_installer_identity(self):
        supervisor = (ROOT / 'internal/winupdate/service_intent_windows.go').read_text(encoding='utf-8')
        fields = supervisor.split('type serviceUpdateIntent struct {', 1)[1].split('\n}', 1)[0]
        projected = HELPER.split('type setupIntent struct {', 1)[1].split('\n}', 1)[0]
        self.assertEqual(projected.split(), fields.split())
        self.assert_order(helper_body('setupVerifyIntent'), 'readAnchorValue(key, "UpdateIntent", &intent)',
                          'intent.DeadlineMS - windows.DurationSinceBoot().Milliseconds()', 'intent.Schema == 1',
                          'intent.Phase == "setup"', 'intent.OperationID == op', 'intent.InstallationID == c.InstallationID',
                          'intent.Generation == c.Generation', 'intent.TargetVersion == appVersion',
                          'remaining > 0 && remaining <= 60000', 'hex.DecodeString(intent.ReleaseBundleID)',
                          'setupPin(path, false, false)', 'id.VolumeSerialNumber == intent.InstallerVolume',
                          'uint64(id.FileIndexHigh)<<32|uint64(id.FileIndexLow) == intent.InstallerIndex',
                          'sha256.New()', 'io.Copy(hash, f)', 'hex.EncodeToString(hash.Sum(nil)) == intent.InstallerSHA256')
        self.assert_order(helper_body('setupRun'), 'e.loc.State == "maintenance" && initial.State == "running"',
                          'intent = setupVerifyIntent(e.key, op, installer, current)', 'e.key.GetValue("UpdateIntent", nil)',
                          'e.loc.State == "active" && errors.Is(err, registry.ErrNotExist)', 'setupTakeX0(',
                          'setupVerifyIntent(e.key, op, installer, current) == intent', 'setupStop(service)')
        self.assertNotIn('DeleteValue("UpdateIntent")', HELPER)

    def test_supervisor_retains_x1_while_setup_takes_only_x0(self):
        lock = helper_body('setupTakeX0')
        self.assertEqual(lock.count('windows.LockFileEx('), 2)
        self.assertEqual(lock.count('windows.LOCKFILE_EXCLUSIVE_LOCK'), 1)
        self.assert_order(lock, 'windows.OPEN_EXISTING', 'windows.FILE_FLAG_OPEN_REPARSE_POINT',
                          'windows.GetFileInformationByHandle', 'info.NumberOfLinks == 1',
                          'info.VolumeSerialNumber == want.VolumeSerialNumber', 'info.FileIndexHigh == want.FileIndexHigh',
                          'info.FileIndexLow == want.FileIndexLow', 'windows.LockFileEx(h, windows.LOCKFILE_FAIL_IMMEDIATELY,',
                          'Offset: 1', 'errors.Is(conflict, windows.ERROR_LOCK_VIOLATION)',
                          'windows.LockFileEx(h, windows.LOCKFILE_FAIL_IMMEDIATELY|windows.LOCKFILE_EXCLUSIVE_LOCK,',
                          'Offset: 0', 'return h')
        run = helper_body('setupRun')
        managed = run.split('if managed && op != "" {', 1)[1].split('} else if managed {', 1)[0]
        self.assertNotIn('BeginMaintenance', managed)
        self.assert_order(managed, '"LandRemoteCoord/" + e.loc.ID + "/session-activity.lock"',
                          'e.store.Binding().Objects[lock]', 'want.Kind == winsecurestore.MachineLock',
                          'setupTakeX0(filepath.Join(pd, "LandRemoteCoord", e.loc.ID), want.File)', 'defer windows.CloseHandle(h)')
        self.assert_order(run, 'e.store.BeginMaintenance(nil, verify, verify)', 'defer guard.Close()',
                          'setupTakeX0(legacy, lock)', 'setupRequire(setupService() == initial)', 'setupStop(service)')

    def test_repair_preserves_denials_before_activation(self):
        commit = helper_body('setupCommit')
        self.assert_order(commit, 'store.ReadCurrent()', 'setupCheckJournal(store)', 'loadManagedState(store, loc.ID)',
                          'openServiceWriter(store, current, s)', 'r.PreviousCurrentSHA256 = setupDigest(raw)',
                          'r.Candidate = current.Generation + 1', 'r.DenyRevision = s.History.DenyRevision',
                          'managedstate.BeginRepair(', 'errors.Is(err, fs.ErrNotExist)', 'managedstate.ImportLegacy(',
                          'managedstate.Begin(', 'setupWriteValue(e.key, "Maintenance", e.plan)',
                          'for m.Record().Phase != managedstate.Completed', 'm.Advance(e, time.Now())',
                          'case managedstate.Committed:', 'managedstate.ReadCommitted(store, loc.ID)',
                          'writer.carryRepairDenials(', 'initializeDenials(', 'winservice.CreateRunJournal(store)',
                          'setupCheckJournal(store)', 'openServiceWriter(store, c, s)', 'winservice.InstallService(',
                          'case managedstate.ServiceBound:', 'pinImage(loc.Manager)', 'pinImage(loc.Worker)',
                          'case managedstate.ManagementReady:', 'e.plan.Facts.RetirementVerified = true',
                          'setupWriteValue(e.key, "Maintenance", e.plan)',
                          'managedstate.Recover(store, loc.ID, tx, e.plan.Facts) == managedstate.VerifyOffline',
                          'current.TransactionID == tx', 'openServiceWriter(store, current, s)')
        self.assert_order(helper_body('setupRun'), 'e.loc.State = "maintenance"', 'setupWriteValue(e.public, "Locator", e.loc)',
                          'setupCommit(&e, op, prior, previous, legacy)', 'e.loc.State = "active"',
                          'setupWriteValue(e.public, "Locator", e.loc)', 'started := false',
                          'if !started', 'e.loc.State = "maintenance"', 'setupWriteValue(e.public, "Locator", e.loc)',
                          'setupCheck(s.Start())', 'svc.Running', 'started = true')

    def test_clean_reinstall_requires_verified_removal(self):
        self.assert_order(CODE, 'function PrepareCleanReinstall', r"Cleanup := ExpandConstant('{tmp}\b2-setup.exe')",
                          "'uninstall ' + QuotedPath(OldDir)", 'if ServiceState <> 0 then exit;',
                          "'purge-removed ' + QuotedPath(OldDir)", '--action cleanup-program')
        self.assert_order(helper_body('setupPurgeRemoved'), 'loc.State == "maintenance"',
                          'readAnchorValue(private, "Removed"', 'UpdateIntent', '!setupService().Installed',
                          'openMachineStore(loc)', 'BeginMaintenance', '== removed', 'setupCheckJournal',
                          'floor.Dirty', 'DisplayOwnerLock', 'DisplayRecoveryLock',
                          'binding.Objects[root].File', 'purgeTreePinned', 'registry.DeleteKey')

    def test_uninstall_rechecks_journals_before_removing_service(self):
        self.assert_order(helper_body('setupCheckJournal'), 'winservice.OpenRunJournal(store)', 'journal.ReadRunState()',
                          'setupRequire(!run.Dirty)')
        run = helper_body('setupRun')
        self.assertEqual(run.count('service.Delete()'), 1)
        self.assert_order(run, 'if uninstall', 'strings.EqualFold(e.loc.Client.Path, filepath.Join(dir, "landremote.exe"))',
                          'if args[0] == "check-uninstall" { return }', 'e.store.BeginMaintenance(',
                          'setupCheck(setupStopped())', 'setupCheckJournal(e.store)', 'loadManagedState(e.store, e.loc.ID)',
                          'setupRequire(c == current)', 'openServiceWriter(e.store, c, s)', 'if uninstall',
                          'managedstate.Recover(e.store, e.loc.ID, c.TransactionID, facts) == managedstate.VerifyOffline',
                          'setupCheck(service.Delete())', 'setupWriteValue(e.key, "Removed", c)', 'return')

    def test_retry_requires_empty_directory_and_reinstall_requires_removal_receipt(self):
        run = helper_body('setupRun')
        self.assert_order(run, 'e.loc.State == "maintenance" && errors.Is(err, registry.ErrNotExist)',
                          'readAnchorValue(e.key, "Removed", &removed)', 'setupRequire(removed == current)',
                          'if args[0] == "prepare"', 'setupPin(dir, true, true)', 'len(setupMust(os.ReadDir(dir))) == 0',
                          'e.store.BeginMaintenance(', 'setupRequire(c == current)', 'e.key.DeleteValue("Removed")',
                          'setupCommit(', 'e.loc.State = "active"')

    def test_startup_policy_and_legacy_cutover(self):
        self.assert_order(helper_body('setupLegacy'), 'argv[1] == "service-run"', 'setupRequire(!seen[name])',
                          'case "allow-temp-sas", "redact":', 'value == "true" || value == "false"',
                          'default: panic(managedstate.ErrReview)', 'parseServiceRunOptions(argv[2:])',
                          'options.serviceName == defaultServiceName', 'strings.EqualFold(options.stateDir, dir)',
                          'options.tokenFile == "" && options.signal == "" && options.pin == ""')
        self.assert_order(helper_body('setupPrevious'), 'cfg.ServiceStartName, "LocalSystem"', 'cfg.BinaryPathName == initial.BinaryPath',
                          'initial.State == "running" && cfg.StartType != mgr.StartDisabled', 'windows.DecomposeCommandLine(',
                          'StartType: initial.StartType', 'DelayedAutoStart: initial.DelayedAutoStart', 'setupLegacy(argv, legacyDir)',
                          'old.AllowTemporarySAS = options.allowTempSAS')
        self.assertNotIn('AllowTemporarySAS = true', HELPER)
        self.assert_order(helper_body('setupCommit'), 'ExePath: loc.Manager.Path',
                          'Args: []string{"service-manager", "--installation-id", loc.ID}', 'PreserveStartType: prior.Installed')
        self.assert_order(helper_body('setupRun'), 'prior = setupPrevious(', 'original = setupMust(service.Config())',
                          'winsecurestore.BeginCutover(e.plan.Domains, verify, verify)', 'managedstate.ImportLegacy(e.source)',
                          'if managed || e.public != 0',
                          'now.BinaryPathName != initial.BinaryPath || now.StartType != mgr.StartDisabled',
                          'setupStartup(service, initial.BinaryPath, original.StartType, original.DelayedAutoStart)',
                          'setupStartup(service, initial.BinaryPath, mgr.StartDisabled, false)', 'setupStop(service)',
                          'setupCommit(', 'setupRecoveryHash(service) == prior.FailureConfigHash',
                          'setupStartup(service, expected, mgr.StartAutomatic, original.DelayedAutoStart)',
                          'after.StartType == "auto"', 'setupCheck(s.Start())', 's.Query()).State != svc.Running')
        self.assertNotIn('if !prior.Installed || prior.WasRunning', HELPER)

    def test_pending_stop_and_interactive_worker_have_separate_deadlines(self):
        self.assert_order(helper_body('setupStop'), 'start := time.Now()', 's.Control(svc.Stop)', 's.Query()',
                          'q.State == svc.Stopped', 'elapsed := time.Since(start)', 'elapsed >= 45*time.Second',
                          'setupRequire(q.State == svc.StopPending && elapsed < (45+15)*time.Second)')
        self.assert_order(CODE, "RunB2Setup('commit')", 'if not IsSupervisedUpdate and (ServiceState = ServiceRunning)',
                          r"ExecAsOriginalUser(ExpandConstant('{app}\b2-setup.exe'), 'wait-ready'",
                          'ewWaitUntilTerminated, Code)', "Log(CustomMessage('WorkerNotReady'))")
        self.assert_order(helper_body('setupWaitReady'), 'context.WithTimeout(context.Background(), 15*time.Second)',
                          'exec.CommandContext(ctx, client, "service-status")', 'strings.TrimSpace(string(out)) == "management-ready"')


if __name__ == '__main__':
    unittest.main()
