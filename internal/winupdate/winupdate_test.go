//go:build windows

package winupdate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

// Stand in for a detached helper without ever issuing a real UAC prompt.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "user-watch" && os.Getenv("LANDREMOTE_TEST_WATCHER") == "1" {
		t, err := readTicket(os.Stdin)
		if err != nil {
			os.Exit(2)
		}
		c, err := dialParent(t, false)
		if err != nil {
			os.Exit(3)
		}
		start, err := receive(c)
		exe, _ := os.Executable()
		if err != nil || start.Kind != "start" || start.Request == nil || inside(start.Request.InstallDir, exe) {
			os.Exit(4)
		}
		send(c, failure(ErrElevationCancelled))
		c.Close()
		cleanupHelper(exe)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func inside(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}

func TestAbortPendingElevation(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	h := &TransactionHandle{conn: a}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- h.WaitElevationReady(ctx) }()
	// A partial frame proves the reader is waiting for the UAC response.
	b.SetWriteDeadline(time.Now().Add(time.Second))
	if _, err := b.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := h.Abort(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("wait survived abort: %v", err)
	}
	if err := h.Commit(ctx, nil); err == nil {
		t.Fatal("committed an abandoned update")
	}
}

func TestProtocolAuthentication(t *testing.T) {
	tk := ticket{OpID: randomHex(16), AuthToken: randomHex(32)}
	good := message{Kind: "hello", OpID: tk.OpID, AuthToken: tk.AuthToken}
	var buf bytes.Buffer
	if err := send(&buf, good); err != nil {
		t.Fatal(err)
	}
	got, err := receive(&buf)
	if err != nil || tk.authenticate(got) != nil {
		t.Fatal("valid handshake rejected", err)
	}
	for _, bad := range []message{
		{Kind: "hello", OpID: tk.OpID, AuthToken: randomHex(32)},
		{Kind: "hello", OpID: randomHex(16), AuthToken: tk.AuthToken},
		{Kind: "commit", OpID: tk.OpID, AuthToken: tk.AuthToken},
	} {
		if tk.authenticate(bad) == nil {
			t.Fatal("accepted incorrect credentials")
		}
	}
	if _, err := receive(bytes.NewReader(binary.LittleEndian.AppendUint32(nil, maxFrame+1))); err == nil {
		t.Fatal("accepted oversized frame")
	}
}

func TestLocalPipeChecksClientPIDAndSecret(t *testing.T) {
	info, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	var session uint32
	if windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session) != nil || session == 0 {
		t.Skip("no interactive session")
	}
	for _, mode := range []string{"correct", "wrong-token", "wrong-pid"} {
		t.Run(mode, func(t *testing.T) {
			ln, tk, err := listenUpdate(randomHex(16), info.User.Sid.String())
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				c, err := winio.DialPipeContext(ctx, tk.Pipe)
				if err == nil {
					defer c.Close()
					secret := tk.AuthToken
					if mode == "wrong-token" {
						secret = randomHex(32)
					}
					err = send(c, message{Kind: "hello", OpID: tk.OpID, AuthToken: secret})
				}
				done <- err
			}()
			pid := tk.ServerPID
			if mode == "wrong-pid" {
				pid++
			}
			c, err := acceptChild(ctx, ln, tk, pid, nil)
			if c != nil {
				c.Close()
			}
			if clientErr := <-done; clientErr != nil && mode != "wrong-pid" {
				t.Fatal(clientErr)
			}
			if (mode == "correct") != (err == nil) {
				t.Fatalf("peer check: %v", err)
			}
		})
	}
}

func TestDetachedWatcherCancellation(t *testing.T) {
	sid, err := interactiveUser()
	if err != nil {
		t.Skipf("needs medium-integrity interactive session: %v", err)
	}
	root := t.TempDir()
	t.Setenv("TMP", root)
	t.Setenv("TEMP", root)
	t.Setenv("LANDREMOTE_TEST_WATCHER", "1")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	req := TransactionRequest{InstallDir: filepath.Dir(self), HelperSourcePath: self}
	c, err := launchWatcher(t.Context(), req, sid)
	if err != nil {
		t.Fatal(err)
	}
	h := TransactionHandle{conn: c}
	if err := h.WaitElevationReady(t.Context()); !errors.Is(err, ErrElevationCancelled) {
		t.Fatal(err)
	}
	if err := h.Commit(t.Context(), nil); err == nil {
		t.Fatal("committed without elevation")
	}
	if err := h.Abort(t.Context()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(12 * time.Second)
	for {
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) == 0 {
			break
		}
		if time.Now().After(deadline) {
			for _, entry := range entries {
				files, _ := os.ReadDir(filepath.Join(root, entry.Name()))
				t.Errorf("left over %s, contents %v", entry.Name(), files)
			}
			t.Fatal("detached copy not cleaned up")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestInvalidRequests(t *testing.T) {
	root := t.TempDir()
	req := TransactionRequest{InstallDir: root, QtExeName: "landremote-qt.exe",
		InstallerPath: filepath.Join(root, "setup.exe"), ExpectedSHA256: randomHex(32), TargetVersion: "v1.2.3-beta.1+2",
		HelperSourcePath: filepath.Join(root, helperName), StateDir: root, WatchPIDs: []uint32{123}}
	if err := validateRequest(req); err != nil {
		t.Fatal(err)
	}
	req.StateDir = `\\?\` + root
	if err := validateRequest(req); err != nil || statePath(req.StateDir) != root {
		t.Fatal("canonical workbench state directory rejected", err)
	}
	for _, change := range []func(*TransactionRequest){
		func(r *TransactionRequest) { r.QtExeName = `..\other.exe` },
		func(r *TransactionRequest) { r.HelperSourcePath = filepath.Join(root, "unrelated.exe") },
		func(r *TransactionRequest) { r.TargetVersion = `1.2.3\malicious` },
		func(r *TransactionRequest) { r.ExpectedSHA256 = strings.Repeat("A", 64) },
		func(r *TransactionRequest) { r.StateDir = `\\server\share` },
	} {
		r := req
		change(&r)
		if validateRequest(r) == nil {
			t.Fatal("accepted invalid request")
		}
	}
}

func sharedLock(file windows.Handle, offset uint32) error {
	return windows.LockFileEx(file, windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{Offset: offset})
}
func unlockShared(file windows.Handle, offset uint32) error {
	return windows.UnlockFileEx(file, 0, 1, 0, &windows.Overlapped{Offset: offset})
}

func TestLockHandoff(t *testing.T) {
	dir := t.TempDir()
	other, err := openMaintenance(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer other.close()
	if err = sharedLock(other.file, activeByte); err != nil {
		t.Fatal(err)
	}
	locks, err := reserveMaintenance(dir, serviceSnapshot{})
	if err != nil {
		t.Fatal(err)
	}
	defer locks.close()
	if err = sharedLock(other.file, admissionByte); !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		t.Fatalf("admitted during maintenance: %v", err)
	}
	if err = locks[0].acquire(activeByte, time.Now()); !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		t.Fatalf("committed with active lease: %v", err)
	}
	released := make(chan error, 1)
	go func() { time.Sleep(100 * time.Millisecond); released <- unlockShared(other.file, activeByte) }()
	if err = locks[0].acquire(activeByte, time.Now().Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err = <-released; err != nil {
		t.Fatal(err)
	}
	if err = other.acquire(activeByte, time.Now()); !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		t.Fatalf("byte 0 not held: %v", err)
	}
	if err = locks[0].release(activeByte); err != nil {
		t.Fatal(err)
	}
	if err = other.acquire(activeByte, time.Now()); err != nil {
		t.Fatalf("Setup cannot acquire byte 0: %v", err)
	}
	if err = sharedLock(other.file, admissionByte); !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		t.Fatal("admitted during Setup")
	}
	if err = locks.close(); err != nil {
		t.Fatal(err)
	}
	if err = sharedLock(other.file, admissionByte); err != nil {
		t.Fatal("admission not restored", err)
	}
	unlockShared(other.file, admissionByte)
}

func TestSeparateServiceAndDesktopLocks(t *testing.T) {
	desktop, service := t.TempDir(), t.TempDir()
	scm := serviceSnapshot{Installed: true, BinaryPath: windows.ComposeCommandLine([]string{"landremote.exe", "service-run", "--state-dir", service})}
	locks, err := reserveMaintenance(`\\?\`+desktop, scm)
	if err != nil {
		t.Fatal(err)
	}
	defer locks.close()
	if len(locks) != 2 {
		t.Fatal("service not reserved")
	}
	for _, dir := range []string{desktop, service} {
		peer, err := openMaintenance(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer peer.close()
		if err = sharedLock(peer.file, admissionByte); !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			t.Fatal("unexpected session admission", err)
		}
	}
	scm.BinaryPath = windows.ComposeCommandLine([]string{"landremote.exe", "service-run", "--state-dir", desktop})
	locks.close()
	shared, err := reserveMaintenance(`\\?\`+desktop, scm)
	if err != nil {
		t.Fatal(err)
	}
	defer shared.close()
	if len(shared) != 1 {
		t.Fatal("duplicate lock on canonical state directory")
	}
}

// Only the synthetic child branch executes in the process launched by these
// tests. It never runs LandRemote, Setup, or an SCM command.
func TestUpdateChild(t *testing.T) {
	switch os.Getenv("LANDREMOTE_TEST_CHILD") {
	case "wait":
		io.Copy(io.Discard, os.Stdin)
	case "setup":
		if os.Getenv("LANDREMOTE_UPDATE_STATE_DIR") != os.Getenv("LANDREMOTE_TEST_STATE") {
			os.Exit(21)
		}
		os.Exit(3010)
	case "timeout":
		time.Sleep(20 * time.Second)
	}
}

func TestWatchedChild(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestUpdateChild$")
	cmd.Env = append(os.Environ(), "LANDREMOTE_TEST_CHILD=wait")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	p := make(processSet)
	defer p.close()
	pid := uint32(cmd.Process.Pid)
	if err = p.add([]uint32{pid, pid}); err != nil || len(p) != 1 {
		t.Fatal("watch handles", len(p), err)
	}
	if err = p.wait(25 * time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("did not block for child", err)
	}
	stdin.Close()
	if err = p.wait(10 * time.Second); err != nil {
		t.Fatal(err)
	}
	if err = cmd.Wait(); err != nil {
		t.Fatal(err)
	}
}

func TestRunStagedSyntheticProcess(t *testing.T) {
	req, security := stageFixture(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	req.InstallerPath = exe
	req.ExpectedSHA256 = fmt.Sprintf("%x", sha256.Sum256(data))
	stage, err := stageInstallerAt(req, stageTestID, t.TempDir(), security)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.close()
	state := filepath.Join(t.TempDir(), "custom dir")
	t.Setenv("LANDREMOTE_TEST_CHILD", "setup")
	t.Setenv("LANDREMOTE_TEST_STATE", state)
	t.Setenv("LANDREMOTE_UPDATE_STATE_DIR", "stale value")
	args := []string{"-test.run=^TestUpdateChild$"}
	code, err := runSetup(stage.path, state, args, 10*time.Second)
	if err != nil || code != 3010 {
		t.Fatalf("synthetic process code=%d error=%v", code, err)
	}
	t.Setenv("LANDREMOTE_TEST_CHILD", "timeout")
	if _, err = runSetup(stage.path, state, args, 50*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("job did not time out", err)
	}
}

func TestApplyLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name        string
		code        uint32
		launchErr   error
		recoveryErr error
	}{
		{name: "success"},
		{name: "reboot", code: 3010},
		{name: "failed", code: 42},
		{name: "launch failure", launchErr: windows.ERROR_ACCESS_DENIED},
		{name: "abort"},
		{name: "disconnect"},
		{name: "setup and service failed", code: 5, recoveryErr: windows.ERROR_SERVICE_NOT_ACTIVE},
		{name: "setup and worker failed", code: 5, recoveryErr: errWorkerNotReady},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, sd := stageFixture(t)
			req.InstallDir = t.TempDir()
			req.StateDir = t.TempDir()
			stageRoot := t.TempDir()
			var ran, recovered bool
			ops := applyOps{
				stage: func(r TransactionRequest, id string) (*stagedInstaller, error) {
					return stageInstallerAt(r, id, stageRoot, sd)
				},
				snapshot: func() (serviceSnapshot, error) {
					return serviceSnapshot{Installed: true, State: "running", StartType: "manual",
						BinaryPath: windows.ComposeCommandLine([]string{filepath.Join(req.InstallDir, "landremote.exe"), "service-run", "--state-dir", req.StateDir})}, nil
				},
				setup: func(path, dir string, args []string, d time.Duration) (uint32, error) {
					ran = true
					const want = "/VERYSILENT /SUPPRESSMSGBOXES /SP- /NORESTART /NORESTARTAPPLICATIONS /NOCLOSEAPPLICATIONS /SUPERVISEDUPDATE /RESTARTEXITCODE=3010 /MERGETASKS=!desktopicon"
					if !inside(stageRoot, path) || dir != req.StateDir || strings.Join(args, " ") != want || d != 5*time.Minute {
						t.Error("wrong Setup invocation")
					}
					l, err := openMaintenance(dir)
					if err != nil {
						return 0, err
					}
					defer l.close()
					if err = l.acquire(activeByte, time.Now()); err != nil {
						t.Error("byte 0 not released", err)
					}
					if err = sharedLock(l.file, admissionByte); !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
						t.Error("byte 1 not protected", err)
					}
					return tc.code, tc.launchErr
				},
				recover: func(ctx context.Context, before serviceSnapshot, r TransactionRequest, _ func(context.Context, string) error) error {
					recovered = true
					if !ran || before.State != "running" {
						t.Error("missing pre-install state")
					}
					locks, err := reserveMaintenance(r.StateDir, serviceSnapshot{})
					if err != nil {
						t.Error("admission still blocked", err)
						return err
					}
					return errors.Join(locks.close(), tc.recoveryErr)
				},
			}
			a, b := net.Pipe()
			defer a.Close()
			done := make(chan error, 1)
			go func() { defer b.Close(); done <- applyUpdate(b, req, stageTestID, ops) }()
			a.SetDeadline(time.Now().Add(5 * time.Second))
			ready, err := receive(a)
			if err != nil || ready.Kind != "elevation_ready" {
				t.Fatal(ready, err)
			}
			committed := tc.name != "abort" && tc.name != "disconnect"
			setupFailed := tc.launchErr != nil || tc.code != 0 && tc.code != 3010
			switch tc.name {
			case "disconnect":
				a.Close()
			case "abort":
				h := TransactionHandle{conn: a, ready: true}
				if err = h.Abort(t.Context()); err != nil {
					t.Fatal(err)
				}
			default:
				if err = send(a, message{Kind: "commit"}); err != nil {
					t.Fatal(err)
				}
				if m, err := receive(a); err != nil || m.Kind != "handoff_committed" {
					t.Fatal(m, err)
				} else if remaining := time.Until(time.UnixMilli(m.ExitDeadline)); remaining > 40*time.Second || remaining < 35*time.Second {
					t.Fatal("unexpected desktop exit budget", remaining)
				}
				m, err := receive(a)
				if err != nil || m.Kind != "install_done" || m.RebootRequired != (tc.code == 3010) ||
					m.Success != (!setupFailed && tc.recoveryErr == nil) || (!m.Success && m.Detail == "") {
					t.Fatal(m, err)
				}
				if tc.launchErr == nil && (m.ExitCode == nil || *m.ExitCode != tc.code) {
					t.Fatal("exit code lost")
				}
				if !m.ServiceRequired || m.WorkerReady != (tc.recoveryErr == nil) ||
					m.ServiceRestored != (tc.recoveryErr == nil || tc.recoveryErr == errWorkerNotReady) ||
					setupFailed && m.Outcome != "setup_failed" || tc.code == 3010 && m.Outcome != "reboot_required" {
					t.Fatal("recovery result lost", m)
				}
			}
			err = <-done
			if (err != nil) != (tc.name == "disconnect" || setupFailed || tc.recoveryErr != nil) {
				t.Fatal(err)
			}
			if ran != committed || recovered != committed {
				t.Fatal("unexpected setup/recovery", ran, recovered)
			}
			if entries, err := os.ReadDir(stageRoot); err != nil || len(entries) != 0 {
				t.Fatal("dirty staging", err)
			}
			locks, err := reserveMaintenance(req.StateDir, serviceSnapshot{})
			if err != nil {
				t.Fatal("leaked admission lock", err)
			}
			locks.close()
		})
	}
}

func TestWatchRelaunch(t *testing.T) {
	for _, mode := range []string{"normal", "failed", "crash", "abort", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			req := TransactionRequest{InstallDir: t.TempDir(), StateDir: filepath.Join(t.TempDir(), "custom state"), CustomStateDir: mode != "normal", QtExeName: "landremote-qt.exe"}
			var child *exec.Cmd
			var stdin io.WriteCloser
			if mode == "crash" {
				exe, err := os.Executable()
				if err != nil {
					t.Fatal(err)
				}
				child = exec.CommandContext(t.Context(), exe, "-test.run=^TestUpdateChild$")
				child.Env = append(os.Environ(), "LANDREMOTE_TEST_CHILD=wait")
				stdin, err = child.StdinPipe()
				if err != nil {
					t.Fatal(err)
				}
				defer stdin.Close()
				if err = child.Start(); err != nil {
					t.Fatal(err)
				}
				req.WatchPIDs = []uint32{uint32(child.Process.Pid)}
			}
			bridge, watch := net.Pipe()
			elevated, client := net.Pipe()
			defer bridge.Close()
			defer elevated.Close()
			done := make(chan error, 1)
			var launched []string
			go func() {
				defer watch.Close()
				defer client.Close()
				_, err := watchUpdate(watch, client, req, func(path string, args ...string) error {
					launched = append([]string{path}, args...)
					return nil
				})
				done <- err
			}()
			go func() {
				defer elevated.Close()
				if mode == "cancelled" {
					send(elevated, failure(ErrElevationCancelled))
					return
				}
				send(elevated, message{Kind: "elevation_ready"})
				action, err := receive(elevated)
				if err != nil {
					return
				}
				if action.Kind == "abort" {
					send(elevated, message{Kind: "aborted"})
					return
				}
				if !slices.Equal(action.WatchPIDs, []uint32{111, 222}) {
					t.Error("lost extra PIDs")
				}
				send(elevated, message{Kind: "handoff_committed"})
				if mode != "crash" {
					send(elevated, message{Kind: "install_done", Success: mode == "normal", Detail: "test"})
				}
			}()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			h := TransactionHandle{conn: bridge}
			err := h.WaitElevationReady(ctx)
			if mode == "cancelled" {
				if !errors.Is(err, ErrElevationCancelled) {
					t.Fatal(err)
				}
			} else if err != nil {
				t.Fatal(err)
			} else if mode == "abort" {
				if err = h.Abort(ctx); err != nil {
					t.Fatal(err)
				}
			} else if err = h.Commit(ctx, []uint32{111, 222}); err != nil {
				t.Fatal(err)
			}
			if err = h.Abort(ctx); err != nil {
				t.Fatal(err)
			}
			if child != nil {
				select {
				case <-done:
					t.Fatal("relaunched before the old desktop exited")
				case <-time.After(150 * time.Millisecond):
				}
				stdin.Close()
				if err = child.Wait(); err != nil {
					t.Fatal(err)
				}
			}
			if err = <-done; (err != nil) != (mode == "failed" || mode == "crash" || mode == "cancelled") {
				t.Fatal(err)
			}
			var want []string
			if mode != "cancelled" && mode != "abort" {
				want = []string{filepath.Join(req.InstallDir, req.QtExeName)}
				if req.CustomStateDir {
					want = append(want, "--state-dir", req.StateDir)
				}
			}
			if !slices.Equal(launched, want) {
				t.Fatalf("launch=%q want=%q", launched, want)
			}
		})
	}
}
