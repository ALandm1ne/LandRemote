//go:build windows

package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"landremote/internal/rendezvous"
)

func TestAutostartWindowsArgumentRoundTrip(t *testing.T) {
	d := t.TempDir()
	exe := filepath.Join(d, "app with spaces.exe")
	for _, dir := range []string{filepath.Join(d, "state with spaces"), filepath.VolumeName(d) + string(os.PathSeparator)} {
		for _, gui := range []bool{true, false} {
			cmd, e := autoCommand(exe, dir, gui)
			if e != nil {
				t.Fatal(e)
			}
			args, e := windows.DecomposeCommandLine(cmd)
			want := []string{exe}
			if !gui {
				want = append(want, "app")
			}
			want = append(want, "--background", "--state-dir", dir)
			if e != nil || !reflect.DeepEqual(args, want) {
				t.Fatal("incorrect Windows argv", e)
			}
		}
	}
}

func TestResidentStatusUsesLocalPipeAndRedaction(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	dir := t.TempDir()
	release, busy, e := residentLock(dir, false)
	if e != nil || busy {
		t.Fatal("lock unavailable", e)
	}
	defer release()
	host, _ := rendezvous.NewEphemeralIdentity()
	viewer, _ := rendezvous.NewEphemeralIdentity()
	_, store := pairStores(t, host, viewer)
	c := newTestSignal()
	tracker := newPeerStatusTracker(viewer, store, c)
	go tracker.Run(ctx)
	ip := testPrivateAddr(host, viewer).String()
	go func() {
		var epoch statusClock
		for {
			select {
			case <-ctx.Done():
				return
			case <-c.out:
				now := time.Now()
				msg, err := rendezvous.SignHostStatus(host, viewer.Public, statusSession, epoch.next(), rendezvous.HostStatusPayload{Ready: true, SessionState: hostOrdinaryDesktop, LANIP: ip, UpdatedAt: now.Unix()}, now)
				if err == nil {
					c.in <- rendezvous.RelayMessage{From: host.DeviceID, Envelope: msg}
				}
			}
		}
	}()
	stop, e := serveResidentStatus(ctx, dir, func() *PeerStatusTracker { return tracker })
	if e != nil {
		t.Fatal(e)
	}
	defer stop()
	var out bytes.Buffer
	if e := residentCommand(ctx, "paired-status", []string{"--state-dir", dir, "--redact"}, "", &out); e != nil {
		t.Fatal(e)
	}
	if !strings.Contains(out.String(), "在线就绪") || strings.Contains(out.String(), ip) {
		t.Fatal("incorrect resident summary")
	}
}

// Opt-in shell smoke. Uses a fresh identity, no signaling, no capture, and an
// in-memory login store even when clicking the real Windows checkbox.
func TestTrayNativeLifecycle(t *testing.T) {
	if os.Getenv("LANDREMOTE_TRAY_SMOKE") != "1" {
		t.Skip("opt-in Win32 shell smoke")
	}
	for _, key := range []string{"LANDREMOTE_SIGNAL_URL", "LANDREMOTE_SIGNAL_PIN", "LANDREMOTE_SIGNAL_TOKEN"} {
		t.Setenv(key, "")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	dir := t.TempDir()
	opts := residentOptions{dir: dir, background: true, policy: policyForStateDir(dir)}
	hwnd := make(chan uintptr, 1)
	done := make(chan error, 1)
	var store memoryLogin
	go func() { done <- runTrayWindow(ctx, opts, &store, func(h uintptr) { hwnd <- h }) }()
	var h uintptr
	select {
	case e := <-done:
		t.Fatal("tray startup", e)
	case h = <-hwnd:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if visible, _, _ := trayUser.NewProc("IsWindowVisible").Call(h); visible != 0 {
		t.Fatal("background launch showed window")
	}
	release, busy, e := residentLock(dir, true)
	if release != nil {
		release()
	}
	if !busy || e != nil {
		t.Fatal("missing single instance lock", e)
	}
	send(h, wmCommand, idLogin, 0)
	send(h, wmClose, 0, 0)
	visible, _, _ := trayUser.NewProc("IsWindowVisible").Call(h)
	if visible != 0 {
		t.Fatal("close did not hide window")
	}
	postMessage.Call(h, trayQuit, 0, 0)
	if e := simAwait(t, ctx, done); e != nil {
		t.Fatal(e)
	}
	if store == "" {
		t.Fatal("autostart UI action not dispatched")
	}
}
