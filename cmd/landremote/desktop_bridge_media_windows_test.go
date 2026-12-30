//go:build windows && cgo

package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"landremote/internal/rendezvous"
	"landremote/internal/winmedia"
)

func TestDesktopBridgeMediaHDRLegacySnapshot(t *testing.T) {
	id := strings.Repeat("ab", 32)
	tracker := &PeerStatusTracker{rows: map[string]PeerStatus{id: {ID: id}}, initialized: true}
	model := &trayModel{ctx: t.Context(), o: residentOptions{dir: t.TempDir()}, id: &rendezvous.Identity{},
		r: &residentRun{client: &rendezvous.Client{}, host: newHostDaemon(nil, nil, nil), tracker: tracker}}
	bridge := desktopBridge{model: model}
	base := `{"v":1,"op":"set-media-prefs","deviceId":"` + id + `","bitrateMbps":30,"fpsCap":60,"encoderMode":"auto","audioBitrateKbps":128,"audioJitterMode":"balanced","videoCodec":"hevc","chroma444":true`
	for _, tc := range []struct {
		extra string
		hdr   bool
		keys  int
	}{
		{"", false, 5},
		{`,"hdr":true`, true, 5},
		{`,"audioOutputDeviceId":"headphones"`, true, 6},
		{`,"hdr":false`, false, 6},
	} {
		q, ok := parseDesktopRequest([]byte(base + tc.extra + "}"))
		if !ok {
			t.Fatalf("rejected media edit %s", tc.extra)
		}
		reply := bridge.handle(t.Context(), q)
		if !reply.OK || len(reply.Devices) != 1 {
			t.Fatalf("media edit %s failed: %s", tc.extra, reply.Code)
		}
		saved, err := loadPeerMediaConfig(model.o.dir, id)
		if err != nil || saved.HDR != tc.hdr {
			t.Fatalf("HDR after reloading edit %s: %t, %v", tc.extra, saved.HDR, err)
		}
		raw, err := json.Marshal(reply.Devices[0])
		var row struct {
			HDR   *bool          `json:"hdr"`
			Media map[string]any `json:"mediaPrefs"`
		}
		if err != nil || json.Unmarshal(raw, &row) != nil || row.HDR == nil || *row.HDR != tc.hdr ||
			len(row.Media) != tc.keys || row.Media["hdr"] != nil {
			t.Fatalf("wrong desktop snapshot after edit %s: %s %v", tc.extra, raw, err)
		}
	}
}

// Run only the native read-only viewer on a *new, non-input* test desktop.
// No SwitchDesktop access requested. No capture, input hooks, keyboard or mouse
// delivery. Never fall back to opening a window on the user's active desktop.
func isolatedViewerSink(ctx context.Context, visible bool, frames <-chan winmedia.Sample, ctl winmedia.SinkControl, log winmedia.LogFunc, found chan<- uintptr) (err error) {
	if !visible || ctl.Mode != winmedia.ViewerReadOnly || ctl.KeyboardActive != nil || ctl.Window == nil {
		return errors.New("expected a read-only native fixture")
	}
	runtime.LockOSThread()
	unlock := true
	defer func() {
		if unlock {
			runtime.UnlockOSThread()
		}
	}()
	tid := windows.GetCurrentThreadId()
	getDesktop := trayUser.NewProc("GetThreadDesktop")
	setDesktop := trayUser.NewProc("SetThreadDesktop")
	original, _, e := getDesktop.Call(uintptr(tid))
	if original == 0 {
		return fmt.Errorf("fixture original desktop: %w", e)
	}
	var nonce [16]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return err
	}
	name := fmt.Sprintf("LandRemoteTest-%x", nonce[:])
	wname := wide(name)
	desk, _, e := trayUser.NewProc("CreateDesktopW").Call(uintptr(unsafe.Pointer(wname)), 0, 0, 0, 0xc7, 0)
	runtime.KeepAlive(wname)
	if desk == 0 {
		return fmt.Errorf("fixture CreateDesktop: %w", e)
	}
	defer func() {
		if ok, _, e := setDesktop.Call(original); ok == 0 {
			unlock = false
			err = fmt.Errorf("fixture restore thread desktop: %w", e)
		}
		trayUser.NewProc("CloseDesktop").Call(desk)
	}()
	if ok, _, e := setDesktop.Call(desk); ok == 0 {
		return fmt.Errorf("fixture attach desktop: %w", e)
	}
	active, _, _ := getDesktop.Call(uintptr(tid))
	var obj [160]uint16
	var n uint32
	ok, _, _ := trayUser.NewProc("GetUserObjectInformationW").Call(active, 2, uintptr(unsafe.Pointer(&obj[0])), unsafe.Sizeof(obj), uintptr(unsafe.Pointer(&n)))
	if ok == 0 || windows.UTF16ToString(obj[:]) != name {
		return errors.New("fixture desktop identity not verified; no window opened")
	}
	saved := ctl.Window
	ctl.Window = func(reveal winmedia.RevealViewer) {
		if reveal != nil {
			class, title := wide("LandRemoteP1"), wide("LandRemote | Read-only viewer")
			h, _, _ := trayUser.NewProc("FindWindowW").Call(uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(title)))
			runtime.KeepAlive(class)
			runtime.KeepAlive(title)
			own, _, _ := trayUser.NewProc("GetWindowThreadProcessId").Call(h, 0)
			if h != 0 && uint32(own) == tid {
				showWindow.Call(h, 7)
				if icon, _, _ := trayUser.NewProc("IsIconic").Call(h); icon == 0 {
					h = 0
				}
			} else {
				h = 0
			}
			select {
			case found <- h:
			case <-ctx.Done():
			}
		}
		saved(reveal)
	}
	return winmedia.SinkWithControl(ctx, true, frames, ctl, log)
}

// Keep private-desktop windows and their COM teardown out of the process that
// runs the headless media fixtures. Re-enter exactly one subtest per process.
const nativeWindowChild = "LANDREMOTE_TEST_NATIVE_WINDOW_CHILD"

func runNativeWindowChild(t *testing.T, testName, end string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// Give the child time to report a stuck teardown after the fixture's own
	// 20s deadline. Kill it from outside if even its test runner cannot exit.
	deadline := time.Now().Add(40 * time.Second)
	if d, ok := t.Deadline(); ok && d.Add(-time.Second).Before(deadline) {
		deadline = d.Add(-time.Second)
	}
	ctx, cancel := context.WithDeadline(t.Context(), deadline)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^"+testName+"$/^"+end+"$", "-test.v", "-test.timeout=30s")
	cmd.Env = append(os.Environ(), nativeWindowChild+"="+end)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("native viewer child %s: %v\n%s", end, ctx.Err(), out)
	}
	if err != nil {
		t.Fatalf("native viewer child %s: %v\n%s", end, err, out)
	}
	t.Logf("%s", out)
}

func TestDesktopBridgePairedNativeWindow(t *testing.T) {
	if os.Getenv("LANDREMOTE_QT_BRIDGE_LOOPBACK") != "1" {
		t.Skip("opt-in read-only native viewer on a private non-input test desktop")
	}
	testName := t.Name()
	for _, end := range []string{"quit", "eof"} {
		t.Run(end, func(t *testing.T) {
			if os.Getenv(nativeWindowChild) != end {
				runNativeWindowChild(t, testName, end)
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			token := fmt.Sprintf("test-%d", time.Now().UnixNano())
			url, pin, _, stop := startLocalRendezvous(t, token)
			defer stop()
			t.Setenv("LANDREMOTE_SIGNAL_TOKEN", token)
			ctrlDir := t.TempDir()
			ctrl, err := rendezvous.LoadOrCreateIdentity(ctrlDir)
			if err != nil {
				t.Fatal(err)
			}
			host, err := rendezvous.NewEphemeralIdentity()
			if err != nil {
				t.Fatal(err)
			}
			hs, cs := pairStores(t, host, ctrl)
			row, _, err := cs.CheckAllowed(host.DeviceID)
			if err != nil {
				t.Fatal(err)
			}
			row.Label = "Fixture host"
			if err = rendezvous.NewPeerStore(ctrlDir).Upsert(row); err != nil {
				t.Fatal(err)
			}
			hc, err := rendezvous.StartClient(ctx, rendezvous.ClientConfig{URL: url, CertPin: pin, Token: token, Identity: host})
			if err != nil {
				t.Fatal(err)
			}
			defer hc.Close()
			d := newHostDaemon(host, hs, hc)
			d.probeDesktop = func() string { return hostOrdinaryDesktop }
			d.lanIP = testPrivateAddr(host, ctrl).String()
			ep := loopEndpoint(t)
			endpointFn := func(context.Context) (endpoint, error) { return ep, nil }
			var starts, stops, calls, decoded atomic.Int32
			policy := tempPolicy(t)
			hctx, stopHost := context.WithCancel(ctx)
			hdone := make(chan error, 1)
			go func() {
				hdone <- d.Run(hctx, PairedVideoHostConfig{DisableAudio: true, Source: "pattern", ControlMode: "", Policy: policy, SampleEndpoint: endpointFn, NewPeer: loopbackVideoPeerFactory(), AllowLoopback: true, OnSourceStart: func() { starts.Add(1) }, OnSourceStop: func() { stops.Add(1) }})
			}()
			defer func() { stopHost(); <-hdone }()
			m, err := newTrayModel(ctx, residentOptions{dir: ctrlDir, signal: url, pin: pin, policy: policyForStateDir(ctrlDir), redact: true})
			if err != nil {
				t.Fatal(err)
			}
			found := make(chan uintptr, 2)
			runErr := make(chan error, 1)
			m.runController = func(c context.Context, cfg PairedVideoControllerConfig) error {
				calls.Add(1)
				cfg.AllowLoopback = true
				cfg.NewPeer = loopbackVideoPeerFactory()
				cfg.SampleEndpoint = endpointFn
				cfg.OSNotify = nil
				cfg.CaptureKeyboard = false
				cfg.Frame = func([]byte, bool) { decoded.Add(1) }
				cfg.RunSink = func(c context.Context, v bool, frames <-chan winmedia.Sample, s winmedia.SinkControl, log winmedia.LogFunc) error {
					err := isolatedViewerSink(c, v, frames, s, log, found)
					if err != nil && !errors.Is(err, context.Canceled) {
						select {
						case runErr <- err:
						default:
						}
					}
					return err
				}
				return RunPairedVideoController(c, cfg)
			}
			requests, clientIn := io.Pipe()
			clientOut, replies := io.Pipe()
			done := make(chan error, 1)
			go func() { e := serveDesktopModel(ctx, m, requests, replies); _ = replies.Close(); done <- e; close(done) }()
			defer func() { _ = clientIn.Close(); _ = clientOut.Close(); <-done }()
			// Pinned, honest peer on a local signal server. No machine IDs or IPs in test output.
			enc, dec := json.NewEncoder(clientIn), json.NewDecoder(clientOut)
			call := func(op, id string) desktopReply {
				t.Helper()
				if e := enc.Encode(desktopRequest{Version: 1, Op: op, DeviceID: id}); e != nil {
					t.Fatal(e)
				}
				var r desktopReply
				if e := dec.Decode(&r); e != nil {
					t.Fatal(e)
				}
				return r
			}
			phase := func(want string) {
				t.Helper()
				for {
					r := call("snapshot", "")
					if len(r.Devices) == 1 && r.Devices[0].DeviceID == host.DeviceID && r.Devices[0].Phase == want {
						return
					}
					select {
					case e := <-runErr:
						t.Fatal(e)
					case <-ctx.Done():
						t.Fatalf("no %s: %s", want, r.Message)
					case <-time.After(20 * time.Millisecond):
					}
				}
			}
			phase("ready")
			if r := call("start", host.DeviceID); !r.OK {
				t.Fatal(r.Code)
			}
			if r := call("start", host.DeviceID); r.Code != "viewer-busy" {
				t.Fatal("second start", r.Code)
			}
			var hwnd uintptr
			select {
			case hwnd = <-found:
			case e := <-runErr:
				t.Fatal(e)
			case <-ctx.Done():
				t.Fatal("native window not created")
			}
			if hwnd == 0 {
				t.Fatal("expected a minimized viewer belonging to the fixture thread")
			}
			phase("connected")
			r := call("reveal", host.DeviceID)
			if !r.OK && r.Code != "not-foreground" {
				t.Fatal("wrong reveal result", r.Code)
			}
			if win, _, _ := trayUser.NewProc("IsWindow").Call(hwnd); win == 0 {
				t.Fatal("viewer window replaced")
			}
			if iconic, _, _ := trayUser.NewProc("IsIconic").Call(hwnd); iconic != 0 {
				t.Fatal("original window did not restore")
			}
			for decoded.Load() == 0 && sleepContext(ctx, 25*time.Millisecond) {
			}
			if decoded.Load() == 0 || starts.Load() != 1 || calls.Load() != 1 {
				t.Fatal("wrong frame/source/controller counts", decoded.Load(), starts.Load(), calls.Load())
			}
			if end == "quit" {
				if r := call("quit", ""); !r.OK {
					t.Fatal(r.Code)
				}
			} else {
				_ = clientIn.Close()
			}
			if e := simAwait(t, ctx, done); e != nil {
				t.Fatal(e)
			}
			if win, _, _ := trayUser.NewProc("IsWindow").Call(hwnd); win != 0 {
				t.Fatal("native window survived parent shutdown")
			}
			for stops.Load() == 0 && sleepContext(ctx, 20*time.Millisecond) {
			}
			if stops.Load() != 1 {
				t.Fatal("source survived parent shutdown")
			}
			t.Logf("1 start, 1 native viewer, same minimized window restored; reveal=%s; decoded=%d; source stopped on %s", r.Code, decoded.Load(), end)
		})
	}
}
