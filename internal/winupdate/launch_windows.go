package winupdate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	helperName   = "landremote-update.exe"
	helperPrefix = "landremote-helper-"
	ticketName   = "elevation.json"
	downloadName = "download.exe"
	detached     = windows.CREATE_NO_WINDOW | windows.DETACHED_PROCESS
)

// Compare directory identities as well as spelling. Windows can supply a
// short 8.3 TEMP path even when GetModuleFileName returns a long app path.
func outsideInstall(install string, parents stagePins) error {
	app, err := stagePinDirectory(install)
	if err != nil {
		return err
	}
	defer app.close()
	var installed, parent windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(app.last(), &installed); err != nil {
		return err
	}
	for _, h := range parents {
		if err := windows.GetFileInformationByHandle(h, &parent); err != nil {
			return err
		}
		if installed.VolumeSerialNumber == parent.VolumeSerialNumber &&
			installed.FileIndexHigh == parent.FileIndexHigh && installed.FileIndexLow == parent.FileIndexLow {
			return errors.New("updater temp directory inside installation")
		}
	}
	return nil
}

func privateHelper(req TransactionRequest, sid string) (string, error) {
	return privateCopy(req.InstallDir, sid, req.HelperSourcePath, helperName)
}

func privateCopy(install, sid, source, leaf string) (string, error) {
	root := filepath.Clean(os.TempDir())
	pins, err := stagePinDirectory(root)
	if err != nil {
		return "", err
	}
	defer pins.close()
	if err := outsideInstall(install, pins); err != nil {
		return "", err
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + sid + ")")
	if err != nil {
		return "", err
	}
	name := helperPrefix + randomHex(16)
	h, err := stageOpen(pins.last(), name, windows.FILE_DIRECTORY_FILE, windows.FILE_READ_ATTRIBUTES, sd)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(root, name)
	exe := filepath.Join(dir, leaf)
	err = copyPrivate(source, exe)
	windows.CloseHandle(h)
	if err != nil {
		os.Remove(exe)
		os.Remove(dir)
		return "", err
	}
	return exe, nil
}

func copyPrivate(src, dst string) error {
	in, err := stageOpenSource(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	n, err := io.Copy(out, io.LimitReader(in, (2<<30)+1))
	if n == 0 || n > 2<<30 {
		err = errors.Join(err, errors.New("invalid update file size"))
	}
	return errors.Join(err, out.Close())
}

// CheckHelperV2 probes the installed helper without elevating or starting
// maintenance. The copied watcher also requires a v2-specific start frame.
func CheckHelperV2(ctx context.Context, path string) error {
	return checkHelper(ctx, path, "--protocol-version", fmt.Sprint(ProtocolVersionV2))
}

func CheckManagedHelper(ctx context.Context, path string) error {
	guard, err := pinB2Helper(path)
	if err != nil {
		return err
	}
	defer guard.close()
	return checkHelper(ctx, path, "--managed-protocol-version", fmt.Sprint(ManagedProtocolVersion))
}

func checkHelper(ctx context.Context, path, flag, expected string) error {
	if !filepath.IsAbs(path) || !strings.EqualFold(filepath.Base(path), helperName) {
		return errors.New("invalid update helper path")
	}
	image, err := stageOpenSource(path)
	if err != nil {
		return err
	}
	defer image.Close()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, flag)
	cmd.Dir = filepath.Dir(path)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	output, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(output)) != expected {
		return errors.New("incompatible update helper")
	}
	return nil
}

func launchWatcher(ctx context.Context, req TransactionRequest, sid string) (net.Conn, error) {
	return launchWatcherMode(ctx, req, sid, false)
}

func launchWatcherMode(ctx context.Context, req TransactionRequest, sid string, service bool) (net.Conn, error) {
	opID := randomHex(16)
	if req.B2Evidence != nil {
		opID = req.TransactionID
	}
	ln, t, err := listenUpdate(opID, sid)
	if err != nil {
		return nil, err
	}
	defer ln.Close()
	exe, mode := req.HelperSourcePath, "user-watch"
	if req.B2Evidence != nil {
		guard, e := pinB2Helper(exe)
		if e != nil {
			return nil, e
		}
		defer guard.close()
		mode = "user-watch-b2"
		if service {
			mode = "user-watch-service"
		}
	} else {
		exe, err = privateHelper(req, sid)
		if err != nil {
			return nil, err
		}
	}
	data, err := json.Marshal(t)
	if err != nil {
		return nil, err
	}
	// Only the bootstrap ticket crosses the anonymous stdin pipe. No
	// inherited bridge stdout, service pipe, app working directory or token.
	cmd := exec.Command(exe, mode)
	cmd.Dir = filepath.Dir(exe)
	cmd.Stdin = bytes.NewReader(data)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: detached}
	if err = cmd.Start(); err != nil {
		if req.B2Evidence == nil {
			os.Remove(exe)
			os.Remove(cmd.Dir)
		}
		return nil, err
	}
	exited := make(chan struct{})
	go func() { cmd.Wait(); close(exited) }()
	c, err := acceptChild(ctx, ln, t, uint32(cmd.Process.Pid), exited)
	if err != nil {
		return nil, err
	}
	if err = send(c, message{Kind: req.startKind(), Request: &req}); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

type shellExecuteInfo struct {
	Size, Mask                        uint32
	Window                            windows.Handle
	Verb, File, Parameters, Directory *uint16
	Show                              int32
	Instance                          windows.Handle
	IDList                            uintptr
	Class                             *uint16
	ClassKey                          windows.Handle
	HotKey                            uint32
	Icon, Process                     windows.Handle
}

var shellExecuteEx = windows.NewLazySystemDLL("shell32.dll").NewProc("ShellExecuteExW")

func runAs(exe, pipe, mode string) (windows.Handle, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	// S_FALSE means COM was already initialized with the requested model.
	if err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED); err != nil && err != syscall.Errno(1) {
		return 0, err
	}
	defer windows.CoUninitialize()
	const noCloseProcess, noAsync, noUI = 0x40, 0x100, 0x400
	si := shellExecuteInfo{Mask: noCloseProcess | noAsync | noUI, Show: windows.SW_HIDE}
	si.Size = uint32(unsafe.Sizeof(si))
	si.Verb, _ = windows.UTF16PtrFromString("runas")
	si.File, _ = windows.UTF16PtrFromString(exe)
	si.Directory, _ = windows.UTF16PtrFromString(filepath.Dir(exe))
	si.Parameters, _ = windows.UTF16PtrFromString(mode + " --pipe " + pipe)
	ok, _, err := shellExecuteEx.Call(uintptr(unsafe.Pointer(&si)))
	if ok == 0 {
		if errors.Is(err, windows.ERROR_CANCELLED) {
			return 0, ErrElevationCancelled
		}
		return 0, fmt.Errorf("request update authorization: %w", err)
	}
	if si.Process == 0 {
		return 0, errors.New("no elevated process handle")
	}
	return si.Process, nil
}

type elevatedPeer struct {
	net.Conn
	exited <-chan struct{}
}

func launchElevated(exe, sid, opID string, req TransactionRequest) (net.Conn, error) {
	ln, t, err := listenUpdate(opID, sid)
	if err != nil {
		return nil, err
	}
	defer ln.Close()
	// A standard user's download directory can deny a different UAC
	// administrator access. Give that account a private readable copy only,
	// without modifying ACLs on the original download or its parent.
	b2 := req.B2Evidence != nil
	mode := "elevated-apply"
	if b2 {
		mode = "elevated-b2"
	} else {
		if linked, err := windows.GetCurrentProcessToken().GetLinkedToken(); err == nil {
			linked.Close()
		} else {
			path := filepath.Join(filepath.Dir(exe), downloadName)
			if err := copyPrivate(req.InstallerPath, path); err != nil {
				return nil, err
			}
			req.InstallerPath = path
		}
		name := filepath.Join(filepath.Dir(exe), ticketName)
		f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return nil, err
		}
		defer os.Remove(name)
		if err = errors.Join(json.NewEncoder(f).Encode(t), f.Close()); err != nil {
			return nil, err
		}
	}
	// Pin the detached image across the UAC prompt.
	image, err := stageOpenSource(exe)
	if err != nil {
		return nil, err
	}
	defer image.Close()
	process, err := runAs(exe, t.Pipe, mode)
	if err != nil {
		return nil, err
	}
	pid, err := windows.GetProcessId(process)
	if err != nil {
		windows.CloseHandle(process)
		return nil, err
	}
	exited := make(chan struct{})
	go func() {
		event, err := windows.WaitForSingleObject(process, windows.INFINITE)
		windows.CloseHandle(process)
		if err == nil && event == windows.WAIT_OBJECT_0 {
			close(exited)
		}
	}()
	c, err := acceptChild(context.Background(), ln, t, pid, exited, b2)
	if err != nil {
		return nil, err
	}
	if err = send(c, message{Kind: req.startKind(), Request: &req}); err != nil {
		c.Close()
		return nil, err
	}
	return &elevatedPeer{Conn: c, exited: exited}, nil
}

func relaunchQt(path string, args ...string) error {
	cmd := exec.Command(path, args...)
	cmd.Dir = filepath.Dir(path)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: detached}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// A running PE image cannot normally unlink itself. Use a bounded detached
// cleanup in the original user's session, passing paths as data, never code.
// Only remove the known files and empty leaf, never recurse.
func cleanupHelper(exe string) {
	dir := filepath.Dir(exe)
	os.Remove(filepath.Join(dir, ticketName))
	os.Remove(filepath.Join(dir, downloadName))
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return
	}
	const script = `$p=$env:LANDREMOTE_HELPER_CLEANUP
for ($i=0; $i -lt 60; $i++) {
    Start-Sleep -Milliseconds 250
    try {
        [IO.File]::Delete($p)
        [IO.Directory]::Delete([IO.Path]::GetDirectoryName($p))
        break
    } catch {}
}`
	cmd := exec.Command(filepath.Join(system, "WindowsPowerShell", "v1.0", "powershell.exe"),
		"-NoProfile", "-NonInteractive", "-WindowStyle", "Hidden", "-Command", script)
	cmd.Dir = system
	cmd.Env = append(os.Environ(), "LANDREMOTE_HELPER_CLEANUP="+exe)
	// Windows PowerShell can exit without executing -Command when started
	// with DETACHED_PROCESS. Give it a hidden console and release the handle.
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW, HideWindow: true}
	if cmd.Start() == nil {
		cmd.Process.Release()
	}
}
