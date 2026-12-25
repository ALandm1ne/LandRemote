//go:build windows && cgo

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"landremote/internal/inputwire"
	"landremote/internal/rendezvous"
	"landremote/internal/winmedia"
)

// Model a crashed viewer: RTP/SCTP close, but no terminal signaling frame.
type crashableRoute struct {
	signalTransport
	dropBye atomic.Bool
}

func (c *crashableRoute) SendRelay(to string, e rendezvous.Envelope) error {
	if c.dropBye.Load() && e.Kind == rendezvous.KindBye {
		return nil
	}
	return c.signalTransport.SendRelay(to, e)
}

type blockableMemoryInput struct {
	inputtest.Memory
	blocked atomic.Bool
}

func (d *blockableMemoryInput) Apply(e input.Event) error {
	if d.blocked.Load() {
		return input.ErrDevice
	}
	return d.Memory.Apply(e)
}

func pairedAccessFiles(t *testing.T) (*pairedHostInput, *localPeerStore, rendezvous.PeerRecord) {
	t.Helper()
	host, _ := rendezvous.NewEphemeralIdentity()
	controller, _ := rendezvous.NewEphemeralIdentity()
	store, _ := pairStores(t, host, controller)
	policy := tempPolicy(t)
	for _, deny := range []bool{true, false} { // seed a non-empty policy history
		if err := policy.set(deny); err != nil {
			t.Fatal(err)
		}
	}
	rec, _, err := store.CheckAllowed(controller.DeviceID)
	if err != nil {
		t.Fatal(err)
	}
	h := &pairedHostInput{policy: policy}
	h.configureAccess(PairedVideoHostConfig{Store: store, Source: "pattern", Fixture: &videoFixture{}}, rec)
	if !h.needsSelection() {
		t.Fatal("initial grant missing")
	}
	return h, store, rec
}

func TestPairedAccessCacheSkipsWriterLeases(t *testing.T) {
	h, store, rec := pairedAccessFiles(t)
	if _, _, err := store.CheckAllowed(rec.DeviceID[:8]); !errors.Is(err, rendezvous.ErrPeerUnknown) {
		t.Fatal("cached authorization accepted a partial ID", err)
	}
	record, key, err := store.CheckAllowed(rec.DeviceID)
	if err != nil {
		t.Fatal(err)
	}
	*record.Revoked = true
	key[0] ^= 1

	// Occupy both writer leases from a different thread. A hot input or
	// capture check must still finish, using an unmodified verified copy.
	release, err := store.lock()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	unlock, err := policyWriter(string(h.policy))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	checked := make(chan bool, 1)
	go func() {
		r, pub, err := store.CheckAllowed(rec.DeviceID)
		want, _ := rec.PublicKey()
		checked <- err == nil && !r.IsRevoked() && bytes.Equal(pub, want) && h.needsSelection()
	}()
	select {
	case ok := <-checked:
		if !ok {
			t.Fatal("cached authorization or public key changed")
		}
	case <-time.After(time.Second):
		t.Fatal("unchanged access files waited on writer lease")
	}
}

func TestPairedAccessCacheInvalidation(t *testing.T) {
	for _, file := range []string{"peers", "policy"} {
		for _, change := range []string{"modtime", "size", "delete", "revoke-and-allow"} {
			t.Run(file+"/"+change, func(t *testing.T) {
				h, store, rec := pairedAccessFiles(t)
				path := store.path
				if file == "policy" {
					path = string(h.policy)
				}
				old, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				stamp := old.ModTime()
				switch change {
				case "modtime":
					// Simulate an external same-size revocation, bypassing local writers.
					b, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, bytes.Replace(b, []byte("false"), []byte("true "), 1), 0600); err != nil {
						t.Fatal(err)
					}
					stamp = stamp.Add(time.Second)
				case "size":
					if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
						t.Fatal(err)
					}
				case "delete":
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				case "revoke-and-allow":
					writer := openPeerStore(filepath.Dir(store.path))
					for _, deny := range []bool{true, false} {
						if file == "policy" {
							err = h.policy.set(deny)
						} else {
							_, err = writer.SetRevoked(rec.DeviceID, deny, 0)
						}
						if err != nil {
							t.Fatal(err)
						}
					}
				}
				if change != "delete" {
					if err := os.Chtimes(path, stamp, stamp); err != nil {
						t.Fatal(err)
					}
					now, err := os.Stat(path)
					if err != nil || !now.ModTime().Equal(stamp) || (now.Size() != old.Size()) != (change == "size") {
						t.Fatal("unexpected file metadata", err)
					}
				}
				if h.needsSelection() || (file == "peers" && !h.peerRemoved()) || (file == "policy" && !h.isRevoked()) {
					t.Fatal("cached authority survived changed access file")
				}
			})
		}
	}
}

func TestResidentBackToBackPolicyAndGrace(t *testing.T) {
	token, _ := rendezvous.RandomHex(16)
	url, pin, _, stop := startLocalRendezvous(t, token)
	defer stop()
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	host, _ := rendezvous.NewEphemeralIdentity()
	controller, _ := rendezvous.NewEphemeralIdentity()
	hs, cs := pairStores(t, host, controller)
	client := func(id *rendezvous.Identity) *rendezvous.Client {
		c, e := rendezvous.StartClient(ctx, rendezvous.ClientConfig{URL: url, CertPin: pin, Token: token, Identity: id})
		if e != nil {
			t.Fatal(e)
		}
		return c
	}
	hc, cc := client(host), client(controller)
	defer hc.Close()
	defer cc.Close()
	router := newSignalRouter(ctx, cc)
	go router.Run(ctx)
	tracker := newPeerStatusTracker(controller, cs, router.status)
	go tracker.Run(ctx)
	d := newHostDaemon(host, hs, hc)
	d.hostControlsAvailable = func() bool { return true } // synthetic local management surface, never a real desktop
	bridge := desktopBridge{model: &trayModel{ctx: ctx, id: host, r: &residentRun{host: d, client: hc, tracker: &PeerStatusTracker{}}}}
	localAction := func(op, mode string) desktopReply {
		t.Helper()
		reply := bridge.handle(ctx, desktopRequest{Version: 1, Op: op, Mode: mode})
		if !reply.OK || op == "set-control" && reply.ControlPolicy != mode {
			t.Fatalf("local %s %s: %+v", op, mode, reply)
		}
		return reply
	}
	d.lanIP = testPrivateAddr(host, controller).String()
	var switching atomic.Bool
	d.probeDesktop = func() string {
		if switching.Load() {
			return hostDesktopSwitching
		}
		return hostOrdinaryDesktop
	}
	policy := tempPolicy(t)
	if err := policy.set(true); err != nil {
		t.Fatal(err)
	}
	ep := loopEndpoint(t)
	sample := func(context.Context) (endpoint, error) { return ep, nil }
	dev := new(blockableMemoryInput)
	rect := input.Rect{Width: 640, Height: 480}
	var starts, stops atomic.Int32
	states := make(chan string, 16)
	hostDone := make(chan error, 1)
	var acceptedReceipts atomic.Uint64
	receiptChanged := make(chan struct{}, 1)
	edges := make(chan error, 4)
	sourceEnd := make(chan error, 1)
	endAfterNextButton := make(chan struct{}, 1)
	source := func(ctx context.Context, name string, force *atomic.Bool, emit func(winmedia.Sample) error, log winmedia.LogFunc, ctl winmedia.SourceControl) error {
		if ctl.HostControlsAvailable == nil || !ctl.HostControlsAvailable() {
			return errors.New("resident source missing its local management surface")
		}
		return winmedia.SourceWithControl(ctx, name, force, func(frame winmedia.Sample) error {
			select {
			case err := <-sourceEnd:
				return err
			default:
				return emit(frame)
			}
		}, log, ctl)
	}
	waitFor := func(check func() bool) {
		t.Helper()
		for !check() {
			select {
			case <-ctx.Done():
				t.Fatal("missing live input transition")
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	const grace = 1500 * time.Millisecond
	go func() {
		hostDone <- RunPairedVideoHost(ctx, PairedVideoHostConfig{DisableAudio: true, Identity: host, Store: hs, Client: hc, Resident: d, ControlMode: "desktop", Policy: policy, Source: "pattern", RunSource: source, NewPeer: loopbackVideoPeerFactory(), SampleEndpoint: sample, AllowLoopback: true, ReconnectGrace: grace, OnSourceStart: func() { starts.Add(1) }, OnSourceStop: func() { stops.Add(1) }, OnSessionState: func(peer string) { states <- peer }, Fixture: &videoFixture{testRect: &rect, testDevice: dev, observed: func(k byte, e error) {
			if k == inputwire.MsgPresented && e == nil {
				acceptedReceipts.Add(1)
				pulse(receiptChanged)
			}
			if k == inputwire.MsgInput {
				if e == nil && dev.State().Buttons[1] {
					select {
					case <-endAfterNextButton:
						// Simulate an unrecoverable encoder failure independently of the desktop.
						sourceEnd <- errors.New("synthetic encoder failure")
					default:
					}
				}
				edges <- e
			}
		}}})
	}()
	defer func() { cancel(); <-hostDone }()
	awaitReport := func(busy bool, mode string) {
		t.Helper()
		for {
			changed := tracker.Changed()
			rows, ok := tracker.Snapshot()
			if ok && len(rows) == 1 && rows[0].Online && rows[0].Busy == busy && rows[0].ControlMode == mode && rows[0].Ready != busy {
				return
			}
			select {
			case <-changed:
			case <-ctx.Done():
				t.Fatal("missing authenticated status transition")
			}
		}
	}
	awaitReady := func() {
		t.Helper()
		for simAwait(t, ctx, states) != "" {
		}
		if !d.Snapshot().Ready || starts.Load() != stops.Load() {
			t.Fatal("reported ready before releasing source")
		}
	}
	for i := 0; i < 6; i++ {
		vctx, end := context.WithCancel(ctx)
		v, release, e := router.openViewer(vctx, host.DeviceID)
		if e != nil {
			t.Fatal(e)
		}
		route := &crashableRoute{signalTransport: v}
		connected := make(chan string, 1)
		frames := make(chan struct{}, 1)
		viewIn := make(chan *pairedViewerInput, 1)
		var moved atomic.Bool
		notify := make(chan struct{}, 1)
		viewerSample := func(context.Context) (endpoint, error) {
			if moved.Load() {
				return secondLoopEndpoint(ep), nil
			}
			return ep, nil
		}
		done := make(chan error, 1)
		go func() {
			done <- RunPairedVideoController(vctx, PairedVideoControllerConfig{Identity: controller, Store: cs, PeerID: host.DeviceID, Client: route, NewPeer: loopbackVideoPeerFactory(), SampleEndpoint: viewerSample, OSNotify: notify, Frame: func([]byte, bool) { pulse(frames) }, DebounceWindow: 30 * time.Millisecond, PollInterval: 100 * time.Millisecond, RetryBackoff: 60 * time.Millisecond, AllowLoopback: true, OnViewerInput: func(v *pairedViewerInput) { viewIn <- v }, OnConnected: func(_ uint64, _ videoPath, mode string) { connected <- mode }, Fixture: &videoFixture{shown: func([]byte, bool, winmedia.FrameTag, bool) bool { return true }}})
		}()
		mode := simAwait(t, ctx, connected)
		if peer := simAwait(t, ctx, states); peer != controller.DeviceID {
			t.Fatal("did not reserve paired session")
		}
		awaitReport(true, mode)
		switch i {
		case 0:
			if mode != "" {
				t.Fatal("revoked startup granted control")
			}
			localAction("set-control", "allowed")
			awaitReport(true, "") // configured grant is for the next session
			moved.Store(true)
			pulse(notify)
			if mode := simAwait(t, ctx, connected); mode != "" {
				t.Fatal("reconnect upgraded read-only epoch")
			}
			if err := d.SetControlAllowed(ctx, false); err != nil {
				t.Fatal(err)
			}
			time.Sleep(grace + 50*time.Millisecond)
			if starts.Load() != 1 || stops.Load() != 0 || !d.Snapshot().Busy {
				t.Fatal("verified reconnect did not cancel grace/preserve capture")
			}
			end()
		case 1, 3, 5:
			if mode != "desktop" {
				t.Fatal("grant not live")
			}
			vi := simAwait(t, ctx, viewIn)
			// The previous session may have left a wake buffered. Only a receipt
			// accepted after this new viewer first focuses can authorize its key.
			before := acceptedReceipts.Load()
			if i == 3 {
				pulse(receiptChanged) // exercise the stale-wake schedule deterministically
			}
			if err := vi.event(winmedia.ViewerEvent{Focused: true}); err != nil {
				t.Fatal(err)
			}
			for acceptedReceipts.Load() == before {
				simAwait(t, ctx, receiptChanged)
			}
			if !vi.keyboardActive() {
				t.Fatalf("session %d has no active input after a fresh host receipt", i)
			}
			if i == 5 {
				// A click reaches the memory device on the eligible desktop, then
				// the encoder terminates independently of the status probe.
				endAfterNextButton <- struct{}{}
				click := input.Event{Kind: input.Button, Code: 1, Down: true, X: 10, Y: 10}
				if err := vi.event(winmedia.ViewerEvent{Event: click}); err != nil {
					t.Fatal(err)
				}
				if e := simAwait(t, ctx, edges); e != nil {
					t.Fatal("synthetic click did not arrive before source transition", e)
				}
				break
			}
			key := input.Event{Kind: input.Key, Code: 4, Down: true}
			if err := vi.event(winmedia.ViewerEvent{Event: key}); err != nil {
				t.Fatal(err)
			}
			if e := simAwait(t, ctx, edges); e != nil || !dev.State().Keys[key.Code] {
				t.Fatal("synthetic key not held", e)
			}
			if i == 3 {
				started := starts.Load()
				switching.Store(true)
				awaitReport(true, "")
				waitFor(func() bool { return !vi.keyboardActive() && dev.State().Neutral() })
				if p := d.Snapshot(); p.SessionState != hostDesktopSwitching || !p.Busy {
					t.Fatal("lost reservation or incorrect paused status", p)
				}
				select {
				case <-frames:
				default:
				}
				// Keep the locked reservation past the viewer's receive deadline.
				// Decoded untagged video must continue on this transport.
				until := time.NewTimer(defaultVideoRxTimeout + 500*time.Millisecond)
			paused:
				for {
					select {
					case <-frames:
					case <-until.C:
						break paused
					case <-connected:
						t.Fatal("locked viewer reconnected")
					case <-done:
						t.Fatal("locked viewer disconnected")
					case <-ctx.Done():
						t.Fatal("timed out waiting for paused video")
					}
				}
				simAwait(t, ctx, frames)
				before = acceptedReceipts.Load()
				switching.Store(false)
				awaitReport(true, "desktop")
				waitFor(func() bool { return acceptedReceipts.Load() > before && vi.keyboardActive() })
				// Simulate a protected foreground window on an ordinary desktop.
				dev.blocked.Store(true)
				_ = vi.event(winmedia.ViewerEvent{Event: key})
				if e := simAwait(t, ctx, edges); !errors.Is(e, input.ErrDevice) {
					t.Fatal("expected device rejection", e)
				}
				if !dev.State().Neutral() {
					t.Fatal("rejection retained held input")
				}
				before = acceptedReceipts.Load()
				dev.blocked.Store(false)
				waitFor(func() bool { return acceptedReceipts.Load() > before && vi.keyboardActive() })
				_ = vi.event(winmedia.ViewerEvent{Event: key})
				if e := simAwait(t, ctx, edges); e != nil || !dev.State().Keys[key.Code] {
					t.Fatal("same viewer failed to resume input", e)
				}
				switching.Store(true)
				awaitReport(true, "")
				localAction("set-control", "read-only")
				switching.Store(false)
				localAction("set-control", "allowed")
				waitFor(func() bool { return d.Snapshot().SessionState == hostOrdinaryDesktop && !vi.keyboardActive() })
				if d.Snapshot().ControlMode != "" || !dev.State().Neutral() || starts.Load() != started {
					t.Fatal("revoked viewer regained control or source restarted")
				}
				select {
				case <-connected:
					t.Fatal("transport reconnected")
				default:
				}
				moved.Store(true)
				pulse(notify)
				if got := simAwait(t, ctx, connected); got != mode {
					t.Fatal("reconnect changed negotiated channel shape", got)
				}
				awaitReport(true, "")
				simAwait(t, ctx, frames)
				if vi.keyboardActive() || starts.Load() != started || !dev.State().Neutral() {
					t.Fatal("revoked desktop reservation regained input on reconnect")
				}
				localAction("set-control", "read-only")
				localAction("disconnect", "")
				break
			}
			r := localAction("set-control", "read-only")
			if !r.CanDisconnect || !dev.State().Neutral() || policy.check() == nil {
				t.Fatal("live revocation did not release input")
			}
			awaitReport(true, "")
			// Drain the previous observation; video must keep decoding after revocation.
			select {
			case <-frames:
			default:
			}
			simAwait(t, ctx, frames)
			route.dropBye.Store(true)
			end()
		case 2:
			if mode != "" {
				t.Fatal("subsequent session retained permissions")
			}
			if localAction("disconnect", "").CanDisconnect {
				t.Fatal("local disconnect kept the inbound reservation")
			}
		case 4:
			sourceEnd <- winmedia.ErrWindowClosed
		}
		e = simAwait(t, ctx, done)
		if i == 5 {
			if !errors.Is(e, hostVideoEnd(byeSourceFailed)) {
				t.Fatalf("fatal source error did not terminate viewer: %v", e)
			}
		} else if e != nil {
			t.Fatal(e)
		}
		end()
		release()
		if i == 1 {
			select {
			case <-states:
				t.Fatal("did not keep source warm")
			case <-time.After(grace / 4):
			}
			if stops.Load() != 1 {
				t.Fatal("capture stopped during grace")
			}
		}
		awaitReady()
		if i == 5 {
			// A fatal source error releases the reservation for a fresh session.
			awaitReport(false, "desktop")
		} else {
			awaitReport(false, "")
		}
		if i == 0 || i == 2 || i == 4 {
			if err := d.SetControlAllowed(ctx, true); err != nil {
				t.Fatal(err)
			}
			awaitReport(false, "desktop")
		}
	}
	if starts.Load() != 6 || stops.Load() != 6 || !dev.State().Neutral() || d.input.Load() != nil {
		t.Fatal("source or input survived the last session")
	}
}

func TestHostDaemonControlsFollowContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var o residentOptions
	o.setHostDaemonControls(ctx, "host-daemon")
	if !o.headlessDesktop || o.hostControlsAvailable == nil || !o.hostControlsAvailable() {
		t.Fatal("running daemon requested a standalone sharing window")
	}
	cancel()
	if o.hostControlsAvailable() {
		t.Fatal("stopped daemon still owns capture")
	}
	for _, name := range []string{"app", "desktop-bridge", "paired-stream", "stream"} {
		var standalone residentOptions
		standalone.setHostDaemonControls(ctx, name)
		if standalone.headlessDesktop || standalone.hostControlsAvailable != nil {
			t.Fatalf("installed daemon controls for %s", name)
		}
	}
	existing := residentOptions{hostControlsAvailable: func() bool { return false }}
	existing.setHostDaemonControls(context.Background(), "host-daemon")
	if existing.hostControlsAvailable() {
		t.Fatal("replaced local liveness callback")
	}
}
