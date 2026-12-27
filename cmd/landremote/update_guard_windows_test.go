package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/windows"

	"landremote/internal/rendezvous"
	"landremote/internal/winmedia"
	"landremote/internal/winupdate"
)

func maintenanceResident(t *testing.T, dir string) *residentRun {
	t.Helper()
	router := newSignalRouter(t.Context(), nil)
	router.dir = dir
	r := &residentRun{ctx: t.Context(), host: newHostDaemon(nil, nil, nil), router: router}
	if s, err := r.beginMaintenance(); err != nil || !s.Active {
		t.Fatal("begin maintenance", s, err)
	}
	return r
}

func checkMaintenanceGates(t *testing.T, r *residentRun, blocked bool) {
	t.Helper()
	if s := r.host.MaintenanceStatus(); s.Active != blocked {
		t.Fatalf("host maintenance = %+v, want blocked=%t", s, blocked)
	}
	_, release, err := r.router.openViewer(t.Context(), "peer")
	if release != nil {
		release()
	}
	if blocked && !errors.Is(err, errUpdateMaintenanceActive) || !blocked && err != nil {
		t.Fatalf("open viewer: %v, want blocked=%t", err, blocked)
	}
}

func TestMaintenanceOrphanAfterBridgeEOF(t *testing.T) {
	const key = "LANDREMOTE_TEST_MAINTENANCE_HELPER"
	if dir := os.Getenv(key); dir != "" {
		if _, err := acquireMaintenanceAdmissionLock(dir); err != nil {
			t.Fatal(err)
		}
		fmt.Println("locked")
		if _, err := bufio.NewReader(os.Stdin).ReadByte(); !errors.Is(err, io.EOF) {
			t.Fatal("expected bridge EOF", err)
		}
		os.Exit(0) // the kernel must release byte 1 without running any defers
	}
	for _, state := range []string{"draining", "drained", "failed"} {
		t.Run(state, func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMaintenanceOrphanAfterBridgeEOF$")
			cmd.Env = append(os.Environ(), key+"="+dir)
			bridge, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			ready, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				bridge.Close()
				if cmd.ProcessState == nil {
					cmd.Wait()
				}
			}()
			if line, err := bufio.NewReader(ready).ReadString('\n'); err != nil || line != "locked\n" {
				t.Fatal("helper lock failed", line, err)
			}
			synctest.Test(t, func(t *testing.T) {
				r := maintenanceResident(t, dir)
				id := r.host.MaintenanceStatus().ID
				switch state {
				case "drained":
					r.host.completeMaintenance(DisplayCleanupResult{}, nil, id)
				case "failed":
					r.host.completeMaintenance(DisplayCleanupResult{Pending: true}, nil, id)
				}
				synctest.Sleep(10 * time.Second)
				s := r.host.MaintenanceStatus()
				if s.State != state {
					t.Fatalf("lost %s while helper owns lock: %+v", state, s)
				}
				checkMaintenanceGates(t, r, true)
				bridge.Close()
				if err := cmd.Wait(); err != nil {
					t.Fatal(err)
				}
				synctest.Sleep(2 * time.Second)
				checkMaintenanceGates(t, r, false)
				if state == "failed" && (s.Error == "" || r.host.maintenance.Error != s.Error) {
					t.Fatal("orphan recovery erased the display failure")
				}
				if state == "draining" {
					r.host.completeMaintenance(DisplayCleanupResult{Pending: true}, nil, id)
					if r.host.maintenance.Error == "" || r.host.MaintenanceStatus().Active {
						t.Fatal("late restoration failure lost or gate reactivated")
					}
				}
				session, err := acquireSessionLease(dir)
				if err != nil {
					t.Fatal("lease still blocked", err)
				}
				session()
			})
		})
	}
}

func TestMaintenanceReopensSignedHelloWithoutRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		host, _ := rendezvous.NewEphemeralIdentity()
		peer, _ := rendezvous.NewEphemeralIdentity()
		store, _ := pairStores(t, host, peer)
		sig := newTestSignal()
		router := newSignalRouter(ctx, sig)
		router.dir = filepath.Dir(store.path)
		go router.Run(ctx)
		d := newHostDaemon(host, store, router.host)
		d.lanIP = testPrivateAddr(host, peer).String()
		d.probeDesktop = func() string { return hostOrdinaryDesktop }
		r := &residentRun{ctx: ctx, host: d, router: router}
		go d.Run(ctx, PairedVideoHostConfig{Source: "pattern", Policy: tempPolicy(t), PolicyPoll: time.Hour})
		defer func() { cancel(); <-d.done }()
		hello := func(epoch uint64, want string) {
			t.Helper()
			e, err := rendezvous.SignEnvelope(peer, host.DeviceID, rendezvous.KindHello, "orphan", epoch, 0,
				rendezvous.VideoHelloPayload{Video: true}, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			sig.in <- rendezvous.RelayMessage{From: peer.DeviceID, Envelope: e}
			for {
				reply := simAwait(t, ctx, sig.out).Envelope
				if reply.Kind == rendezvous.KindHostStatus {
					continue
				}
				if reply.Kind != want || reply.SessionID != e.SessionID || rendezvous.VerifyEnvelope(reply, host.Public, host.DeviceID, peer.DeviceID, time.Now()) != nil {
					t.Fatalf("HELLO %d got %s, want signed %s", epoch, reply.Kind, want)
				}
				return
			}
		}
		hello(1, rendezvous.KindReady)
		unlock, err := acquireMaintenanceAdmissionLock(router.dir)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		// A one-shot workbench connection is supposed to close after Begin.
		w := workbenchBackend{ctx: ctx, dial: func(context.Context) (workbenchConn, error) {
			client, server := net.Pipe()
			go func() {
				defer server.Close()
				serveWorkbenchConn(ctx, server, r, func() bool { return true })
			}()
			return client, nil
		}}
		if _, err := w.beginMaintenance(); err != nil {
			t.Fatal(err)
		}
		synctest.Sleep(2 * time.Second)
		hello(2, rendezvous.KindBye)
		unlock() // no Abort RPC or follow-up status request
		synctest.Sleep(1500 * time.Millisecond)
		if !d.Snapshot().Ready {
			t.Fatal("readiness did not refresh after the owner disappeared")
		}
		hello(3, rendezvous.KindReady)
	})
}

func TestMaintenanceHandoffAndProbeFailure(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	synctest.Test(t, func(t *testing.T) {
		if !isMaintenanceAdmissionActive(dir) {
			t.Fatal("missing directory reported idle")
		}
		r := maintenanceResident(t, dir)
		synctest.Sleep(2 * time.Second)
		checkMaintenanceGates(t, r, true) // missing directory is not proof of unlock
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		setup, err := acquireExclusiveSessionGuard(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer setup()
		synctest.Sleep(2 * time.Second)
		checkMaintenanceGates(t, r, true) // Setup still owns byte 0
		next, err := acquireMaintenanceAdmissionLock(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer next()
		setup()
		r.abortMaintenance()
		if _, err := r.beginMaintenance(); err != nil {
			t.Fatal(err)
		}
		synctest.Sleep(2 * time.Second)
		checkMaintenanceGates(t, r, true)
		next()
		synctest.Sleep(2 * time.Second)
		checkMaintenanceGates(t, r, false)
	})
}

func TestMaintenanceStaleProbeCannotClearNextBegin(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		session, err := acquireSessionLease(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer session()
		r := maintenanceResident(t, dir)
		first := r.maintenanceWatch
		firstID := r.host.MaintenanceStatus().ID
		// Model a probe waiting for router.mu while an abort and a fresh
		// request are processed. Its proof belongs only to the first Begin.
		release, err := winupdate.LockMaintenanceRecovery(dir)
		if err != nil {
			t.Fatal("shared lifetime lease blocked the probe", err)
		}
		defer release()
		if end, err := acquireMaintenanceAdmissionLock(dir); err == nil {
			end()
			t.Fatal("helper acquired admission during the transition")
		}
		r.abortMaintenance()
		if _, err := r.beginMaintenance(); err != nil {
			t.Fatal(err)
		}
		if first == nil || first == r.maintenanceWatch || firstID == "" || firstID == r.host.MaintenanceStatus().ID ||
			r.clearOrphanedMaintenance(first, firstID) != "" || r.clearOrphanedMaintenance(r.maintenanceWatch, firstID) != "" {
			t.Fatal("retired probe cleared the next gate")
		}
		checkMaintenanceGates(t, r, true)
		release()
		synctest.Sleep(2 * time.Second)
		checkMaintenanceGates(t, r, false)
		assertGuard(t, dir, sessionActive)
	})
}

func assertGuard(t *testing.T, dir string, want sessionActivity) {
	t.Helper()
	release, got := guardUpdate(dir)
	if release != nil {
		defer release()
	}
	if got != want || (release != nil) != (want == sessionIdle) {
		t.Fatalf("activity %d want %d", got, want)
	}
}

func TestSessionActivityGuard(t *testing.T) {
	dir := t.TempDir()
	assertGuard(t, dir, sessionIdle)
	first, err := acquireSessionLease(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer first()
	second, err := acquireSessionLease(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer second()
	if s := makeStatusSnapshot(nil, false); !s.Busy || s.ActiveSessions != 2 {
		t.Fatal(s)
	}
	assertGuard(t, dir, sessionActive)
	first()
	assertGuard(t, dir, sessionActive)
	second()
	release, got := guardUpdate(dir)
	if got != sessionIdle {
		t.Fatal(got)
	}
	defer release()
	if unlock, err := acquireSessionLease(dir); err == nil {
		unlock()
		t.Fatal("session admitted during apply")
	}
	release()
	assertGuard(t, filepath.Join(dir, "missing"), sessionUnknown)
}

func TestUpdateGuardMaintenanceDrainsSessions(t *testing.T) {
	dir := t.TempDir()
	before := localSessions.Load()
	session, err := acquireSessionLease(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer session()
	if isMaintenanceAdmissionActive(dir) {
		t.Fatal("active session mistaken for maintenance")
	}
	endMaintenance, err := acquireMaintenanceAdmissionLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer endMaintenance()
	checkBlocked := func() {
		t.Helper()
		if !isMaintenanceAdmissionActive(dir) {
			t.Fatal("exclusive admission lock not detected")
		}
		unlock, err := acquireSessionLease(dir)
		if unlock != nil {
			unlock()
			t.Fatal("session admitted during maintenance")
		}
		if !errors.Is(err, errUpdateMaintenanceActive) {
			t.Fatal("expected maintenance error", err)
		}
	}
	checkBlocked()
	assertGuard(t, dir, sessionActive)
	session()
	session() // release is idempotent
	if got := localSessions.Load(); got != before {
		t.Fatalf("maintenance or probe leaked a session: got %d, want %d", got, before)
	}
	handoff, err := acquireExclusiveSessionGuard(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer handoff()
	checkBlocked() // byte 1 is checked before byte 0, even during handoff
	handoff()
	checkBlocked()
	endMaintenance()
	if isMaintenanceAdmissionActive(dir) {
		t.Fatal("maintenance still active after release")
	}
	session, err = acquireSessionLease(dir)
	if err != nil {
		t.Fatal(err)
	}
	session()
	assertGuard(t, dir, sessionIdle)
}

func TestUpdateGuardAdmissionIsTransient(t *testing.T) {
	dir := t.TempDir()
	release, err := acquireSessionAdmission(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if isMaintenanceAdmissionActive(dir) {
		t.Fatal("shared admission lock mistaken for maintenance")
	}
	if end, err := acquireMaintenanceAdmissionLock(dir); err == nil {
		end()
		t.Fatal("maintenance started mid-admission")
	}
	release()
	handoff, err := acquireExclusiveSessionGuard(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer handoff()
	if unlock, err := acquireSessionLease(dir); err == nil {
		unlock()
		t.Fatal("admitted during handoff")
	} else if !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		t.Fatal("expected byte 0 conflict", err)
	}
	end, err := acquireMaintenanceAdmissionLock(dir)
	if err != nil {
		t.Fatal("failed lease leaked admission lock", err)
	}
	end()
}

func TestUpdateGuardBlocksStandalonePairedView(t *testing.T) {
	if !winmedia.Available {
		t.Skip("paired-view requires native media")
	}
	dir := t.TempDir()
	end, err := acquireMaintenanceAdmissionLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	args := []string{"--state-dir", dir, "--signal", "wss://localhost"}
	if err := pairedViewCommand(t.Context(), args, io.Discard); !errors.Is(err, errUpdateMaintenanceActive) {
		t.Fatal("paired-view bypassed maintenance", err)
	}
	assertGuard(t, dir, sessionIdle)
}

func TestSessionLeaseProcessExit(t *testing.T) {
	const key = "LANDREMOTE_TEST_LEASE_DIRECTORY"
	if dir := os.Getenv(key); dir != "" {
		if _, err := acquireSessionLease(dir); err != nil {
			t.Fatal(err)
		}
		fmt.Println("locked")
		bufio.NewReader(os.Stdin).ReadByte()
		if _, err := acquireSessionLease(dir); !errors.Is(err, errUpdateMaintenanceActive) {
			t.Fatal("parent maintenance did not block a second child lease", err)
		}
		os.Exit(0) // no unlock, just like a process crash
	}
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSessionLeaseProcessExit$")
	cmd.Env = append(os.Environ(), key+"="+dir)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stdin.Close()
		if cmd.ProcessState == nil {
			cmd.Wait()
		}
	}()
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || line != "locked\n" {
		t.Fatal("child lock failed", err)
	}
	end, err := acquireMaintenanceAdmissionLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	assertGuard(t, dir, sessionActive)
	stdin.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	assertGuard(t, dir, sessionIdle)
}

func TestGuardDuringInstallerLaunch(t *testing.T) {
	u := testUpdater(t)
	u.status.State = "ready"
	u.verifiedPath = filepath.Join(u.tempDir, setupName)
	u.expected = sha256.Sum256([]byte(setupBody))
	if err := os.WriteFile(u.verifiedPath, []byte(setupBody), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(u.path)
	b := desktopBridge{dir: dir, updater: u, residentActive: func() sessionActivity { return sessionIdle }}
	u.launch = func(path string) error {
		if release, err := acquireSessionLease(dir); err == nil {
			release()
			t.Error("session admitted before installer launch returned")
		}
		if os.WriteFile(path, []byte("replacement"), 0600) == nil {
			t.Error("installer writable during launch")
		}
		return errInstallCancelled
	}
	if err := b.applyUpdate(); err != errInstallCancelled {
		t.Fatal(err)
	}
	assertGuard(t, dir, sessionIdle)
}

func TestUpdateChecksBothRoles(t *testing.T) {
	u := testUpdater(t)
	u.status.State = "ready"
	u.verifiedPath = filepath.Join(u.tempDir, setupName)
	u.expected = sha256.Sum256([]byte(setupBody))
	if err := os.WriteFile(u.verifiedPath, []byte(setupBody), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(u.path)
	state := sessionIdle
	launches := 0
	b := desktopBridge{dir: dir, updater: u, model: &trayModel{viewer: &localViewer{}}, residentActive: func() sessionActivity {
		assertGuard(t, dir, sessionActive)
		return state
	}}
	defer b.Close()
	u.launch = func(string) error { launches++; assertGuard(t, dir, sessionActive); return nil }
	if b.applyUpdate() == nil {
		t.Fatal("viewer admitted update")
	}
	b.model.viewer = nil
	for _, state = range []sessionActivity{sessionActive, sessionUnknown, sessionPipeDenied} {
		if b.applyUpdate() == nil || launches != 0 {
			t.Fatal("external activity ignored", state)
		}
		assertGuard(t, dir, sessionIdle)
	}
	state = sessionIdle
	if err := b.applyUpdate(); err != nil || launches != 1 {
		t.Fatal("idle roles", err)
	}
	assertGuard(t, dir, sessionActive)
	b.Close()
	assertGuard(t, dir, sessionIdle)
}

func TestManagedUpdateGuardAndHandoff(t *testing.T) {
	u := testUpdater(t)
	u.status.State = "ready"
	u.verifiedPath = filepath.Join(u.tempDir, setupName)
	u.expected = sha256.Sum256([]byte(setupBody))
	if err := os.WriteFile(u.verifiedPath, []byte(setupBody), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(u.path)
	queries, launches := 0, 0
	dialErr := error(windows.ERROR_ACCESS_DENIED)
	b := desktopBridge{dir: dir, updater: u, residentActive: func() sessionActivity {
		queries++
		return residentActivityWith(t.Context(), dir, func(context.Context, string) (net.Conn, error) {
			return nil, fmt.Errorf("dial: %w", dialErr)
		})
	}}
	defer b.Close()
	b.dir = filepath.Join(dir, "missing")
	if b.applyUpdate() == nil || queries != 0 {
		t.Fatal("missing lock file parent allowed update")
	}
	b.dir = dir
	unlock, err := acquireSessionLease(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if b.applyUpdate() == nil || queries != 0 {
		t.Fatal("active lease allowed update")
	}
	unlock()
	dialErr = windows.ERROR_BROKEN_PIPE
	if b.applyUpdate() == nil {
		t.Fatal("unexpected pipe failure allowed update")
	}
	assertGuard(t, dir, sessionIdle)
	dialErr = windows.ERROR_ACCESS_DENIED
	u.launch = func(string) error {
		launches++
		if launches == 1 {
			return errors.New("failed")
		}
		return nil
	}
	if b.applyUpdate() == nil || launches != 1 {
		t.Fatal("expected launch error")
	}
	assertGuard(t, dir, sessionIdle)
	if r := b.handle(t.Context(), desktopRequest{Op: "apply-update"}); r.Code != "update_launching" || launches != 2 {
		t.Fatal(r)
	}
	assertGuard(t, dir, sessionActive)
	b.Close()
	assertGuard(t, dir, sessionIdle)
}
