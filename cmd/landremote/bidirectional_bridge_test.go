package main

import (
	"encoding/base64"
	"net"
	"testing"
	"time"

	"landremote/internal/rendezvous"
)

func TestBidirectionalPairTransports(t *testing.T) {
	t.Setenv("LANDREMOTE_SIGNAL_URL", "")
	for _, transport := range []string{"direct", rendezvous.ModeSignalServer} {
		t.Run(transport, func(t *testing.T) {
			var options residentOptions
			open := map[string]any{"role": "both", "transport": transport, "label": "Studio"}
			join := map[string]any{"role": "both", "transport": transport, "label": "Laptop"}
			if transport == "direct" {
				ln, err := net.Listen("tcp4", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				open["listenPort"] = ln.Addr().(*net.TCPAddr).Port
				join["directAddr"] = ln.Addr().String()
				ln.Close()
			} else {
				url, pin, _, stop := startLocalRendezvous(t, "pair-both")
				t.Cleanup(stop)
				t.Setenv("LANDREMOTE_SIGNAL_TOKEN", "pair-both")
				options.signal, options.pin = url, pin
			}
			a, b := pairBridgeFixture(t, options), pairBridgeFixture(t, options)
			if r := pairRPC(t, a, "start-pair", open); !r.OK {
				t.Fatal(r.Message)
			}
			join["code"] = pairPhase(t, a, "waiting").PairState.Code
			if r := pairRPC(t, b, "start-pair", join); !r.OK {
				t.Fatal(r.Message)
			}
			left, right := pairPhase(t, a, "paired"), pairPhase(t, b, "paired")
			if left.PairState.SAS == "" || left.PairState.SAS != right.PairState.SAS {
				t.Fatal("SAS mismatch")
			}
			for _, r := range []desktopReply{left, right} {
				if len(r.Devices) != 1 || len(r.Controllers) != 1 || r.Controllers[0].DeviceID != r.Devices[0].DeviceID ||
					r.Controllers[0].Role != "both" || !r.Controllers[0].CanController || !r.Controllers[0].CanHost || r.Controllers[0].Denied {
					t.Fatal("missing bidirectional projection")
				}
			}
		})
	}
}

func TestBidirectionalActiveIdentityStaysLocal(t *testing.T) {
	host, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	peer, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	store, _ := pairStores(t, host, peer)
	record, _, err := store.inbound(peer.DeviceID)
	if err != nil {
		t.Fatal(err)
	}
	record.Label = "Private Controller"
	signal := newTestSignal()
	d := newHostDaemon(host, store, signal)
	d.lanIP = testPrivateAddr(host, peer).String()
	d.report(hostOrdinaryDesktop, peer.DeviceID, "desktop", true, false, record)
	if active := d.ActiveInbound(); active == nil || active.Name != record.Label || active.ConnectedAt == 0 {
		t.Fatal("missing local session identity")
	}
	select {
	case frame := <-signal.out:
		status, err := rendezvous.OpenHostStatus(peer, host.Public, frame.Envelope, time.Now())
		if err != nil || status.ActivePeer != "" || !status.Busy {
			t.Fatal("remote status did not preserve privacy", err)
		}
	default:
		t.Fatal("missing status publication")
	}
}

func TestBidirectionalReversePairAndDirectionalUnpair(t *testing.T) {
	url, pin, _, stop := startLocalRendezvous(t, "group-test")
	t.Cleanup(stop)
	b := groupTestBridge(t, url, pin)
	r := b.model.r
	r.workers.Go(func() { _ = r.tracker.Run(r.ctx) })
	peer := seedPairedHost(t, b.dir, "Studio")
	store := r.host.store
	if _, _, err := store.inbound(peer.DeviceID); err == nil {
		t.Fatal("silently extended existing pairing")
	}
	p, err := store.Get(peer.DeviceID)
	if err != nil {
		t.Fatal(err)
	}
	p.Role = rendezvous.RoleController
	if err := saveStandalonePair(b.dir, p); err != nil {
		t.Fatal(err)
	}
	before, _, err := store.outbound(peer.DeviceID)
	if err != nil {
		t.Fatal(err)
	}
	in, _, err := store.inbound(peer.DeviceID)
	if err != nil {
		t.Fatal(err)
	}
	r.host.report(hostOrdinaryDesktop, peer.DeviceID, "desktop", true, false, in)
	s := pairRPC(t, b, "snapshot", nil)
	if s.ActiveInbound == nil || s.ActiveInbound.DeviceID != peer.DeviceID || s.ActiveInbound.Name != "Studio" ||
		s.ActiveInbound.Source != "pairwise" || s.ActiveInbound.ConnectedAt <= 0 || !s.CanDisconnect || len(s.Controllers) != 1 || !s.Controllers[0].Active {
		t.Fatal("missing active pairing identity")
	}
	obs := r.observation()
	if obs.ActivePeerID != peer.DeviceID || obs.ActiveSince != s.ActiveInbound.ConnectedAt || obs.ActivePeerName != "Studio" {
		t.Fatal("inconsistent observation")
	}
	reply := pairRPC(t, b, "unpair-device", map[string]any{"deviceId": peer.DeviceID, "direction": "inbound"})
	if !reply.OK || r.host.ActivePeerID() != "" || reply.ActiveInbound != nil || len(reply.Controllers) != 0 {
		t.Fatal("failed to disconnect", reply.Code)
	}
	if _, _, err = store.inbound(peer.DeviceID); err == nil {
		t.Fatal("inbound access survived")
	}
	after, _, err := store.outbound(peer.DeviceID)
	if err != nil || after.Role != "host" || !samePair(before, after) {
		t.Fatal("outbound lease lost", err)
	}
	if _, err = store.SetRevoked(peer.DeviceID, true, 0); err != nil {
		t.Fatal(err)
	}
	if err = saveStandalonePair(b.dir, p); err != nil {
		t.Fatal(err)
	}
	if p, err = store.Get(peer.DeviceID); err != nil || p.Role != "controller" {
		t.Fatal("revoked direction resurrected")
	}
}

func TestBidirectionalVetoSurvivesEnrollment(t *testing.T) {
	url, pin, _, stop := startLocalRendezvous(t, "group-test")
	t.Cleanup(stop)
	b := groupTestBridge(t, url, pin)
	r := b.model.r
	r.workers.Go(func() { _ = r.tracker.Run(r.ctx) })
	peer, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	key := base64.StdEncoding.EncodeToString(peer.Public)
	s := r.host.store
	if err := s.Upsert(rendezvous.PeerRecord{DeviceID: peer.DeviceID, PubKey: key, Role: rendezvous.RoleController, Label: "Notebook", PairedAt: time.Now().Unix()}); err != nil {
		t.Fatal(err)
	}
	rec, _, err := s.inbound(peer.DeviceID)
	if err != nil {
		t.Fatal(err)
	}
	r.host.report(hostOrdinaryDesktop, peer.DeviceID, "desktop", true, false, rec)
	args := map[string]any{"deviceId": peer.DeviceID}
	block := pairRPC(t, b, "host-block-controller", args)
	if !block.OK || block.ActiveInbound != nil || r.host.ActivePeerID() != "" {
		t.Fatal("blocking did not terminate active controller", block.Code)
	}
	groupRPC(t, b, "group-create", map[string]any{"name": "Studio", "passphrase": "backup phrase"})
	add := groupRPC(t, b, "group-add-member", map[string]any{"publicKey": key, "name": "Notebook", "canHost": true, "canController": true})
	if len(add.Controllers) != 2 || !add.Controllers[0].Denied || !add.Controllers[1].Denied {
		t.Fatal("overlapping grants did not reflect the existing veto")
	}
	if _, _, err := s.inbound(peer.DeviceID); err == nil {
		t.Fatal("enrollment bypassed a blocked controller")
	}
	if _, _, err := s.outbound(peer.DeviceID); err != nil {
		t.Fatal("lost independent outbound grant", err)
	}
	restore := pairRPC(t, b, "host-unblock-controller", args)
	if !restore.OK || len(restore.Controllers) != 2 || restore.Controllers[0].Denied || restore.Controllers[1].Denied {
		t.Fatal("explicit restoration failed", restore.Code)
	}
	if _, _, err := s.inbound(peer.DeviceID); err != nil {
		t.Fatal(err)
	}
}

func TestBidirectionalOfflineVeto(t *testing.T) {
	t.Setenv("LANDREMOTE_SIGNAL_URL", "")
	for _, source := range []string{"pairwise", "group"} {
		t.Run(source, func(t *testing.T) {
			b := pairBridgeFixture(t, residentOptions{})
			peer, err := rendezvous.NewEphemeralIdentity()
			if err != nil {
				t.Fatal(err)
			}
			key := base64.StdEncoding.EncodeToString(peer.Public)
			s := openPeerStore(b.dir)
			if source == "group" {
				groupRPC(t, b, "group-create", map[string]any{"name": "Study", "passphrase": "backup passphrase"})
				groupRPC(t, b, "group-add-member", map[string]any{"publicKey": key, "name": "Notebook", "canHost": true, "canController": true})
			} else if err := s.Upsert(rendezvous.PeerRecord{DeviceID: peer.DeviceID, Role: rendezvous.RoleBoth, Label: "Notebook", PubKey: key, PairedAt: time.Now().Unix()}); err != nil {
				t.Fatal(err)
			}
			if _, _, err = s.inbound(peer.DeviceID); err != nil {
				t.Fatal(err)
			}
			if list, err := s.discoveryPeers(); err != nil || len(list) != 1 || list[0].Role != "both" {
				t.Fatal("LAN missing member", err)
			}
			args := map[string]any{"deviceId": peer.DeviceID}
			blocked := pairRPC(t, b, "host-block-controller", args)
			if !blocked.OK || len(blocked.Controllers) != 1 || !blocked.Controllers[0].Denied {
				t.Fatal("veto missing", blocked.Code)
			}
			for _, store := range []*localPeerStore{s, openPeerStore(b.dir)} {
				if _, _, err = store.inbound(peer.DeviceID); err == nil {
					t.Fatal("veto not enforced")
				}
				if list, err := store.discoveryPeers(); err != nil || len(list) != 0 {
					t.Fatal("denied peer discovered", err)
				}
			}
			unblocked := pairRPC(t, b, "host-unblock-controller", args)
			if !unblocked.OK || len(unblocked.Controllers) != 1 || unblocked.Controllers[0].Denied || len(unblocked.Devices) != 1 {
				t.Fatal("restore missing", unblocked.Code)
			}
			if _, _, err = s.inbound(peer.DeviceID); err != nil {
				t.Fatal(err)
			}
			if unblocked.Devices[0].GroupAccess != (source == "group") {
				t.Fatal("incorrect outbound access source")
			}
		})
	}
}
