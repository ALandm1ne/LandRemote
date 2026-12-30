package main

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/Microsoft/go-winio"

	"landremote/internal/clipboardwire"
	"landremote/internal/rendezvous"
	"landremote/internal/transfer"
)

// Reserve real named pipes and session leases. No Qt client sends Hello, so
// the viewers remain in the connecting phase without dialing any peers.
func newMultiHostWorkbench(t *testing.T, n int) (*desktopBridge, []string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Skip("requires Qt viewer named pipes")
	}
	t.Setenv("LANDREMOTE_SIGNAL_URL", "")
	dir := t.TempDir()
	id, err := rendezvous.LoadOrCreateIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	state := &workbenchSnapshot{Busy: true, ControlAllowed: true}
	store := openPeerStore(dir)
	var peers []string
	for range n {
		p, err := rendezvous.NewEphemeralIdentity()
		if err != nil {
			t.Fatal(err)
		}
		revoked := false
		if err := store.Upsert(rendezvous.PeerRecord{
			DeviceID: p.DeviceID, PubKey: base64.StdEncoding.EncodeToString(p.Public),
			Role: rendezvous.RoleBoth, Revoked: &revoked, PairedAt: time.Now().Unix(),
		}); err != nil {
			t.Fatal(err)
		}
		peers = append(peers, p.DeviceID)
		state.Peers = append(state.Peers, PeerStatus{ID: p.DeviceID, PresenceKnown: true, Online: true,
			HostStatusPayload: rendezvous.HostStatusPayload{UpdatedAt: 1, Ready: true, SessionState: hostOrdinaryDesktop}})
	}
	before := localSessions.Load()
	backend := &workbenchBackend{latest: state}
	m := initTrayModel(t.Context(), residentOptions{dir: dir}, id, backend)
	backend.ctx = m.ctx
	m.qtViewers = true
	b := &desktopBridge{dir: dir, model: m}
	t.Cleanup(func() {
		b.Close()
		m.close()
		if after := localSessions.Load(); after != before {
			t.Errorf("session leases after shutdown = %d, want %d", after, before)
		}
	})
	return b, peers
}

func startMultiHostViewer(t *testing.T, b *desktopBridge, id string, readOnly bool) *localViewer {
	t.Helper()
	r := pairRPC(t, b, "start", map[string]any{"deviceId": id, "readOnly": readOnly})
	if !r.OK || r.ViewerSession == nil || r.ViewerSession.DeviceID != id || r.ViewerSession.ReadOnly != readOnly ||
		r.ViewerSession.Token == "" || r.ViewerSession.SessionID == "" || r.ViewerSession.PipeName == "" {
		t.Fatalf("start %s: %s, missing or invalid legacy descriptor", id, r.Code)
	}
	b.model.mu.Lock()
	defer b.model.mu.Unlock()
	v := b.model.viewers[id]
	if v == nil || !v.matches(r.ViewerSession.SessionID) {
		t.Fatal("start returned another viewer's descriptor")
	}
	return v
}

func checkMultiHostSet(t *testing.T, r desktopReply, ids ...string) {
	t.Helper()
	if !r.OK || r.ViewerSessions == nil || len(r.ViewerSessions) != len(ids) || (r.ViewerSession == nil) != (len(ids) == 0) {
		t.Fatalf("viewer set: %s, got %d sessions, want %d", r.Code, len(r.ViewerSessions), len(ids))
	}
	want := make(map[string]bool)
	for _, id := range ids {
		want[id] = true
	}
	for _, s := range r.ViewerSessions {
		if !want[s.DeviceID] || s.State == "" || s.PipeName == "" || s.SessionID == "" {
			t.Fatalf("unexpected or incomplete viewer %q", s.DeviceID)
		}
		delete(want, s.DeviceID)
	}
}

func TestMultiHostConcurrentAdmissionAndStop(t *testing.T) {
	before := localSessions.Load()
	b, ids := newMultiHostWorkbench(t, 5)
	m := b.model
	seenSession, seenPipe := map[string]bool{}, map[string]bool{}
	admit := func(wantBusy int, peers ...string) {
		t.Helper()
		type result struct {
			peer, code string
			session    *qtViewerSession
		}
		start := make(chan struct{})
		results := make(chan result, len(peers))
		for _, id := range peers {
			go func() {
				<-start
				code, session := m.viewSession(id, "auto", false, true)
				results <- result{id, code, session}
			}()
		}
		close(start)
		busy := 0
		for range peers {
			x := <-results
			if x.code == "viewer-busy" && x.session == nil {
				busy++
				continue
			}
			s := x.session
			if x.code != "ok" || s == nil || s.DeviceID != x.peer || s.Token == "" ||
				s.SessionID == "" || s.PipeName == "" || seenSession[s.SessionID] || seenPipe[s.PipeName] {
				t.Errorf("invalid concurrent admission for %s: %s", x.peer, x.code)
				continue
			}
			seenSession[s.SessionID], seenPipe[s.PipeName] = true, true
		}
		if busy != wantBusy {
			t.Fatalf("duplicate starts rejected = %d, want %d", busy, wantBusy)
		}
	}
	check := func(live ...string) {
		t.Helper()
		r := pairRPC(t, b, "snapshot", nil)
		checkMultiHostSet(t, r, live...)
		if !r.CanDisconnect || r.ControlPolicy != "allowed" || len(r.Devices) != len(ids) ||
			localSessions.Load()-before != int32(len(live)) {
			t.Fatalf("inbound or session accounting changed: busy=%v, policy=%s, leases=%d", r.CanDisconnect, r.ControlPolicy, localSessions.Load()-before)
		}
		phases := map[string]string{}
		for _, id := range ids {
			phases[id] = "ready"
			if len(live) == 4 {
				phases[id] = "waiting"
			}
		}
		for _, id := range live {
			phases[id] = "connected"
		}
		for _, d := range r.Devices {
			if d.Phase != phases[d.DeviceID] {
				t.Errorf("%s phase = %s, want %s", d.DeviceID, d.Phase, phases[d.DeviceID])
			}
		}
	}
	a, c := ids[0], ids[2]
	admit(1, a, ids[1], a)
	check(ids[:2]...)
	admit(0, c, ids[3])
	check(ids[:4]...)
	for id, want := range map[string]string{ids[4]: "viewer-limit", a: "viewer-busy"} {
		if r := pairRPC(t, b, "start", map[string]any{"deviceId": id}); r.OK || r.Code != want {
			t.Fatalf("start at capacity: %s, want %s", r.Code, want)
		}
	}
	var revealed string
	m.mu.Lock()
	for id, v := range m.viewers {
		v.reveal = func(context.Context) bool { revealed = id; return true }
	}
	old := m.viewers[c]
	m.mu.Unlock()
	target := map[string]any{"deviceId": c, "sessionId": old.qt.session.SessionID}
	if r := pairRPC(t, b, "reveal", target); !r.OK || revealed != c {
		t.Fatalf("reveal selected the wrong window: %s", r.Code)
	}
	checkMultiHostSet(t, pairRPC(t, b, "stop-viewer", target), a, ids[1], ids[3])
	select {
	case <-old.done:
	default:
		t.Fatal("stop acknowledged before window cleanup")
	}
	check(a, ids[1], ids[3])
	reopened := startMultiHostViewer(t, b, c, false)
	if reopened.matches(old.qt.session.SessionID) {
		t.Fatal("reopening reused a session ID")
	}
	for _, op := range []string{"reveal", "set-focused-viewer"} {
		if r := pairRPC(t, b, op, target); r.OK || r.Code != "no-viewer" {
			t.Fatalf("stale %s addressed replacement: %s", op, r.Code)
		}
	}
	checkMultiHostSet(t, pairRPC(t, b, "stop-viewer", target), ids[:4]...)
	check(ids[:4]...)
	r := pairRPC(t, b, "stop-viewer", nil)
	checkMultiHostSet(t, r)
	data, err := json.Marshal(r)
	var fields map[string]json.RawMessage
	if err != nil || json.Unmarshal(data, &fields) != nil || string(fields["viewerSessions"]) != "[]" {
		t.Fatal("last stop did not send an authoritative empty viewerSessions array")
	}
	check()
}

func TestMultiHostFocusAudioAndClipboard(t *testing.T) {
	b, ids := newMultiHostWorkbench(t, 3)
	a := startMultiHostViewer(t, b, ids[0], false)
	c := startMultiHostViewer(t, b, ids[1], false)
	readOnly := startMultiHostViewer(t, b, ids[2], true)
	for _, v := range []*localViewer{a, c} {
		// Negotiate permission without opening a real playback device.
		p := v.playback
		p.setSession(true)
		if !p.route(outputRequest{seq: p.current.Load().RouteSeq + 1}) ||
			!p.reserveEpoch(1) || !p.authorize(mediaReadToken{Epoch: 1}, true) {
			t.Fatal("failed to grant audio")
		}
		prefs := preferencesFor(b.dir, v.peer)
		if err := prefs.set(true, true); err != nil {
			t.Fatal(err)
		}
		if err := prefs.set(false, true); err != nil {
			t.Fatal(err)
		}
		s := newSharingEpoch(t.Context(), nil, prefs, func() uint64 { return 1 }, true, true, true)
		t.Cleanup(s.stop)
		s.v2 = true
		s.active.Store(true)
		s.remotePolicy.Store(&clipboardPolicy{Generation: 1, Clipboard: true, Files: true})
		b.model.mu.Lock()
		v.sharing = s
		v.setClipboardFocus(false)
		b.model.mu.Unlock()
	}
	check := func(r desktopReply, focus, audible *localViewer) {
		t.Helper()
		checkMultiHostSet(t, r, ids...)
		if focus != nil && r.ViewerSession.DeviceID != focus.peer {
			t.Error("legacy descriptor does not follow focus")
		}
		for _, d := range r.ViewerSessions {
			b.model.mu.Lock()
			v := b.model.viewers[d.DeviceID]
			b.model.mu.Unlock()
			if d.Focused != (v == focus) || d.AudioActive != (v == audible) || d.ReadOnly != v.readOnly {
				t.Errorf("wrong projection for %s: focused=%v active=%v readOnly=%v", d.DeviceID, d.Focused, d.AudioActive, d.ReadOnly)
			}
			if !v.focusManaged || v.clipboardFocused.Load() != (v == focus && !v.readOnly) {
				t.Errorf("wrong clipboard owner for %s", v.peer)
			}
			audio := v.playback.current.Load()
			if v != focus && audio.Volume != 0 || v == audible && (audio.Volume == 0 || audio.Muted) ||
				r.AudioMuted && audio.Volume != 0 {
				t.Errorf("wrong playback gain for %s: volume=%d muted=%v", v.peer, audio.Volume, audio.Muted)
			}
		}
	}
	focus := func(v *localViewer) desktopReply {
		t.Helper()
		if v == nil {
			return pairRPC(t, b, "set-focused-viewer", map[string]any{"deviceId": ""})
		}
		return pairRPC(t, b, "set-focused-viewer", map[string]any{"deviceId": v.peer, "sessionId": v.qt.session.SessionID})
	}
	check(pairRPC(t, b, "snapshot", nil), nil, nil)
	check(focus(a), a, a)
	grant := a.sharing.clipboardGrant()
	a.sharing.applied.Store(&grant)
	options, _ := a.sharing.watcherCallbacks(t.Context(), grant, nil)
	legacy := a.clipboardOptions(options)
	options.OnOffer = func(clipboardwire.Message) { t.Error("automatic clipboard export") }
	options.LazyFiles = true
	watcher := a.clipboardOptions(options)
	if legacy.Allowed() || !watcher.AllowedKind(clipboardwire.KindText) ||
		watcher.AllowedKind(clipboardwire.KindImagePNG) || watcher.AllowedKind(clipboardwire.KindFileList) ||
		watcher.LazyFiles || watcher.OnChange != nil || watcher.OnOffer != nil {
		t.Fatal("multi-window watcher did not restrict synchronization to incoming v2 text")
	}
	store := &loopFileStore{dir: t.TempDir(), offers: make(chan transfer.Offer, 2)}
	files := viewerFileStore{store}
	if _, err := files.Resolve(transfer.Offer{TargetKind: transfer.Clipboard}); !errors.Is(err, errSharingUnavailable) || len(store.offers) != 0 {
		t.Fatal("clipboard transfer reached the file store")
	}
	if !a.sharing.clipAllowed(grant, clipboardwire.KindText) || c.sharing.clipboardGrant().Clipboard {
		t.Fatal("text clipboard not exclusive to first viewer")
	}
	check(focus(c), c, c)
	if watcher.Allowed() || a.sharing.clipAllowed(grant, clipboardwire.KindText) || !c.sharing.clipboardGrant().Clipboard ||
		!grant.sameFiles(a.sharing.grant()) {
		t.Fatal("clipboard handoff retained old authority or disrupted file transfers")
	}
	if dir, err := files.Resolve(transfer.Offer{TargetKind: transfer.Downloads}); err != nil || dir != store.dir {
		t.Fatal("explicit download was blocked by the clipboard gate")
	}
	check(focus(a), a, a)
	if watcher.Allowed() || a.sharing.clipboardGrant() == grant || a.sharing.clipAllowed(grant, clipboardwire.KindText) {
		t.Fatal("stale clipboard work survived a focus round trip")
	}
	check(pairRPC(t, b, "set-audio-mute", map[string]any{"mode": "muted"}), a, nil)
	check(focus(c), c, nil)
	check(pairRPC(t, b, "set-audio-mute", map[string]any{"mode": "unmuted"}), c, c)
	c.playback.setMuted(true)
	check(focus(a), a, a)
	check(focus(c), c, nil)
	if !c.playback.current.Load().Muted {
		t.Fatal("switching focus cleared per-window mute")
	}
	check(focus(readOnly), readOnly, nil)
	check(focus(nil), nil, nil)
	check(focus(a), a, a)
	r := pairRPC(t, b, "stop-viewer", map[string]any{"deviceId": a.peer})
	checkMultiHostSet(t, r, c.peer, readOnly.peer)
	for _, v := range []*localViewer{a, c, readOnly} {
		if v.clipboardFocused.Load() || v.playback.current.Load().Volume != 0 {
			t.Fatal("closing focused viewer left an audio or clipboard owner")
		}
	}
	b.model.close()
	for _, v := range []*localViewer{c, readOnly} {
		select {
		case <-v.done:
		default:
			t.Fatal("shutdown failed to drain every remaining viewer")
		}
	}
}

func TestMultiHostPeerRemovalIsolation(t *testing.T) {
	b, ids := newMultiHostWorkbench(t, 4)
	var viewers []*localViewer
	for _, id := range ids {
		viewers = append(viewers, startMultiHostViewer(t, b, id, false))
	}
	checkMultiHostSet(t, pairRPC(t, b, "set-focused-viewer", map[string]any{"deviceId": ids[1]}), ids...)
	r := pairRPC(t, b, "host-block-controller", map[string]any{"deviceId": ids[0]})
	checkMultiHostSet(t, r, ids[1:]...)
	denied := false
	for _, c := range r.Controllers {
		if c.DeviceID == ids[0] {
			denied = c.Denied
		}
	}
	if !denied || len(r.Controllers) != 4 {
		t.Fatal("controller denial was lost during outbound teardown")
	}
	r = pairRPC(t, b, "unpair-device", map[string]any{"deviceId": ids[2]})
	checkMultiHostSet(t, r, ids[1], ids[3])
	if _, err := openPeerStore(b.dir).Get(ids[2]); !errors.Is(err, rendezvous.ErrPeerUnknown) {
		t.Fatalf("unpaired record still present: %v", err)
	}
	if !r.CanDisconnect || !r.ViewerSession.Focused || r.ViewerSession.DeviceID != ids[1] {
		t.Fatal("unrelated peer removal disrupted inbound hosting or viewer focus")
	}
	for i, v := range viewers {
		select {
		case <-v.done:
			if i == 1 || i == 3 {
				t.Fatalf("unrelated viewer %d stopped", i)
			}
		default:
			if i == 0 || i == 2 {
				t.Fatalf("removed viewer %d still running", i)
			}
		}
	}
	checkMultiHostSet(t, pairRPC(t, b, "clear-all-peers", nil))
	if remaining, err := openPeerStore(b.dir).List(); err != nil || len(remaining) != 0 {
		t.Fatalf("clear-all-peers left %d records: %v", len(remaining), err)
	}
}

func TestMultiHostUpdatePreflightAndDrain(t *testing.T) {
	before := localSessions.Load()
	b, host, helper := newBridgeUpdateFixture(t)
	m := b.model
	// Hold each real lease until both viewers receive cancellation. This
	// catches waiting for one slow window before signaling the next one.
	cancelled := make(chan string, 2)
	var finish []func()
	for _, peer := range []string{"one", "two"} {
		release, err := acquireSessionLease(b.dir)
		if err != nil {
			t.Fatal(err)
		}
		v := &localViewer{peer: peer, verified: true, done: make(chan struct{}), cancel: func() { cancelled <- peer }}
		m.viewers[peer] = v
		done := sync.OnceFunc(func() { m.finishViewer(v, release, nil) })
		t.Cleanup(done)
		finish = append(finish, done)
	}
	_, a, err := m.maintenanceSnapshotV2(t.Context())
	if err != nil || a.ActiveSessions != 2 || !a.SessionBusy || a.Busy || !a.CanStopOutbound || a.OutboundState != "connected" {
		t.Fatal("bad outbound accounting", a, err)
	}
	preflight := func() desktopUpdatePreflight {
		t.Helper()
		r := desktopUpdateRPC(t, b, `{"v":1,"op":"prepare-update"}`)
		p := r.UpdatePreflight
		if !r.OK || p == nil || p.Blocked || !p.NeedsConfirmation || !p.OutboundActive || !p.CanStopOutbound {
			t.Fatalf("bad preflight: code=%s, result=%+v", r.Code, p)
		}
		return *p
	}
	if p := preflight(); p.InboundActive || p.SessionSummary != "当前存在 2 个活动远控窗口" {
		t.Fatal(p)
	}
	host.activity = SessionActivitySnapshot{Busy: true, InboundState: "connected", ActiveSessions: 1, CanDisconnectInbound: true}
	m.viewers["two"].superScreenActive = true
	if _, a, err := m.maintenanceSnapshotV2(t.Context()); err != nil || a.ActiveSessions != 3 ||
		!a.Busy || !a.CanDisconnectInbound || !a.SuperScreenActive || !a.CanStopOutbound {
		t.Fatal("inbound and outbound were not counted independently", a, err)
	}
	if p := preflight(); !p.InboundActive || !p.CanDisconnectInbound || !p.SuperScreenActive {
		t.Fatal("incoming host and viewer display state lost", p)
	}
	host.activity = SessionActivitySnapshot{}
	m.viewers["two"].superScreenActive = false
	startBridgeAuthorization(t, b, helper, confirmedApply)
	if len(cancelled) != 0 || localSessions.Load() != before+2 {
		t.Fatal("preflight or elevation prompt interrupted viewers")
	}
	helper.decision <- nil
	seen := make(map[string]bool)
	for range 2 {
		select {
		case peer := <-cancelled:
			seen[peer] = true
		case <-time.After(3 * time.Second):
			t.Fatal("not all viewers received cancellation", seen, b.updater.Snapshot())
		}
	}
	if !seen["one"] || !seen["two"] {
		t.Fatal("duplicate viewer cancellation", seen)
	}
	finish[0]()
	if localSessions.Load() != before+1 || b.updater.Snapshot().HandoffCommitted {
		t.Fatal("handoff proceeded while one viewer still held its lease")
	}
	finish[1]()
	s := waitUpdate(t, b.updater, func(s DesktopUpdateStatus) bool { return s.State == "launching" })
	if !s.HandoffCommitted || helper.commits != 1 || localSessions.Load() != before {
		t.Fatal("update did not drain all outbound viewers", s, helper.commits, localSessions.Load())
	}
}

func TestMultiHostViewerCommandValidation(t *testing.T) {
	for _, line := range []string{
		`{"v":1,"op":"stop-viewer","deviceId":""}`,
		`{"v":1,"op":"stop-viewer","deviceId":null}`,
		`{"v":1,"op":"stop-viewer","sessionId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`,
		`{"v":1,"op":"stop-viewer","deviceID":"bad"}`,
		`{"v":1,"op":"set-focused-viewer"}`,
		`{"v":1,"op":"set-focused-viewer","deviceId":null}`,
		`{"v":1,"op":"set-focused-viewer","deviceId":"bad"}`,
		`{"v":1,"op":"reveal"}`,
		`{"v":1,"op":"reveal","deviceId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","sessionId":"bad"}`,
	} {
		if _, ok := parseDesktopRequest([]byte(line)); ok {
			t.Errorf("accepted invalid viewer target: %s", line)
		}
	}
}

func TestMultiHostSignalRouting(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client := newTestSignal()
	root := newSignalRouter(ctx, client)
	s := &workbenchSignals{root: root, routes: make(map[string]*viewerRoute)}
	d := newHostDaemon(nil, nil, root.host)
	go root.Run(ctx)
	go s.run(ctx, d)

	open := func(peer, sid string) (*viewerRoute, func()) {
		t.Helper()
		live, stop := context.WithCancel(ctx)
		t.Cleanup(stop)
		c, release, err := s.open(live, peer, stop)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
		if err := c.SendRelay(peer, rendezvous.Envelope{Kind: rendezvous.KindHello, SessionID: sid}); err != nil {
			t.Fatal(err)
		}
		return c.(*viewerRoute), release
	}
	send := func(peer, sid, kind string) {
		t.Helper()
		select {
		case client.in <- rendezvous.RelayMessage{From: peer, Envelope: rendezvous.Envelope{Kind: kind, SessionID: sid}}:
		case <-ctx.Done():
			t.Fatal("stalled signal reader")
		}
	}
	expect := func(v *viewerRoute, sid, kind string) {
		t.Helper()
		m := simAwait(t, ctx, v.Incoming())
		if m.From != v.peer || m.Envelope.Kind != kind || m.Envelope.SessionID != sid {
			t.Fatalf("misrouted relay to %s: %+v", v.peer, m)
		}
	}
	// A session ID by itself is insufficient, even within one workbench.
	a, release := open("a", "shared")
	b, _ := open("b", "shared")
	send("a", "stale", rendezvous.KindBye)
	send("c", "shared", rendezvous.KindReady)
	send("b", "shared", rendezvous.KindReady)
	send("a", "shared", rendezvous.KindAnswer)
	expect(a, "shared", rendezvous.KindAnswer)
	expect(b, "shared", rendezvous.KindReady)
	if err := a.SendRelay("a", rendezvous.Envelope{Kind: rendezvous.KindHello, SessionID: "new"}); err != nil {
		t.Fatal(err)
	}
	send("a", "shared", rendezvous.KindBye)
	send("a", "new", rendezvous.KindReady)
	expect(a, "new", rendezvous.KindReady)

	// Saturating A must cancel only A. B and presence still progress.
	for range cap(a.in) + 1 {
		send("a", "new", rendezvous.KindVideoPath)
	}
	simAwait(t, ctx, a.ctx.Done())
	send("b", "shared", rendezvous.KindAnswer)
	send("a", statusSession, rendezvous.KindHostStatus)
	expect(b, "shared", rendezvous.KindAnswer)
	if m := simAwait(t, ctx, root.status.in); m.From != "a" || b.ctx.Err() != nil {
		t.Fatal("overflow disrupted another viewer or status")
	}
	release()
	reopened, _ := open("a", "replacement")
	release()
	send("a", "new", rendezvous.KindBye)
	send("a", "replacement", rendezvous.KindReady)
	expect(reopened, "replacement", rendezvous.KindReady)
}

// Two synthetic desktops traverse the real WSS client, WebRTC and independent
// Qt pipes. A connected descriptor alone is not proof that both deliver video.
func TestMultiHostPairedLoopback(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("requires Qt viewer named pipes")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	const token = "multi-host-loopback"
	url, pin, _, stop := startLocalRendezvous(t, token)
	defer stop()
	client := func(id *rendezvous.Identity) *rendezvous.Client {
		t.Helper()
		c, err := rendezvous.StartClient(ctx, rendezvous.ClientConfig{URL: url, CertPin: pin, Token: token, Identity: id})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Close)
		if err := c.WaitConnected(ctx); err != nil {
			t.Fatal(err)
		}
		return c
	}
	ep := loopEndpoint(t)
	sample := func(context.Context) (endpoint, error) { return ep, nil }
	dir := t.TempDir()
	self, err := rendezvous.LoadOrCreateIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	store := openPeerStore(dir)
	var peers []string
	for range 2 {
		host, err := rendezvous.NewEphemeralIdentity()
		if err != nil {
			t.Fatal(err)
		}
		hostStore, paired := pairStores(t, host, self)
		rec, err := paired.Get(host.DeviceID)
		if err != nil || store.Upsert(rec) != nil {
			t.Fatal("could not pair loopback host", err)
		}
		d := newHostDaemon(host, hostStore, client(host))
		d.probeDesktop = func() string { return hostOrdinaryDesktop }
		d.lanIP = testPrivateAddr(host, self).String()
		go d.Run(ctx, PairedVideoHostConfig{
			Source: "pattern", Policy: tempPolicy(t), SampleEndpoint: sample, NewPeer: loopbackVideoPeerFactory(),
			RunSource: assistTestSource, AllowLoopback: true, DisableAudio: true,
		})
		defer func() { cancel(); <-d.done }()
		peers = append(peers, host.DeviceID)
	}
	m := initTrayModel(ctx, residentOptions{dir: dir, disableInboundHost: true}, self, nil)
	m.qtViewers = true
	vc := client(self)
	root := newSignalRouter(m.ctx, vc)
	root.dir = dir
	tracker := newPeerStatusTracker(self, store, root.status)
	d := newHostDaemon(self, store, root.host)
	m.signals = &workbenchSignals{root: root, routes: make(map[string]*viewerRoute)}
	m.r = &residentRun{ctx: m.ctx, cancel: m.cancel, client: vc, host: d, tracker: tracker, router: root, disableInboundHost: true}
	m.r.workers.Go(func() { root.Run(m.ctx) })
	m.r.workers.Go(func() { m.signals.run(m.ctx, d) })
	m.r.workers.Go(func() { _ = tracker.Run(m.ctx) })
	m.runController = func(c context.Context, cfg PairedVideoControllerConfig) error {
		cfg.SampleEndpoint, cfg.NewPeer, cfg.AllowLoopback = sample, loopbackVideoPeerFactory(), true
		cfg.DisableAudio = true
		return RunPairedVideoController(c, cfg)
	}
	defer m.close()
	b := &desktopBridge{model: m, dir: dir}
	defer b.Close()
	sharingWait(t, "two ready hosts", func() bool {
		rows := m.snapshot().peers
		return len(rows) == 2 && peerPhase(rows[0]) == "ready" && peerPhase(rows[1]) == "ready"
	})
	open := func(id string) net.Conn {
		t.Helper()
		v := startMultiHostViewer(t, b, id, true)
		s := v.qt.snapshot()
		c, err := winio.DialPipeContext(ctx, s.PipeName)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		until, _ := ctx.Deadline()
		_ = c.SetDeadline(until)
		if err := writeQtFrame(c, qtJSON(qtHello, qtHelloMsg{Version: 1, Token: s.Token})); err != nil {
			t.Fatal(err)
		}
		return c
	}
	frame := func(c net.Conn) uint64 {
		t.Helper()
		for {
			f, err := readQtFrame(c, qtServerMessage)
			if err != nil {
				t.Fatal("video pipe", err, m.snapshot().msg)
			}
			if f.kind == qtVideoAU {
				return binary.LittleEndian.Uint64(f.data[16:])
			}
		}
	}
	a, bPipe := open(peers[0]), open(peers[1])
	frame(a)
	seq := frame(bPipe)
	frame(a)
	checkMultiHostSet(t, pairRPC(t, b, "snapshot", nil), peers...)
	checkMultiHostSet(t, pairRPC(t, b, "stop-viewer", map[string]any{"deviceId": peers[0]}), peers[1])
	if frame(bPipe) <= seq {
		t.Fatal("second stream failed to advance after the first closed")
	}
}
