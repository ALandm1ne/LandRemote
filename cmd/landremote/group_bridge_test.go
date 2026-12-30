package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"landremote/internal/rendezvous"
)

func groupTestBridge(t *testing.T, url, pin string) *desktopBridge {
	t.Helper()
	dir := t.TempDir()
	local, err := rendezvous.LoadOrCreateIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	b := &desktopBridge{dir: dir, model: initTrayModel(ctx, residentOptions{dir: dir}, local, nil)}
	t.Cleanup(func() { cancel(); b.Close() })
	if url == "" {
		return b
	}
	client, err := rendezvous.StartClient(ctx, rendezvous.ClientConfig{URL: url, CertPin: pin, Token: "group-test", Identity: local})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	wait, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	if err := client.WaitConnected(wait); err != nil {
		t.Fatal(err)
	}
	router := newSignalRouter(ctx, client)
	peers := openPeerStore(dir)
	host := newHostDaemon(local, peers, router.host)
	router.group = newGroupSync(dir, local, client, func() { host.revalidateInbound(ctx) })
	r := &residentRun{dir: dir, ctx: ctx, host: host, tracker: newPeerStatusTracker(local, peers, router.status), router: router, client: client}
	b.model.r = r
	r.workers.Go(func() { router.group.run(ctx) })
	r.workers.Go(func() { router.Run(ctx) })
	// Use real admission and revocation checks. Stand in only for the
	// media loop that consumes the daemon's disconnect command.
	r.workers.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case cmd := <-host.commands:
				if cmd.kind != hostDisconnect {
					cmd.reply <- errors.New("unexpected host command")
					continue
				}
				host.report(hostOrdinaryDesktop, "", "", false, false, rendezvous.PeerRecord{})
				cmd.reply <- nil
			}
		}
	})
	t.Cleanup(func() { cancel(); r.workers.Wait() })
	return b
}

func groupRPC(t *testing.T, b *desktopBridge, op string, fields map[string]any) desktopReply {
	t.Helper()
	if fields == nil {
		fields = map[string]any{}
	}
	fields["v"], fields["op"] = 1, op
	data, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	q, ok := parseDesktopRequest(data)
	if !ok {
		t.Fatalf("invalid request for %s", op)
	}
	r := b.handle(t.Context(), q)
	if !r.OK {
		t.Fatalf("%s failed: %s (%s)", op, r.Code, r.Message)
	}
	if op != "group-create" && r.SecretKey != "" {
		t.Fatalf("%s leaked secret", op)
	}
	return r
}

func groupWorkbench(t *testing.T, resident *desktopBridge) *desktopBridge {
	t.Helper()
	r := resident.model.r
	w := standaloneWorkbench(r.dir, func(context.Context) (workbenchConn, error) {
		client, server := net.Pipe()
		r.workers.Go(func() {
			defer server.Close()
			serveWorkbenchConn(r.ctx, server, r, func() bool { return true })
		})
		return client, nil
	})
	b := &desktopBridge{dir: r.dir, worker: w, model: initTrayModel(r.ctx, residentOptions{dir: r.dir}, nil, w)}
	t.Cleanup(b.Close)
	return b
}

func awaitGroup(t *testing.T, label string, ready func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if ready() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", label)
}

func reportGroupController(t *testing.T, b *desktopBridge, peer string) {
	t.Helper()
	host := b.model.r.host
	rec, _, err := host.store.inbound(peer)
	if err != nil || accessSource(rec) != "group" {
		t.Fatal("missing inbound group grant", err)
	}
	host.report(hostOrdinaryDesktop, peer, "desktop", true, false, rec)
	var reply desktopReply
	b.projectControllers(&reply)
	if reply.ActiveInbound == nil || reply.ActiveInbound.DeviceID != peer ||
		reply.ActiveInbound.Source != "group" || reply.ActiveInbound.Name != rec.Label ||
		len(reply.Controllers) != 1 || !reply.Controllers[0].Active || reply.Controllers[0].Denied {
		t.Fatal("missing active group identity")
	}
}

func TestGroupBridgeWireRelay(t *testing.T) {
	url, pin, _, stop := startLocalRendezvous(t, "group-test")
	t.Cleanup(stop)
	a, b := groupTestBridge(t, url, pin), groupTestBridge(t, url, pin)
	admin, ga := a.groupContext()
	peer, gb := b.groupContext()
	c := groupRPC(t, a, "group-create", map[string]any{"name": "工作室", "passphrase": "original-passphrase"})
	if c.Group == nil || !c.Group.Initialized || c.Group.GroupName != "工作室" || !c.Group.IsAdmin || !c.Group.HasVault || c.Group.RosterRevision != 1 || len(c.SecretKey) != 32 || !json.Valid([]byte(c.VaultJSON)) {
		t.Fatal("incomplete group creation")
	}
	for _, name := range []string{"group-state.json", "group-admin-key.json", groupVaultFile} {
		data, err := os.ReadFile(filepath.Join(a.dir, name))
		if err != nil || bytes.Contains(data, []byte(c.SecretKey)) || bytes.Contains(data, []byte("original-passphrase")) {
			t.Fatalf("bad local artifact %s", name)
		}
	}
	add := groupRPC(t, a, "group-add-member", map[string]any{"publicKey": base64.StdEncoding.EncodeToString(peer.Public), "name": "笔记本", "canHost": true, "canController": true})
	if add.Group.PendingCount != 1 || len(add.Group.Members) != 2 {
		t.Fatal("missing pending member")
	}
	awaitGroup(t, "signed invitation", func() bool {
		gb.mu.Lock()
		defer gb.mu.Unlock()
		return gb.invite != nil
	})
	if _, err := gb.store.Load(); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unsolicited sync granted access")
	}
	if err := gb.join(strings.Repeat("0", 64)); err == nil {
		t.Fatal("accepted wrong group ID")
	}
	joined := groupRPC(t, groupWorkbench(t, b), "group-join", map[string]any{"groupId": c.Group.GroupID})
	if !joined.Group.Initialized || joined.Group.IsAdmin || joined.Group.HasVault {
		t.Fatal("wrong joined state")
	}
	confirmed := func(rev uint64) bool {
		snap, err := ga.store.Load()
		return err == nil && snap.Peers[peer.DeviceID].AppliedRevision == rev
	}
	awaitGroup(t, "signed membership receipt", func() bool { return confirmed(2) })
	reportGroupController(t, b, admin.DeviceID)
	groupRPC(t, a, "group-change-member", map[string]any{"deviceId": admin.DeviceID, "name": "工作室", "canHost": true, "canController": false})
	awaitGroup(t, "remote controller removal receipt", func() bool { return confirmed(3) })
	if b.model.r.host.ActivePeerID() != "" {
		t.Fatal("lost controller grant remained active after remote receipt")
	}
	if err := gb.store.SetDenied(admin.DeviceID, true); err != nil {
		t.Fatal(err)
	}
	reportGroupController(t, a, peer.DeviceID)
	updated := groupRPC(t, groupWorkbench(t, a), "group-change-member", map[string]any{"deviceId": peer.DeviceID, "name": "笔记本", "canHost": true, "canController": false})
	if a.model.r.host.ActivePeerID() != "" || updated.ActiveInbound != nil {
		t.Fatal("lost controller grant remained active after local mutation")
	}
	awaitGroup(t, "updated grant", func() bool { return confirmed(4) })
	if d, err := gb.store.Denylist(); err != nil || !d.Denied(admin.DeviceID) {
		t.Fatal("sync replaced local veto")
	}
	if _, _, err := openPeerStore(a.dir).inbound(peer.DeviceID); err == nil {
		t.Fatal("controller capability survived removal")
	}
	groupRPC(t, a, "group-sync-now", nil)
	before, err := ga.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	changed := groupRPC(t, a, "group-change-passphrase", map[string]any{"secretKey": c.SecretKey, "oldPassphrase": "original-passphrase", "newPassphrase": "new-passphrase"})
	after, err := ga.store.Load()
	if err != nil || before.Group.Digest() != after.Group.Digest() || before.Group.RosterRevision != after.Group.RosterRevision || changed.VaultJSON == c.VaultJSON || changed.Group.SyncedCount != 1 {
		t.Fatal("passphrase change touched the signed group or failed to rewrap")
	}
	if r := groupRPC(t, a, "group-export-vault", nil); r.VaultJSON != changed.VaultJSON {
		t.Fatal("export is not the current vault")
	}
	groupRPC(t, a, "group-remove-member", map[string]any{"deviceId": peer.DeviceID})
	awaitGroup(t, "removal delivered to departing device", func() bool {
		snap, err := gb.store.Load()
		_, ok := snap.Group.Member(peer.DeviceID)
		return err == nil && !ok && snap.Group.RosterRevision == 5
	})
	revoked := groupRPC(t, a, "group-revoke-admin", map[string]any{"targetDeviceId": admin.DeviceID, "secretKey": c.SecretKey, "passphrase": "new-passphrase"})
	if revoked.Group.IsAdmin || revoked.Group.AdminRevision != 2 {
		t.Fatal("offline admin revocation failed")
	}
	if _, err := ga.store.LoadAdminKey(); err == nil {
		t.Fatal("revoked admin key survived")
	}
}

func TestGroupBridgeCreationReceiptAndReset(t *testing.T) {
	b := groupTestBridge(t, "", "")
	id, _ := b.groupContext()
	if err := os.WriteFile(filepath.Join(b.dir, "controller-ui.json"), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	request := `{"v":1,"op":"group-create","name":"Local","passphrase":"one-time backup"}`
	var out bytes.Buffer
	err := serveDesktopRequests(t.Context(), io.NopCloser(strings.NewReader(request+"\n")), &out, func(q desktopRequest) desktopReply {
		r := b.handle(t.Context(), q)
		if !r.OK || r.Group == nil || !r.Group.Initialized {
			t.Fatal("preference errors masked committed group creation", r.Code)
		}
		// A large model must not suppress the only copy of the recovery key.
		r.Devices = make([]desktopDevice, 4096)
		return r
	})
	var receipt desktopReply
	if err != nil || json.Unmarshal(out.Bytes(), &receipt) != nil || !receipt.OK || len(receipt.SecretKey) != 32 || !json.Valid([]byte(receipt.VaultJSON)) {
		t.Fatal("missing one-time recovery data", err)
	}
	if _, err = rendezvous.ReplaceIdentity(b.dir); err != nil {
		t.Fatal(err)
	}
	if err = cleanupReplacedIdentity(b.dir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"group-state.json", "group-admin-key.json", "group-local-deny.json", groupVaultFile} {
		if _, err = os.Stat(filepath.Join(b.dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("retained %s after reset", name)
		}
	}
	q, _ := parseDesktopRequest([]byte(request))
	if _, err = q.Group.apply(b.dir, id); err == nil {
		t.Fatal("stale workbench recreated trust after identity change")
	}
}

func TestGroupBridgeManagedBlocked(t *testing.T) {
	for _, mode := range []ManagedMode{ManagedClient, ManagedUnavailable, Maintenance, RecoveryRequired, UpgradeRequired} {
		b := blockedBridge(mode)
		b.dir = t.TempDir()
		r := peerManageRPC(t, b, `{"v":1,"op":"group-create","name":"local","passphrase":"private"}`)
		if r.OK || r.Code != "managed-mode-unsupported" || r.Message != "托管模式下设备组授权将在 Phase 3 接入 UAC 审批策略，本机已配对控制端查看与撤销可正常使用。" || r.Group == nil || !r.Group.ManagedBlocked {
			t.Fatalf("managed mode %v: %s %q", mode, r.Code, r.Message)
		}
		if files, err := os.ReadDir(b.dir); err != nil || len(files) != 0 {
			t.Fatal("managed group operation touched standalone files")
		}
	}
}

type offlineGroupTestSignal struct{ *testSignal }

func (offlineGroupTestSignal) Connected() bool        { return false }
func (offlineGroupTestSignal) PeerOnline(string) bool { return false }

func TestGroupBridgeOfflineAndEnvelopeChecks(t *testing.T) {
	b := groupTestBridge(t, "", "")
	peer := seedPairedHost(t, b.dir, "Mac")
	groupRPC(t, b, "group-create", map[string]any{"name": "offline", "passphrase": "recovery"})
	r := groupRPC(t, b, "group-add-member", map[string]any{"name": "Mac", "deviceId": peer.DeviceID, "canHost": true, "canController": true})
	if r.Group.PendingCount != 1 {
		t.Fatal("expected pending sync")
	}
	id, _ := b.groupContext()
	g := newGroupSync(b.dir, id, newTestSignal(), nil)
	state, err := g.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	p, err := state.Group.SyncPayload(rendezvous.GroupSyncAck)
	if err != nil {
		t.Fatal(err)
	}
	env, err := groupEnvelope(peer, id.DeviceID, p)
	if err != nil {
		t.Fatal(err)
	}
	m := rendezvous.RelayMessage{From: peer.DeviceID, Envelope: env}
	m.Envelope.Sig = ""
	if err := g.receive(m); !errors.Is(err, rendezvous.ErrBadSignature) {
		t.Fatal("forged receipt", err)
	}
	m.Envelope = env
	if err := g.receive(m); err != nil {
		t.Fatal(err)
	}
	if err := g.receive(m); !errors.Is(err, rendezvous.ErrReplayedNonce) {
		t.Fatal("replayed receipt", err)
	}
	g.client = offlineGroupTestSignal{newTestSignal()}
	g.peerPresence(rendezvous.ClientEvent{Type: rendezvous.EventSignalDown})
	offline, err := g.store.Load()
	if err != nil || offline.Peers[peer.DeviceID].State != "offline" || offline.Peers[peer.DeviceID].AppliedRevision != p.Revision {
		t.Fatal("lost server should preserve receipt and report offline", err)
	}
	g.client = newTestSignal()
	g.peerPresence(rendezvous.ClientEvent{Type: rendezvous.EventPeerOnline, Peer: peer.DeviceID})
	online, err := g.store.Load()
	if err != nil || online.Peers[peer.DeviceID].State != "synced" {
		t.Fatal("matching receipt not restored when reconnected", err)
	}
	if err := os.WriteFile(filepath.Join(b.dir, "group-local-deny.json"), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	var snapshot desktopReply
	b.projectControllers(&snapshot)
	if len(snapshot.Controllers) != 1 || !snapshot.Controllers[0].Denied {
		t.Fatal("unreadable policy shown as allowing control")
	}
	p.StateJSON = json.RawMessage(`"` + strings.Repeat("x", groupRelayLimit-100) + `"`)
	if _, err := groupEnvelope(peer, id.DeviceID, p); !errors.Is(err, errGroupFrame) {
		t.Fatal("oversized relay allowed", err)
	}
	for _, bad := range []string{
		`{"op":"group-add-member","v":1,"name":"x","canHost":true,"canController":true}`,
		`{"op":"group-create","v":1,"name":"x","passphrase":"pw","secretKey":"bad"}`,
		`{"op":"group-export-vault","v":1,"deviceId":null}`,
		`{"op":"group-create","v":1,"name":"x","name":"y","passphrase":"pw"}`,
	} {
		if _, ok := parseDesktopRequest([]byte(bad)); ok {
			t.Fatal("invalid group payload accepted")
		}
	}
}
