package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"landremote/internal/rendezvous"
)

func seedPairedHost(t *testing.T, dir, label string) *rendezvous.Identity {
	t.Helper()
	peer, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	f := false
	rec := rendezvous.PeerRecord{
		DeviceID: peer.DeviceID,
		PubKey:   base64.StdEncoding.EncodeToString(peer.Public),
		Role:     rendezvous.RoleHost,
		Label:    label,
		Revoked:  &f,
	}
	if err := openPeerStore(dir).Upsert(rec); err != nil {
		t.Fatal(err)
	}
	return peer
}

func peerManageRPC(t *testing.T, b *desktopBridge, raw string) desktopReply {
	t.Helper()
	q, ok := parseDesktopRequest([]byte(raw))
	if !ok {
		t.Fatalf("rejected %s", raw)
	}
	return b.handle(t.Context(), q)
}

func TestPeerManageValidation(t *testing.T) {
	validID := strings.Repeat("ab", 32)
	for _, bad := range []string{
		`{"v":1,"op":"unpair-device","deviceId":"` + validID + `","direction":"outbound"}`,
		`{"v":1,"op":"unpair-device","deviceId":"` + validID + `","direction":null}`,
		`{"v":1,"op":"host-block-controller","deviceId":"` + validID + `","direction":"all"}`,
		`{"v":2,"op":"clear-all-peers"}`,
		`{"v":1,"op":"clear-all-peers","deviceId":"` + validID + `"}`,
		`{"v":1,"op":"reset-local-identity","extra":true}`,
		`{"v":1,"op":"unpair-device"}`,
		`{"v":1,"op":"unpair-device","deviceId":"short"}`,
		`{"v":1,"op":"unpair-device","deviceId":"` + strings.ToUpper(validID) + `"}`,
		`{"v":1,"op":"unpair-device","deviceId":"` + validID + `","extra":1}`,
	} {
		if _, ok := parseDesktopRequest([]byte(bad)); ok {
			t.Errorf("accepted invalid request: %s", bad)
		}
	}
	for _, good := range []string{
		`{"v":1,"op":"unpair-device","deviceId":"` + validID + `","direction":"inbound"}`,
		`{"v":1,"op":"host-unblock-controller","deviceId":"` + validID + `"}`,
		`{"v":1,"op":"unpair-device","deviceId":"` + validID + `"}`,
		`{"v":1,"op":"clear-all-peers"}`,
		`{"v":1,"op":"reset-local-identity"}`,
	} {
		if _, ok := parseDesktopRequest([]byte(good)); !ok {
			t.Errorf("rejected valid request: %s", good)
		}
	}
}

func TestDesktopUnpairDevice(t *testing.T) {
	t.Setenv("LANDREMOTE_SIGNAL_URL", "")
	dir := t.TempDir()
	id, err := rendezvous.LoadOrCreateIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	peerA := seedPairedHost(t, dir, "Alpha")
	peerB := seedPairedHost(t, dir, "Beta")

	// Seed per-peer preferences and signal policy for both peers.
	if _, err := updateDisplayPrefs(dir, peerA.DeviceID, func(c peerDisplayConfig) (peerDisplayConfig, error) {
		c.SuperScreenOnConnect = true
		return c, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := preferencesFor(dir, peerA.DeviceID).set(false, false); err != nil {
		t.Fatal(err)
	}
	if err := preferencesFor(dir, peerB.DeviceID).set(false, false); err != nil {
		t.Fatal(err)
	}
	cfg := testSignalConfig()
	cfg.PeerPolicies = map[string]rendezvous.PeerConnectPolicy{
		peerA.DeviceID: {BoundProfileID: "home", AllowFallback: true},
		peerB.DeviceID: {BoundProfileID: "work", AllowFallback: false},
	}
	if err := rendezvous.NewProfileStore(dir).Save(cfg); err != nil {
		t.Fatal(err)
	}

	m := initTrayModel(t.Context(), residentOptions{dir: dir}, id, nil)
	m.qtViewers = true
	b := &desktopBridge{dir: dir, model: m}
	defer b.Close()

	// Simulate an active outbound viewer targeting peerA.
	var stopped atomic.Bool
	done := make(chan struct{})
	m.viewer = &localViewer{
		peer: peerA.DeviceID,
		cancel: func() {
			if stopped.CompareAndSwap(false, true) {
				close(done)
			}
		},
		done: done,
	}

	r := peerManageRPC(t, b, `{"v":1,"op":"unpair-device","deviceId":"`+peerA.DeviceID+`"}`)
	if !r.OK || !stopped.Load() {
		t.Fatalf("unpair failed: ok=%v code=%s msg=%s stopped=%v", r.OK, r.Code, r.Message, stopped.Load())
	}
	if _, err := openPeerStore(dir).Get(peerA.DeviceID); !errors.Is(err, rendezvous.ErrPeerUnknown) {
		t.Fatalf("peerA still present: %v", err)
	}
	if _, err := openPeerStore(dir).Get(peerB.DeviceID); err != nil {
		t.Fatalf("peerB should remain paired: %v", err)
	}
	// PeerA prefs reset to defaults; peerB prefs untouched.
	if disp, err := loadPeerDisplayConfig(dir, peerA.DeviceID); err != nil || disp.SuperScreenOnConnect {
		t.Fatalf("peerA display prefs not cleared: %+v err=%v", disp, err)
	}
	if f, _, _ := preferencesFor(dir, peerA.DeviceID).snapshot(); !f.Clipboard {
		t.Fatalf("peerA transfer prefs cache not cleared: %+v", f)
	}
	if f, _, _ := preferencesFor(dir, peerB.DeviceID).snapshot(); f.Clipboard {
		t.Fatalf("peerB transfer prefs were cleared unexpectedly: %+v", f)
	}
	loadedCfg, err := rendezvous.NewProfileStore(dir).Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := loadedCfg.PeerPolicies[peerA.DeviceID]; exists {
		t.Fatal("peerA signal policy not removed")
	}
	if _, exists := loadedCfg.PeerPolicies[peerB.DeviceID]; !exists {
		t.Fatal("peerB signal policy removed unexpectedly")
	}
	// Unknown peer returns unknown-peer.
	missing := peerManageRPC(t, b, `{"v":1,"op":"unpair-device","deviceId":"`+peerA.DeviceID+`"}`)
	if missing.OK || missing.Code != "unknown-peer" {
		t.Fatalf("expected unknown-peer, got %+v", missing)
	}
}

func TestDesktopClearAllPeers(t *testing.T) {
	t.Setenv("LANDREMOTE_SIGNAL_URL", "")
	dir := t.TempDir()
	id, err := rendezvous.LoadOrCreateIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	peerA := seedPairedHost(t, dir, "Alpha")
	peerB := seedPairedHost(t, dir, "Beta")
	if err := preferencesFor(dir, peerA.DeviceID).set(false, false); err != nil {
		t.Fatal(err)
	}
	if err := saveControllerUIConfig(dir, controllerUIConfig{ThemeMode: "dark", AudioVolume: 42, HudVisible: true, HudPosX: -1, HudPosY: -1}); err != nil {
		t.Fatal(err)
	}
	cfg := testSignalConfig()
	cfg.PeerPolicies = map[string]rendezvous.PeerConnectPolicy{
		peerA.DeviceID: {BoundProfileID: "home"},
		peerB.DeviceID: {BoundProfileID: "work"},
	}
	if err := rendezvous.NewProfileStore(dir).Save(cfg); err != nil {
		t.Fatal(err)
	}

	m := initTrayModel(t.Context(), residentOptions{dir: dir}, id, nil)
	m.qtViewers = true
	b := &desktopBridge{dir: dir, model: m}
	defer b.Close()

	var stopped atomic.Bool
	done := make(chan struct{})
	m.viewer = &localViewer{
		peer:   peerB.DeviceID,
		cancel: func() { stopped.Store(true); close(done) },
		done:   done,
	}

	r := peerManageRPC(t, b, `{"v":1,"op":"clear-all-peers"}`)
	if !r.OK || !stopped.Load() || len(r.Devices) != 0 {
		t.Fatalf("clear-all-peers failed: ok=%v code=%s msg=%s", r.OK, r.Code, r.Message)
	}
	peers, err := openPeerStore(dir).List()
	if err != nil || len(peers) != 0 {
		t.Fatalf("expected 0 peers, got %d err=%v", len(peers), err)
	}
	// Identity, signaling profiles, and global UI prefs must remain intact.
	afterID, err := rendezvous.LoadExistingIdentity(dir)
	if err != nil || afterID.DeviceID != id.DeviceID {
		t.Fatalf("identity changed during clear-all-peers: err=%v", err)
	}
	ui, err := loadControllerUIConfig(dir)
	if err != nil || ui.ThemeMode != "dark" || ui.AudioVolume != 42 {
		t.Fatalf("global UI prefs altered: %+v err=%v", ui, err)
	}
	afterCfg, err := rendezvous.NewProfileStore(dir).Load()
	if err != nil || len(afterCfg.Profiles) != 2 || len(afterCfg.PeerPolicies) != 0 {
		t.Fatalf("signaling profiles corrupted or policies retained: %+v err=%v", afterCfg, err)
	}
	// Legacy peer files should also be removed; check clean dir without creating signal-profiles.json.
	noProfilesDir := t.TempDir()
	_ = seedPairedHost(t, noProfilesDir, "Solo")
	_ = clearAllSignalPeerPolicies(noProfilesDir)
	if _, err := os.Stat(filepath.Join(noProfilesDir, "signal-profiles.json")); !os.IsNotExist(err) {
		t.Fatal("clearAllSignalPeerPolicies created signal-profiles.json unnecessarily")
	}
}

func TestDesktopResetLocalIdentity(t *testing.T) {
	t.Setenv("LANDREMOTE_SIGNAL_URL", "")
	dir := t.TempDir()
	oldID, err := rendezvous.LoadOrCreateIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	_ = seedPairedHost(t, dir, "Alpha")
	cfg := testSignalConfig()
	if err := rendezvous.NewProfileStore(dir).Save(cfg); err != nil {
		t.Fatal(err)
	}

	m := initTrayModel(t.Context(), residentOptions{dir: dir}, oldID, nil)
	m.qtViewers = true
	b := &desktopBridge{
		dir:           dir,
		model:         m,
		serviceStatus: func() (bool, bool) { return true, true },
	}
	defer b.Close()

	// Never touch local identity while waiting for the service pipe.
	refused := peerManageRPC(t, b, `{"v":1,"op":"reset-local-identity"}`)
	if refused.OK || refused.Code != "service-unavailable" {
		t.Fatalf("expected service-unavailable refusal, got %+v", refused)
	}
	if cur, err := rendezvous.LoadExistingIdentity(dir); err != nil || cur.DeviceID != oldID.DeviceID {
		t.Fatal("identity mutated while service running")
	}

	// Refused while a session is active.
	b.serviceStatus = func() (bool, bool) { return false, false }
	m.viewer = &localViewer{peer: strings.Repeat("aa", 32)}
	busy := peerManageRPC(t, b, `{"v":1,"op":"reset-local-identity"}`)
	if busy.OK || busy.Code != "busy" {
		t.Fatalf("expected busy refusal, got %+v", busy)
	}
	m.viewer = nil

	// Succeeds when idle user-mode.
	ok := peerManageRPC(t, b, `{"v":1,"op":"reset-local-identity"}`)
	if !ok.OK || !ok.RestartBridge || len(ok.Devices) != 0 {
		t.Fatalf("reset-local-identity failed: ok=%v code=%s msg=%s restart=%v", ok.OK, ok.Code, ok.Message, ok.RestartBridge)
	}
	newID, err := rendezvous.LoadExistingIdentity(dir)
	if err != nil || newID.DeviceID == oldID.DeviceID {
		t.Fatalf("expected fresh DeviceID, old=%s new=%s err=%v", oldID.DeviceID, newID.DeviceID, err)
	}
	if peers, err := openPeerStore(dir).List(); err != nil || len(peers) != 0 {
		t.Fatalf("peers not cleared: %d err=%v", len(peers), err)
	}
	if afterCfg, err := rendezvous.NewProfileStore(dir).Load(); err != nil || len(afterCfg.Profiles) != 2 {
		t.Fatalf("signaling profiles lost after identity reset: err=%v", err)
	}
}

func TestResetIdentityFailureRecovery(t *testing.T) {
	dir := t.TempDir()
	id, err := rendezvous.LoadOrCreateIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	peer := seedPairedHost(t, dir, "Alpha")
	store := openPeerStore(dir)
	p := directProfile(localListener(t).Addr())
	cfg := rendezvous.ProfileConfig{Version: 1, DefaultProfileID: p.ID, Profiles: []rendezvous.SignalProfile{p}}
	if err := rendezvous.NewProfileStore(dir).Save(cfg); err != nil {
		t.Fatal(err)
	}
	m := initTrayModel(t.Context(), residentOptions{dir: dir}, id, nil)
	defer m.close()
	b := &desktopBridge{dir: dir, model: m}
	client, err := newDirectSignalClient(t.Context(), id, store, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m.r = &residentRun{host: &HostDaemon{id: id}, client: client, tracker: &PeerStatusTracker{}, cancel: cancel}

	// Make the atomic replacement fail without changing directory permissions.
	path := filepath.Join(dir, "device-key.json")
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	reply := b.handleResetLocalIdentity(t.Context())
	if reply.OK || reply.Code != "identity-error" || reply.RestartBridge || m.id != id || ctx.Err() == nil {
		t.Fatal("failed replacement did not retain the old identity", reply.Code)
	}
	// CGO-disabled builds reject native startup, but must still attempt it.
	if m.r == nil && (requireMedia() == nil || !m.startFailed) {
		t.Fatal("resident was not restarted")
	}
	if rec, err := store.Get(peer.DeviceID); err != nil || rec.IsRevoked() {
		t.Fatal("peer lost before replacement", err)
	}
}

func TestResetIdentityRestartsAfterCleanupError(t *testing.T) {
	dir := t.TempDir()
	id, err := rendezvous.LoadOrCreateIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	m := initTrayModel(t.Context(), residentOptions{dir: dir}, id, nil)
	defer m.close()
	b := &desktopBridge{dir: dir, model: m}
	writeWorkerStartupError(dir, errDirectTLS)
	if err := os.WriteFile(openPeerStore(dir).path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	reply := b.handleResetLocalIdentity(t.Context())
	current, err := rendezvous.LoadExistingIdentity(dir)
	if err != nil || current.DeviceID == id.DeviceID || current.DeviceID != m.id.DeviceID ||
		reply.OK || reply.Code != "store-error" || !reply.RestartBridge {
		t.Fatal("identity changed without recovery", reply.Code, err)
	}
	if _, ok := readWorkerStartupError(dir); ok {
		t.Fatal("stale failure survived reset")
	}
}

func TestDisconnectMatchingInboundWorker(t *testing.T) {
	id := strings.Repeat("ab", 32)
	other := id[:62] + "cd"
	calls := make(chan string, 4)
	w := &workbenchBackend{dial: func(context.Context) (workbenchConn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			var q workbenchRequest
			_ = readWorkbench(server, &q, 4096)
			calls <- q.Op
		}()
		return client, nil
	}}
	b := desktopBridge{worker: w}
	for _, s := range []*workbenchSnapshot{nil, {Busy: true}, {ActivePeerID: id}, {Busy: true, ActivePeerID: other}} {
		w.latest = s
		b.disconnectMatchingInbound(t.Context(), id, rendezvous.RoleController)
	}
	if len(calls) != 0 {
		t.Fatal("disconnected an unrelated session")
	}
	w.latest = &workbenchSnapshot{Busy: true, ActivePeerID: id}
	b.disconnectMatchingInbound(t.Context(), id, rendezvous.RoleController)
	if len(calls) != 1 || <-calls != "disconnect" {
		t.Fatal("matching controller was not disconnected")
	}
}

func TestDesktopPeerManageReadOnlyResident(t *testing.T) {
	b := desktopBridge{dir: t.TempDir()}
	id := strings.Repeat("cd", 32)
	for _, op := range []string{
		`{"v":1,"op":"unpair-device","deviceId":"` + id + `"}`,
		`{"v":1,"op":"clear-all-peers"}`,
		`{"v":1,"op":"reset-local-identity"}`,
	} {
		r := peerManageRPC(t, &b, op)
		if r.OK || r.Code != "resident-in-use" {
			t.Fatalf("expected resident-in-use for %s, got %+v", op, r)
		}
	}
	_ = context.Background()
	_ = json.Marshal
}

func TestPeerResetServiceController(t *testing.T) {
	for _, code := range []string{"ok", "store-error", "busy", "identity-error"} {
		t.Run(code, func(t *testing.T) {
			dir := t.TempDir()
			w := &workbenchBackend{latest: &workbenchSnapshot{}, dial: testWorkerDial(func(op string) workbenchReply {
				if op != "reset-identity" {
					t.Errorf("unexpected op %s", op)
				}
				return workbenchReply{Code: code}
			})}
			m := initTrayModel(t.Context(), residentOptions{dir: dir}, nil, w)
			b := desktopBridge{dir: dir, worker: w, model: m, serviceStatus: func() (bool, bool) { return true, true }}
			defer b.Close()
			done := make(chan struct{})
			m.viewer = &localViewer{done: done, cancel: func() { m.mu.Lock(); m.viewer = nil; m.mu.Unlock(); close(done) }}
			got := b.handle(t.Context(), desktopRequest{Op: "reset-local-identity"})
			recycle := code == "ok" || code == "store-error"
			if got.Code != code || got.RestartBridge != recycle || (w.latest == nil) != recycle || m.viewer != nil {
				t.Fatal(got.Code)
			}
		})
	}
}
