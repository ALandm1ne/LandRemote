package main

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"landremote/internal/rendezvous"
)

func TestPeerVersionAuthenticatedReady(t *testing.T) {
	host, _ := rendezvous.NewEphemeralIdentity()
	viewer, _ := rendezvous.NewEphemeralIdentity()
	_, store := pairStores(t, host, viewer)
	rec, _, err := store.CheckAllowed(host.DeviceID)
	if err != nil {
		t.Fatal(err)
	}
	sig := newTestSignal()
	guard := rendezvous.NewReplayGuard()
	cfg := PairedVideoControllerConfig{Identity: viewer, Client: sig, Store: store, Now: time.Now, OfferTimeout: time.Second}
	session := "version-session"
	hello := rendezvous.VideoHello{VideoHelloPayload: rendezvous.VideoHelloPayload{Video: true}, AppVersion: localAppVersion()}
	raw, _ := json.Marshal(hello)
	send := func(epoch uint64, version rendezvous.AppVersion, corrupt, replay bool) {
		e, err := rendezvous.SignEnvelope(host, viewer.DeviceID, rendezvous.KindReady, session, epoch, videoBaselineAttempt, rendezvous.VideoReady{AppVersion: version}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if corrupt {
			e.Payload = []byte(`{"app_version":"9.9.9"}`)
		}
		if replay {
			if guard.CheckNonce(host.DeviceID, session, e.Nonce, time.Now()) != nil {
				t.Fatal("fixture")
			}
		}
		sig.in <- rendezvous.RelayMessage{From: host.DeviceID, Envelope: e}
	}
	send(1, "9.0.0", false, false)
	send(2, "9.0.1", true, false)
	send(2, "9.0.2", false, true)
	send(2, "v0.1.0", false, false)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	ready, err := negotiateVideo(ctx, &cfg, rec, guard, nil, session, hello, 2)
	if err != nil || ready.AppVersion != "0.1.0" {
		t.Fatal(ready, err)
	}
	if got := (<-sig.out).Envelope; !bytes.Equal(got.Payload, raw) || got.Attempt != videoBaselineAttempt {
		t.Fatal("retry changed Hello")
	}
}

func TestPeerVersionTeardown(t *testing.T) {
	noop := func() {}
	link := p0Link{peerVersion: "0.2.0", closePeer: noop, cancel: noop}
	link.TearDown("unpaired")
	ep := activeVideoHostEpoch{peerVersion: "0.2.0", closePeer: noop, cancel: noop}
	ep.TearDown("closed")
	if link.peerVersion != "" || ep.peerVersion != "" {
		t.Fatal("peer version survived teardown")
	}
}
