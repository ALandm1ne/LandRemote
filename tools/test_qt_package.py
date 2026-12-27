"""Smoke-test a *staged* Windows package; developer-only dependencies: pywin32, psutil.

Never opens the user's input desktop, sends keys, or reads existing device state.
Creates a separate desktop (without switch access) for each real GUI. Only the exact
window / process handles created by this fixture can be closed or terminated.
"""
import argparse
import base64
import ctypes
import hashlib
import json
import os
from pathlib import Path
import socket
import subprocess
import tempfile
import time
import uuid

def load_gui_dependencies():
    global psutil, pywintypes, win32api, wc, event, gui, win32pipe, proc, svc
    import psutil
    import pywintypes
    import win32api
    import win32con as wc
    import win32event as event
    import win32gui as gui
    import win32pipe
    import win32process as proc
    import win32service as svc


def check(condition, reason):
    if not condition:
        raise RuntimeError(reason)


def until(fn, description, timeout=10):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        result = fn()
        if result:
            return result
        time.sleep(0.05)
    raise TimeoutError(description)


def bridge(backend, cwd, state, env, *ops, canary=None):
    run = subprocess.run([str(backend), 'desktop-bridge', '--state-dir', str(state)],
                         input=b''.join(json.dumps({'v': 1, **op}).encode() + b'\n' for op in ops),
                         cwd=cwd, env=env, capture_output=True, timeout=8, check=True,
                         creationflags=subprocess.CREATE_NO_WINDOW)
    if canary:
        check(canary.encode() not in run.stdout and canary.encode() not in run.stderr,
              'plaintext update token in bridge output')
    replies = [json.loads(line) for line in run.stdout.splitlines()]
    check(len(replies) == len(ops), 'bridge reply count')
    return replies


def update_config_cycle(backend, cwd, state, env):
    import win32crypt
    import win32cryptcon

    canary = uuid.uuid4().hex
    snapshot = {'op': 'snapshot', 'updateSchema': 4}

    def check_disk(enabled):
        raw = (state / 'update-config.json').read_text(encoding='utf-8')
        disk = json.loads(raw)
        check(disk['schema_version'] == 4 and disk['auto_check'] is enabled and disk['auto_download'] is enabled,
              'expected explicit V4 automation preferences on disk')
        check('token' not in disk and canary not in raw and disk['protected_token'], 'unsafe update config')
        blob = base64.b64decode(disk['protected_token'], validate=True)
        _, plain = win32crypt.CryptUnprotectData(blob, None, None, None, win32cryptcon.CRYPTPROTECT_UI_FORBIDDEN)
        check(plain == canary.encode(), 'DPAPI update token round trip failed')

    # Seed a custom repository before negotiating so no official channel is polled.
    config, = bridge(backend, cwd, state, env,
                     {'op': 'set-update-config', 'repo': 'fixture/private', 'token': canary}, canary=canary)
    check(config['ok'] and config['update']['hasToken'], 'could not save update token')
    check_disk(True)
    action = {'op': 'set-update-automation', 'requestId': 'disable',
              'configRevision': config['update']['configRevision'], 'autoCheck': False, 'autoDownload': False}
    before, saved = bridge(backend, cwd, state, env, snapshot, action, canary=canary)
    check(before['ok'] and before['update']['updateNegotiated'] and before['update']['updateSchema'] == 4
          and before['update']['configRevision'] == action['configRevision'], 'V4 negotiation failed')
    receipt = saved['updateReceipt']
    check(saved['ok'] and receipt['operation'] == action['op'] and receipt['requestId'] == action['requestId']
          and receipt['applied'] and receipt['persisted'], 'automation preferences not saved')
    check_disk(False)
    # Each bridge() starts a fresh process. Re-negotiate to read the persisted preferences.
    restarted, = bridge(backend, cwd, state, env, snapshot, canary=canary)
    for reply in (saved, restarted):
        update = reply['update']
        check(reply['ok'] and update['updateNegotiated'] and update['configValid'] and update['hasToken']
              and update['autoCheck'] is False and update['autoDownload'] is False,
              'V4 update settings did not survive bridge restart')
    check_disk(False)
    print('PASS: V4 update preferences disabled and DPAPI token preserved across bridge restart')


def gui_cycle(package, cwd, state, env, crash, close_mode='exit', managed=False):
    frontend, backend = package / 'landremote-qt.exe', package / 'landremote.exe'
    name = 'LandRemotePackage-' + uuid.uuid4().hex
    rights = (wc.DESKTOP_CREATEWINDOW | wc.DESKTOP_CREATEMENU | wc.DESKTOP_READOBJECTS
              | wc.DESKTOP_WRITEOBJECTS | wc.DESKTOP_ENUMERATE)
    desktop = svc.CreateDesktop(name, 0, rights, None)
    parent = child = None
    try:
        check(svc.GetUserObjectInformation(desktop, wc.UOI_NAME) == name, 'not the new test desktop')
        startup = proc.STARTUPINFO()
        startup.lpDesktop = name
        args = subprocess.list2cmdline([str(frontend), '--state-dir', str(state)])
        parent, thread, pid, _ = proc.CreateProcess(str(frontend), args, None, None, False, 0, env, str(cwd), startup)
        thread.Close()

        def find_window():
            matches = []

            def collect(h, _):
                check(gui.GetClassName(h) != 'Shell_TrayWnd', 'unexpected Explorer on test desktop')
                if (proc.GetWindowThreadProcessId(h)[1] == pid and gui.IsWindowVisible(h)
                        and gui.GetWindowText(h) in ('LandRemote', 'LandRemote · 设备工作台')):
                    matches.append(h)
                return True

            win32api.SetLastError(0)
            gui.EnumDesktopWindows(desktop, collect, None)
            return matches[0] if matches else None

        hwnd = until(find_window, 'Qt/QML management window not visible on private desktop')
        key = hashlib.sha256(str(state).lower().encode('utf-8')).hexdigest()[:16]

        def status_pipe_ready():
            try:
                win32pipe.WaitNamedPipe(r'\\.\pipe\LandRemote-status-' + key, 100)
                return True
            except pywintypes.error as exc:
                if exc.winerror not in (2, 121, 231):
                    raise
                return False

        until(status_pipe_ready, 'real resident did not start')
        direct = [p for p in psutil.Process(pid).children() if Path(p.exe()) == backend]
        check(len(direct) == 1, 'not exactly one adjacent production backend')
        child = win32api.OpenProcess(wc.SYNCHRONIZE | 0x1000, False, direct[0].pid)
        observed = {Path(proc.GetModuleFileNameEx(parent, m)) for m in proc.EnumProcessModulesEx(parent, 3)}
        libs = {p for p in observed if p.name.lower().startswith('qt6') or p.name.lower() == 'qwindows.dll'}
        check({'qwindows.dll', 'qt6quick.dll', 'qt6core.dll'} <= {p.name.lower() for p in libs}, 'Windows QPA/Qt Quick not loaded')
        check(all(p.is_relative_to(package) for p in libs), 'Qt runtime came from outside the package')
        # Only this fixture's child may receive this exact handle. A handle
        # without a working management model must never replace the indicator.
        check(direct[0].environ().get('LANDREMOTE_HOST_WINDOW') == str(hwnd), 'wrong GUI handle in owned child')
        get_prop = ctypes.windll.user32.GetPropW
        get_prop.argtypes = [ctypes.c_void_p, ctypes.c_wchar_p]
        get_prop.restype = ctypes.c_void_p
        def owns_host_controls():
            return get_prop(hwnd, 'LandRemote.HostControls.v1') == 1

        if managed:
            until(owns_host_controls, 'working host controls did not mark the workbench HWND')
        else:
            check(not owns_host_controls(), 'unconfigured workbench claimed the sharing indicator')
        # The active resident answers the read-only status CLI: no new socket or identity.
        status = subprocess.run(
            [str(backend), 'paired-status', '--json', '--state-dir', str(state), '--timeout', '2s'],
            cwd=cwd, env=env, capture_output=True, timeout=5, creationflags=subprocess.CREATE_NO_WINDOW,
        )
        status_obj = json.loads(status.stdout)
        check(status_obj['version'] == 1 and status_obj['devices'] == [], 'unexpected devices in fixture')
        if not managed:
            check(status.returncode != 0 and status_obj['complete'] is False,
                  'expected an incomplete v1 status for the unconfigured identity')
        busy, quit_reply = bridge(backend, cwd, state, env, {'op': 'snapshot'}, {'op': 'quit'})
        check(busy['code'] == 'resident-in-use' and not busy['ok'] and quit_reply['ok'], 'second instance took ownership')
        check(event.WaitForSingleObject(child, 0) == wc.WAIT_TIMEOUT, 'second instance displaced owner')
        if close_mode == 'hide':
            # Give the real Qt poller time to apply its first successful snapshot.
            time.sleep(2.2)
        if crash:
            proc.TerminateProcess(parent, 59)  # our own synthetic run only; backend must exit cleanly on EOF
        else:
            gui.PostMessage(hwnd, wc.WM_CLOSE, 0, 0)  # the real QML onClosing / explicit exit preference
        check(event.WaitForSingleObject(parent, 8000) == 0, 'management window did not exit')
        check(proc.GetExitCodeProcess(parent) == (59 if crash else 0), 'unexpected management exit code')
        check(event.WaitForSingleObject(child, 8000) == 0 and proc.GetExitCodeProcess(child) == 0, 'resident did not exit cleanly')
        ready = bridge(backend, cwd, state, env, {'op': 'snapshot'})[0]
        check(ready['ok'] and ready['closeMode'] == close_mode and ready['devices'] == [], 'identity lease not released')
        action = 'parent EOF' if crash else ('X/no tray' if close_mode == 'hide' else 'X/exit preference')
        print(f'PASS: packaged Windows QPA/QML + one production child, empty status, second owner refused; {action} released child and lease')
        if managed:
            print('PASS: reachable real workbench marked the exact HWND passed to the production child (no peer/capture)')
    finally:
        if parent is not None:
            if event.WaitForSingleObject(parent, 0) == wc.WAIT_TIMEOUT:
                proc.TerminateProcess(parent, 60)
                event.WaitForSingleObject(parent, 5000)
            parent.Close()
        if child is not None:
            try:
                check(event.WaitForSingleObject(child, 5000) == 0, 'owned backend still running after failure')
            finally:
                child.Close()
        desktop.CloseDesktop()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('package', type=Path)
    parser.add_argument('--b2-channel', action='store_true',
                        help='require the dedicated B2 service manager in the staged package')
    parser.add_argument('--offline-version', metavar='VERSION',
                        help='check staged binaries and runtime files without starting GUI, bridge or SCM')
    args = parser.parse_args()
    package = args.package.resolve(strict=True)
    for name in ('LICENSE', 'NOTICE', 'THIRD_PARTY_NOTICES.md', 'LICENSES/LGPL-3.0-only.txt', 'LICENSES/QT_THIRD_PARTY_NOTICES.md'):
        check((package / name).is_file() and (package / name).stat().st_size > 0, f'missing compliance file {name}')
    check((package / 'fonts').is_dir(), 'missing fonts directory')
    for name in (
        'Inter-Regular.ttf', 'Inter-Medium.ttf', 'Inter-SemiBold.ttf', 'Inter-OFL.txt',
        'JetBrainsMono-Regular.ttf', 'JetBrainsMono-Medium.ttf', 'JetBrainsMono-OFL.txt',
        'NotoSansSC-Regular.otf', 'NotoSansSC-Medium.otf', 'NotoSansSC-OFL.txt',
    ):
        check((package / 'fonts' / name).is_file() and (package / 'fonts' / name).stat().st_size > 0, f'missing font asset {name}')
    images = {p.relative_to(package).as_posix() for p in package.rglob('*.exe')}
    expected = {'landremote.exe', 'landremote-qt.exe', 'landremote-update.exe'}
    if args.b2_channel:
        expected.add('landremote-service.exe')
    check(images == expected, 'unexpected packaged executables')
    for module in ('QtQuick/Controls/Basic', 'QtQuick/Layouts', 'QtQuick/Window'):
        check((package / 'qml' / module / 'qmldir').is_file(), f'missing viewer QML module {module}')
    if args.offline_version:
        version = args.offline_version.removeprefix('v')
        check(version and version.isascii(), 'expected an ASCII version')
        for name, encoding in [('landremote.exe', 'ascii'), ('landremote-qt.exe', 'utf-16-le')]:
            check((version + '\0').encode(encoding) in (package / name).read_bytes(),
                  f'{name} missing embedded version {version}')
        for runtime in ('qt.conf', 'platforms/qwindows.dll', 'Qt6Core.dll', 'Qt6Quick.dll'):
            check((package / runtime).is_file(), f'missing runtime {runtime}')
        print(f'PASS: staged executable set, Qt runtime, QML modules and embedded version {version} in both binaries')
        return
    load_gui_dependencies()
    with tempfile.TemporaryDirectory(prefix='LandRemote-package-') as tmp:
        cwd = Path(tmp).resolve()
        state = cwd / 'isolated identity'
        drop = ('LANDREMOTE_', 'QML', 'QT_', 'QSG_', 'QTWEBENGINE')
        env = {k: v for k, v in os.environ.items() if not k.upper().startswith(drop)}
        env.update(LOCALAPPDATA=str(cwd / 'Local'), APPDATA=str(cwd / 'Roaming'),
                   ProgramData=str(cwd / 'ProgramData'), PATH=str(Path(os.environ['SystemRoot']) / 'System32'), QML_DISABLE_DISK_CACHE='1')
        snap, pref = bridge(package / 'landremote.exe', cwd, state, env, {'op': 'snapshot'}, {'op': 'set-close', 'mode': 'exit'})
        check(snap['ok'] and snap['devices'] == [] and snap['closeMode'] == 'hide' and not snap['canDisconnect'], 'bad first snapshot')
        check(pref['ok'] and pref['closeMode'] == 'exit', 'could not persist close mode')
        update_config_cycle(package / 'landremote.exe', cwd, state, env)
        gui_cycle(package, cwd, state, env, crash=False)
        gui_cycle(package, cwd, state, env, crash=True)
        pref = bridge(package / 'landremote.exe', cwd, state, env, {'op': 'set-close', 'mode': 'hide'})[0]
        check(pref['ok'] and pref['closeMode'] == 'hide', 'could not restore default setting')
        gui_cycle(package, cwd, state, env, crash=False, close_mode='hide')
        # Bound but deliberately not listening. The host initializes its local
        # policy, but cannot reach a signaling server or accept a session.
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as reserved:
            reserved.bind(('127.0.0.1', 0))
            own_url = f'wss://127.0.0.1:{reserved.getsockname()[1]}'
            gui_cycle(package, cwd, state, {**env, 'LANDREMOTE_SIGNAL_URL': own_url},
                      crash=False, close_mode='hide', managed=True)


if __name__ == '__main__':
    main()
