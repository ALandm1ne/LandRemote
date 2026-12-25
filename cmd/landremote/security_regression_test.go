package main

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"landremote/internal/clipboardwire"
	"landremote/internal/hostaccess"
	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"landremote/internal/inputwire"
	"landremote/internal/rendezvous"
	"landremote/internal/transfer"
	"landremote/internal/winclipboard"
	"landremote/internal/winmedia"
)

// Drive one reservation through a local policy change, an address change and
// finally unpairing. Only synthetic media, devices and temporary stores are used.
func TestSecurityRegressionControlGrantLifecycleAcrossChannels(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	host, _ := rendezvous.NewEphemeralIdentity()
	viewer, _ := rendezvous.NewEphemeralIdentity()
	hs, vs := pairStores(t, host, viewer)
	hc, vc := newTestSignal(), newTestSignal()
	hc.out, vc.out = vc.in, hc.in
	ep := loopEndpoint(t)
	daemon := newHostDaemon(host, hs, hc)
	var secure, otherUser atomic.Bool
	daemon.probeDesktop = func() string {
		if secure.Load() {
			return hostLoginScreen
		}
		return hostOrdinaryDesktop
	}
	daemon.lanIP = ep.IP.String()
	policy := tempPolicy(t)
	manager, monitor := fakeMonitor(filepath.Dir(hs.path))
	screen := &fakeSuperScreen{supported: true}
	dev := new(inputtest.Memory)
	rect := input.Rect{Width: 640, Height: 480}
	hb, hostClip, store := loopSharing(t)
	vb, viewerClip, _ := loopSharing(t)
	release := sync.OnceFunc(func() { close(store.release) })
	var sas atomic.Uint32
	var video regressionVideo
	video.marker.Store(1)
	hostReady := make(chan *pairedHostInput, 1)
	connected := make(chan uint64, 4)
	results := make(chan displayWireResult, 8)
	shares := make(chan *sharingEpoch, 4)
	notify := make(chan struct{}, 1)
	var moved atomic.Bool
	hostDone, viewerDone := make(chan error, 1), make(chan error, 1)
	go func() {
		hostDone <- daemon.Run(ctx, PairedVideoHostConfig{
			Source: "desktop", ControlMode: "desktop", DisableAudio: true, AllowLoopback: true,
			NewPeer: loopbackVideoPeerFactory(), SampleEndpoint: func(context.Context) (endpoint, error) { return ep, nil },
			Policy: policy, PolicyPoll: 30 * time.Millisecond, Display: manager, superScreen: screen, Sharing: hb,
			Fixture: &videoFixture{testDevice: dev, testRect: &rect},
			SendSAS: func(context.Context) error { sas.Add(1); return nil },
			OnHostInput: func(h *pairedHostInput) {
				original := h.access.instance
				h.access.session = func() string {
					if otherUser.Load() {
						return "replacement-logon"
					}
					return original
				}
				if h.display != nil {
					before := h.display.onBeforeTopologyChange
					h.display.onBeforeTopologyChange = func() { before(); screen.invalidated = true }
				}
				hostReady <- h
			},
			RunSource: video.source,
		})
	}()
	go func() {
		viewerDone <- RunPairedVideoController(ctx, PairedVideoControllerConfig{
			Identity: viewer, Store: vs, PeerID: host.DeviceID, Client: vc, DisableAudio: true, AllowLoopback: true,
			NewPeer: loopbackVideoPeerFactory(), SampleEndpoint: func(context.Context) (endpoint, error) {
				if moved.Load() {
					return secondLoopEndpoint(ep), nil
				}
				return ep, nil
			},
			OSNotify: notify, PollInterval: 50 * time.Millisecond, DebounceWindow: 20 * time.Millisecond, RetryBackoff: 25 * time.Millisecond,
			Sharing: vb, DisplayConfig: defaultPeerDisplayConfig(), DisplayList: true,
			OnSharing: func(s *sharingEpoch) {
				if s != nil {
					shares <- s
				}
			},
			OnDisplayResult: func(r displayWireResult) { results <- r },
			OnConnected:     func(epoch uint64, _ videoPath, _ string) { connected <- epoch },
			RunSink:         video.sink,
		})
		close(viewerDone)
	}()
	defer func() {
		release()
		cancel()
		if err := <-viewerDone; err != nil {
			t.Error(err)
		}
		if err := <-hostDone; err != nil {
			t.Error(err)
		}
	}()
	h := displayAwait(t, ctx, hostReady, "host control")
	h.mu.Lock()
	ds := h.display
	h.mu.Unlock()
	if ds == nil || displayAwait(t, ctx, connected, "first connection") != 1 {
		t.Fatal("full-control display session unavailable")
	}
	share := displayAwait(t, ctx, shares, "sharing channels")
	display := func(msg displayWireMessage, allowed bool) {
		t.Helper()
		var dc *webrtc.DataChannel
		sharingWait(t, "bound display channel", func() bool {
			ds.mu.Lock()
			defer ds.mu.Unlock()
			_, active, _ := ds.observe(h)
			dc = ds.dc
			return active
		})
		ds.handle(h, dc, msg)
		r := displayAwait(t, ctx, results, msg.RequestID)
		if r.OK != allowed || r.Deferred || (!allowed && r.Error != "control revoked") {
			t.Fatalf("%s: unexpected display result %+v", msg.RequestID, r)
		}
	}
	apply := displayWireMessage{Type: "display_apply", RequestID: "apply", Apply: &displayWireApply{DPIPercent: 125}}
	enter := displayWireMessage{Type: "display_super_screen_set", RequestID: "enter", SuperScreen: &displayWireSuperScreen{Enabled: true}}
	display(apply, true)
	display(displayWireMessage{Type: "display_restore", RequestID: "restore"}, true)
	display(enter, true)
	display(displayWireMessage{Type: enter.Type, RequestID: "exit", SuperScreen: &displayWireSuperScreen{}}, true)
	writes := monitor.writes.Load()
	if screen.enters.Load() != 1 || screen.Active() || writes < 2 {
		t.Fatal("display positive controls did not mutate and restore")
	}

	h.mu.Lock()
	ih := h.active
	h.mu.Unlock()
	regressionPresent(t, h, ih, hostaccess.UserDesktop)
	sharing := regressionSharing{hostClip: hostClip, viewerClip: viewerClip, store: store, share: share}
	sharing.checkAllowed(t, ctx)

	// A positively identified Winlogon/UAC desktop can have input permission
	// but never inherits the interactive user's clipboard or drop directory.
	secure.Store(true)
	regressionPresent(t, h, ih, hostaccess.LoginScreen)
	sharing.checkDenied(t)
	secure.Store(false)
	otherUser.Store(true)
	if h.sharingRevision(hb.interactiveStation) != 0 || h.loginInputAllowed() {
		t.Fatal("replacement console user inherited the original logon grant")
	}
	sharing.checkDenied(t)
	otherUser.Store(false)
	frame := regressionPresent(t, h, ih, hostaccess.UserDesktop)
	sharingWait(t, "fresh desktop sharing grant", sharing.ready)
	hostClip.mu.Lock()
	allowed := hostClip.options.Allowed
	hostClip.mu.Unlock()

	// Hold an accepted write across revocation, before the receiver can publish.
	store.slow.Store(true)
	sharing.drop(t)
	displayAwait(t, ctx, store.wrote, "blocked drop")
	displayAwait(t, ctx, store.offers, "accepted drop")
	send := func(target *input.Host, data []byte) error {
		return h.dispatch(target, true, webrtc.DataChannelMessage{Data: data})
	}
	requests := [][]byte{inputwire.EncodeSAS(frame.Epoch)}
	for _, e := range []input.Event{{Kind: input.Key, Code: 4, Down: true}, {Kind: input.Button, Code: 1, Down: true}} {
		requests = append(requests, inputwire.EncodeInput(inputwire.StampedEvent{Epoch: frame.Epoch, Event: e}))
	}
	for _, req := range requests {
		if err := send(ih, req); err != nil {
			t.Fatal(err)
		}
	}
	before := dev.State()
	if !before.Keys[4] || !before.Buttons[1] || sas.Load() != 1 {
		t.Fatal("input or SAS positive control failed")
	}
	checkControlDenied := func(epoch string) {
		t.Helper()
		h.mu.Lock()
		current := h.active
		h.mu.Unlock()
		if current == nil || h.peerRemoved() || h.sharingRevision(hb.interactiveStation) != 0 {
			t.Fatal("expected a live view-only connection")
		}
		for _, req := range requests {
			if err := send(current, req); !errors.Is(err, input.ErrPaused) {
				t.Fatalf("%s: revoked input/SAS: %v", epoch, err)
			}
		}
		if _, ok := h.issue(); ok || dev.State().Applied != before.Applied || !dev.State().Neutral() || sas.Load() != 1 {
			t.Fatal("revoked input reached device or SAS")
		}
		apply.RequestID, enter.RequestID = "apply-"+epoch, "enter-"+epoch
		display(apply, false)
		display(enter, false)
		if monitor.writes.Load() != writes || screen.enters.Load() != 1 {
			t.Fatal("unauthorized display mutation")
		}
	}
	if err := daemon.SetControlAllowed(ctx, false); err != nil {
		t.Fatal(err)
	}
	if allowed() || !dev.State().Neutral() || dev.State().Releases <= before.Releases || !errors.Is(policy.check(), errRevoked) {
		t.Fatal("control revocation did not immediately invalidate sharing, release input and persist denial")
	}
	checkControlDenied("revoked")
	release()
	sharing.awaitTransfer(t, "failed")
	sharing.checkFiles(t)
	sharing.checkDenied(t)
	video.marker.Store(2)
	sharingWait(t, "read-only video before reconnect", func() bool { return video.received.Load() == 2 })

	moved.Store(true)
	notify <- struct{}{}
	if displayAwait(t, ctx, connected, "reconnection") < 2 {
		t.Fatal("transport did not change")
	}
	sharing.share = displayAwait(t, ctx, shares, "replacement sharing channels")
	video.marker.Store(3)
	sharingWait(t, "fresh read-only video after reconnect", func() bool { return video.received.Load() == 3 && sharing.share.fileReady() })
	if err := send(ih, requests[0]); !errors.Is(err, inputwire.ErrRoute) {
		t.Fatal("old channel retained input route")
	}
	checkControlDenied("reconnected")
	sharing.checkDenied(t)
	if _, err := hs.SetRevoked(viewer.DeviceID, true, 0); err != nil {
		t.Fatal(err)
	}
	if err := displayAwait(t, ctx, viewerDone, "terminal unpair"); !errors.Is(err, hostVideoEnd(rendezvous.ByeRevoked)) {
		t.Fatalf("pair removal did not terminate reconnect: %v", err)
	}
}

type regressionSharing struct {
	hostClip, viewerClip *loopClipboard
	store                *loopFileStore
	share                *sharingEpoch
	source               string
}

func (f *regressionSharing) ready() bool {
	ready := func(c *loopClipboard) bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return !c.paused && c.options.Allowed != nil && c.options.Allowed()
	}
	return ready(f.hostClip) && ready(f.viewerClip) && f.share.fileReady()
}

func (f *regressionSharing) checkAllowed(t *testing.T, ctx context.Context) {
	t.Helper()
	sharingWait(t, "clipboard and file grants", f.ready)
	f.viewerClip.copy(winclipboard.Content{Item: clipboardwire.Item{Kind: clipboardwire.KindText, Text: "allowed"}})
	if got := displayAwait(t, ctx, f.hostClip.writes, "clipboard write"); got.Item.Text != "allowed" {
		t.Fatal("clipboard positive control failed")
	}
	f.source = filepath.Join(t.TempDir(), "drop.txt")
	if err := os.WriteFile(f.source, []byte("allowed"), 0600); err != nil {
		t.Fatal(err)
	}
	f.drop(t)
	f.awaitTransfer(t, "complete")
	if o := displayAwait(t, ctx, f.store.offers, "first drop"); o.TargetKind != transfer.Drop || !o.HasDropPoint {
		t.Fatal("missing interactive drop")
	}
	f.checkFiles(t)
}

func (f *regressionSharing) drop(t *testing.T) {
	t.Helper()
	if err := f.share.SendFiles([]string{f.source}, transfer.Drop, "", true, 2, 3); err != nil {
		t.Fatal(err)
	}
}

func (f *regressionSharing) awaitTransfer(t *testing.T, state string) {
	t.Helper()
	sharingWait(t, "transfer "+state, func() bool {
		p := f.share.status()
		return p != nil && p.State == state && f.share.sending.Load() == nil
	})
}

func (f *regressionSharing) checkFiles(t *testing.T) {
	t.Helper()
	files, err := os.ReadDir(f.store.dir)
	if err != nil || len(files) != 1 || files[0].Name() != "drop.txt" {
		t.Fatalf("unexpected publication or partial file: %v, %v", files, err)
	}
	if b, err := os.ReadFile(filepath.Join(f.store.dir, "drop.txt")); err != nil || string(b) != "allowed" {
		t.Fatal("original file changed or missing")
	}
}

func (f *regressionSharing) checkDenied(t *testing.T) {
	t.Helper()
	queued, err := clipboardwire.EncodeItem(clipboardwire.Item{Origin: "viewer", UpdateID: 2, Kind: clipboardwire.KindText, Text: "queued"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.hostClip.Push(queued[0]); !errors.Is(err, winclipboard.ErrPaused) {
		t.Fatalf("clipboard still accepting updates: %v", err)
	}
	f.drop(t)
	f.awaitTransfer(t, "failed")
	sharingWait(t, "viewer notified of sharing denial", func() bool {
		p := f.share.remotePolicy.Load()
		return p != nil && !p.Clipboard && !p.Files
	})
	if len(f.store.offers) != 0 || len(f.hostClip.writes) != 0 {
		t.Fatal("denied sharing reached the interactive user")
	}
	f.checkFiles(t)
}

// A new marker must traverse the RTP path after each policy or network change.
// Synthetic IDRs keep the test independent of desktop capture and native codecs.
type regressionVideo struct {
	marker, received atomic.Uint32
}

func (v *regressionVideo) source(c context.Context, _ string, _ *atomic.Bool, emit func(winmedia.Sample) error, _ winmedia.LogFunc, _ winmedia.SourceControl) error {
	tick := time.NewTicker(30 * time.Millisecond)
	defer tick.Stop()
	for stamp := uint32(0); ; stamp += 2700 {
		select {
		case <-c.Done():
			return c.Err()
		case <-tick.C:
			if err := emit(winmedia.Sample{Stamp: stamp, Data: []byte{
				0, 0, 0, 1, 0x67, 0x64, 0x00, 0x1e,
				0, 0, 0, 1, 0x68, 0xce, 0x38, 0x80,
				0, 0, 0, 1, 0x65, byte(v.marker.Load()),
			}}); err != nil {
				return err
			}
		}
	}
}

func (v *regressionVideo) sink(c context.Context, _ bool, q <-chan winmedia.Sample, _ winmedia.SinkControl, _ winmedia.LogFunc) error {
	for {
		select {
		case <-c.Done():
			return c.Err()
		case s, ok := <-q:
			if !ok {
				return nil
			}
			if winmedia.Keyframe(s.Data) {
				v.received.Store(uint32(s.Data[len(s.Data)-1]))
			}
		}
	}
}

func regressionPresent(t *testing.T, h *pairedHostInput, ih *input.Host, desktop hostaccess.Desktop) input.Frame {
	t.Helper()
	if err := h.selectedDesktop(desktop, input.Rect{Width: 640, Height: 480}, input.CursorSeparate); err != nil {
		t.Fatal(err)
	}
	if err := h.dispatch(ih, true, webrtc.DataChannelMessage{Data: inputwire.EncodeView(input.ViewState{Focused: true})}); err != nil {
		t.Fatal(err)
	}
	tag, ok := h.issue()
	if !ok {
		t.Fatal("no frame granted")
	}
	frame := input.Frame(tag)
	if err := h.dispatch(ih, true, webrtc.DataChannelMessage{Data: inputwire.EncodePresented(frame)}); err != nil {
		t.Fatal(err)
	}
	return frame
}

func TestSecurityRegressionPairAuthority(t *testing.T) {
	host, _ := rendezvous.NewEphemeralIdentity()
	peer, _ := rendezvous.NewEphemeralIdentity()
	unknown, _ := rendezvous.NewEphemeralIdentity()
	store, _ := pairStores(t, host, peer)
	rec, _, err := store.CheckAllowed(peer.DeviceID)
	if err != nil {
		t.Fatal(err)
	}
	policy := tempPolicy(t)
	if err := policy.set(false); err != nil {
		t.Fatal(err)
	}
	cfg := PairedVideoHostConfig{Store: store, Policy: policy, Source: "pattern", Fixture: &videoFixture{}}
	connect := func(record rendezvous.PeerRecord) (*pairedHostInput, *input.Host) {
		t.Helper()
		dev := new(inputtest.Memory)
		h := &pairedHostInput{dev: dev, policy: policy, sendSAS: func(context.Context) error { t.Error("unpaired SAS reached service"); return nil }}
		h.configureAccess(cfg, record)
		ih := input.NewHost(dev, nil)
		h.activateEpoch(ih)
		t.Cleanup(func() { h.endEpoch(ih) })
		return h, ih
	}
	denied := func(h *pairedHostInput, ih *input.Host, epoch uint64) {
		t.Helper()
		if err := h.dispatch(ih, true, webrtc.DataChannelMessage{Data: inputwire.EncodeSAS(epoch)}); !errors.Is(err, input.ErrPaused) {
			t.Fatalf("unpaired SAS: %v", err)
		}
		if _, ok := h.issue(); ok || !h.peerRemoved() || h.controlAvailable() || h.loginInputAllowed() ||
			h.sharingRevision(nil) != 0 || (&hostDisplaySession{}).authorized(h) || !h.dev.(*inputtest.Memory).State().Neutral() {
			t.Fatal("unpaired viewer retained host authority")
		}
	}
	if _, key, err := store.CheckAllowed(unknown.DeviceID); !errors.Is(err, rendezvous.ErrPeerUnknown) || key != nil {
		t.Fatalf("unknown peer: %v", err)
	}
	for _, invalid := range []rendezvous.PeerRecord{{DeviceID: unknown.DeviceID, Role: rendezvous.RoleController}, {DeviceID: peer.DeviceID, Role: rendezvous.RoleHost, PairedAt: rec.PairedAt}} {
		h, ih := connect(invalid)
		if err := h.selected(input.Rect{Width: 640, Height: 480}, input.CursorSeparate); err != nil {
			t.Fatal(err)
		}
		denied(h, ih, 1)
	}
	h, ih := connect(rec)
	frame := regressionPresent(t, h, ih, hostaccess.UserDesktop)
	key := inputwire.EncodeInput(inputwire.StampedEvent{Epoch: frame.Epoch, Event: input.Event{Kind: input.Key, Code: 4, Down: true}})
	if err := h.dispatch(ih, true, webrtc.DataChannelMessage{Data: key}); err != nil || h.dev.(*inputtest.Memory).State().Neutral() {
		t.Fatal("held key missing", err)
	}
	if _, err := store.SetRevoked(peer.DeviceID, true, 0); err != nil {
		t.Fatal(err)
	}
	if _, key, err := store.CheckAllowed(peer.DeviceID); !errors.Is(err, rendezvous.ErrPeerRevoked) || key != nil {
		t.Fatalf("revoked peer: %v", err)
	}
	denied(h, ih, frame.Epoch)
	if err := h.dispatch(ih, true, webrtc.DataChannelMessage{Data: key}); !errors.Is(err, input.ErrPaused) {
		t.Fatal("revoked key accepted", err)
	}
	// Restoring a peer cannot revive its old reservation or an old record
	// handed to a newly opened connection.
	fresh, err := store.SetRevoked(peer.DeviceID, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	denied(h, ih, frame.Epoch)
	old, stale := connect(rec)
	denied(old, stale, frame.Epoch)
	next, newChannel := connect(fresh)
	regressionPresent(t, next, newChannel, hostaccess.UserDesktop)
}

func TestSecurityRegressionPolicyFiles(t *testing.T) {
	for _, tc := range []struct{ name, raw string }{
		{"truncated", `{"` + controllerPolicyKey + `":`},
		{"wrong device", `{"another":{"revoked":false}}`},
		{"null control", `{"` + controllerPolicyKey + `":{"revoked":null}}`},
		{"numeric control", `{"` + controllerPolicyKey + `":{"revoked":2}}`},
		{"negative login", `{"` + controllerPolicyKey + `":{"revoked":false,"unattended_login":-1}}`},
		{"invalid history", `{"` + controllerPolicyKey + `":{"revoked":false,"last_revocation":[]}}`},
		{"removed after grant", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := tempPolicy(t)
			if err := p.set(false); err != nil {
				t.Fatal(err)
			}
			desktop, row := hostOrdinaryDesktop, policyRow{}
			h, ih, f := newPairedSASFixture(t, &desktop, &row, true)
			read := p.accessReader()
			h.access.policy = func() (policyRow, bool) { r, err := read(); return r, err == nil }
			h.sendSAS = func(context.Context) error { t.Error("invalid policy reached SAS"); return nil }
			if h.sharingRevision(nil) == 0 {
				t.Fatal("valid policy rejected")
			}
			if tc.raw == "" {
				if err := os.Remove(string(p)); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.WriteFile(string(p), []byte(tc.raw), 0600); err != nil {
					t.Fatal(err)
				}
				if !errors.Is(p.check(), errPolicy) || p.loginAllowed() {
					t.Fatal("malformed policy allowed at admission")
				}
			}
			if err := h.dispatch(ih, true, webrtc.DataChannelMessage{Data: inputwire.EncodeSAS(f.Epoch)}); !errors.Is(err, input.ErrPaused) ||
				!h.isRevoked() || h.sharingRevision(nil) != 0 || h.loginInputAllowed() {
				t.Fatalf("broken policy left a live grant: %v", err)
			}
			if _, err := read(); !errors.Is(err, errPolicy) {
				t.Fatalf("live reader failed open: %v", err)
			}
		})
	}
	dir := t.TempDir()
	if err := setHostClipboardAllowed(dir, true); err != nil {
		t.Fatal(err)
	}
	if allowed, err := readHostClipboardAllowed(dir); !allowed || err != nil {
		t.Fatal("valid clipboard policy rejected", err)
	}
	for _, raw := range []string{`{"allowInboundClipboard":null}`, `{"allowInboundClipboard":2}`, `{"allowInboundClipboard":true}` + strings.Repeat(" ", 4096)} {
		if err := os.WriteFile(filepath.Join(dir, hostClipboardPolicyName), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if allowed, err := readHostClipboardAllowed(dir); allowed || !errors.Is(err, errHostPolicy) {
			t.Fatalf("invalid clipboard policy: allowed=%t, err=%v", allowed, err)
		}
	}
}

func TestSecurityRegressionConsoleChangeDuringMaintenance(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	r := &residentRun{host: newHostDaemon(nil, nil, nil), router: &SignalRouter{dir: dir}}
	// Each dial represents a connection authenticated at accept. Switch the
	// console between accept and the per-request identity check on stale dials.
	var console atomic.Uint32
	console.Store(1)
	request := func(op string, switchUser bool, want string) {
		t.Helper()
		before := r.host.MaintenanceStatus()
		w := workbenchBackend{ctx: ctx, dial: func(context.Context) (workbenchConn, error) {
			client, server := net.Pipe()
			accepted := console.Load()
			if switchUser {
				console.Add(1)
			}
			go func() {
				defer server.Close()
				serveWorkbenchConn(ctx, server, r, func() bool { return console.Load() == accepted })
			}()
			return client, nil
		}}
		s, _, err := w.maintenanceRequest(op)
		if switchUser {
			if !errors.Is(err, errMaintenanceOwner) || s.State != "failed" || r.host.MaintenanceStatus() != before {
				t.Fatalf("%s transferred authority on console switch: %+v, %v", op, s, err)
			}
			return
		}
		if err != nil || s.State != want || s != r.host.MaintenanceStatus() {
			t.Fatalf("%s on fresh connection: %+v, %v, want %s", op, s, err, want)
		}
	}
	checkRoute := func(blocked bool) {
		t.Helper()
		_, closeRoute, err := r.router.openViewer(ctx, "peer")
		if err == nil {
			closeRoute()
		}
		if blocked && !errors.Is(err, errUpdateMaintenanceActive) || !blocked && err != nil {
			t.Fatalf("route blocked=%t, error=%v", blocked, err)
		}
	}
	request("begin-maintenance", true, "failed")
	checkRoute(false)
	request("begin-maintenance", false, "draining")
	request("maintenance-status", true, "failed")
	request("abort-maintenance", true, "failed")
	checkRoute(true)
	r.host.completeMaintenance(DisplayCleanupResult{Pending: true}, nil)
	request("maintenance-status", false, "failed")
	checkRoute(true)
	request("abort-maintenance", false, "idle")
	request("begin-maintenance", false, "draining")
	r.host.completeMaintenance(DisplayCleanupResult{}, errAgentExit)
	request("maintenance-status", false, "failed")
	checkRoute(true)
	request("abort-maintenance", false, "idle")

	// Releasing the in-process gate cannot bypass the installer's separate lock.
	request("begin-maintenance", false, "draining")
	unlock, err := acquireMaintenanceAdmissionLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	r.host.completeMaintenance(DisplayCleanupResult{}, nil)
	request("maintenance-status", false, "drained")
	request("abort-maintenance", false, "idle")
	checkRoute(true)
	if release, err := acquireSessionLease(dir); !errors.Is(err, errUpdateMaintenanceActive) {
		if release != nil {
			release()
		}
		t.Fatalf("session admitted during maintenance: %v", err)
	}
	unlock()
	checkRoute(false)
	release, err := acquireSessionLease(dir)
	if err != nil {
		t.Fatal(err)
	}
	release()
}

func TestSecurityRegressionSecureDesktopSAS(t *testing.T) {
	for _, login := range []bool{false, true} {
		name := "explicit opt-out"
		if login {
			name = "explicit opt-in"
		}
		t.Run(name, func(t *testing.T) {
			desktop := hostOrdinaryDesktop
			row := policyRow{UnattendedLogin: &login}
			h, ih, first := newPairedSASFixture(t, &desktop, &row, true)
			calls := 0
			h.sendSAS = func(context.Context) error { calls++; return nil }
			// Advance past cooldown so a rejection must come from authorization.
			now := time.Unix(100, 0)
			h.now = func() time.Time { now = now.Add(sasMinInterval); return now }
			sas := func(f input.Frame, allowed bool) {
				t.Helper()
				before := calls
				err := h.dispatch(ih, true, webrtc.DataChannelMessage{Data: inputwire.EncodeSAS(f.Epoch)})
				if allowed {
					if err != nil || calls != before+1 {
						t.Fatalf("authorized SAS failed: %v", err)
					}
				} else if !errors.Is(err, input.ErrPaused) || calls != before {
					t.Fatalf("SAS crossed authorization boundary: %v, calls %d", err, calls)
				}
			}
			sas(first, login)
			revision := h.sharingRevision(nil)
			if revision == 0 {
				t.Fatal("ordinary desktop should allow sharing")
			}
			for _, desktop = range []string{hostDesktopSwitching, hostDesktopUnknown, hostLoginScreen} {
				sas(first, false)
				if h.sharingRevision(nil) != 0 {
					t.Fatalf("sharing survived %s", desktop)
				}
			}
			if login {
				locked := regressionPresent(t, h, ih, hostaccess.LoginScreen)
				sas(first, false)
				sas(locked, true)
				if h.sharingRevision(nil) != 0 {
					t.Fatal("SAS grant enabled secure desktop sharing")
				}
				h.access.session = func() string { return "another user" }
				sas(locked, false)
				h.access.session = func() string { return h.access.instance }
			} else if err := h.selectedDesktop(hostaccess.LoginScreen, h.rect, input.CursorSeparate); !errors.Is(err, winmedia.ErrOrdinaryDesktopUnavailable) {
				t.Fatalf("login opt-out did not reject selection: %v", err)
			}
			desktop = hostOrdinaryDesktop
			sas(first, false)
			fresh := regressionPresent(t, h, ih, hostaccess.UserDesktop)
			if got := h.sharingRevision(nil); got == 0 || got == revision {
				t.Fatal("desktop return reused stale sharing grant")
			}
			sas(fresh, login)
		})
	}
}
