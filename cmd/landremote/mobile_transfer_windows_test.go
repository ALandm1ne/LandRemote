package main

import (
	"testing"

	"landremote/internal/rendezvous"
)

func TestMobileTransferHostFeatures(t *testing.T) {
	b := &sharingBackend{}
	h := mobileHello()
	if got := b.hostFeatures(h, "desktop"); got != (peerFeatures{}) {
		t.Fatalf("legacy mobile requested sharing: %+v", got)
	}
	h.FileTransfer = true
	for _, version := range []int{0, 1, 3} {
		h.FileTransferVersion = version
		if b.hostFeatures(h, "desktop").Files {
			t.Fatalf("accepted transfer version %d", version)
		}
	}
	h.FileTransferVersion = fileTransferVersionV2
	h.Clipboard, h.ClipboardLazyFiles, h.ClipboardVersion = true, true, 2
	if got := b.hostFeatures(h, "desktop"); got != (peerFeatures{Files: true}) {
		t.Fatalf("mobile sharing includes clipboard or lacks files: %+v", got)
	}
	if b.hostFeatures(h, "sim").Files || b.hostFeatures(h, "").Files ||
		(*sharingBackend)(nil).hostFeatures(h, "desktop").Files ||
		(&sharingBackend{legacy: true}).hostFeatures(h, "desktop").Files {
		t.Fatal("mobile transfer enabled without desktop control and a v2 backend")
	}
	h.ReadOnly = true
	if b.hostFeatures(h, "desktop").Files {
		t.Fatal("read-only transfer")
	}
	desktop := rendezvous.VideoHello{VideoHelloPayload: rendezvous.VideoHelloPayload{Video: true, FileTransfer: true, Clipboard: true}}
	if got := b.hostFeatures(desktop, "sim"); got != (peerFeatures{Clipboard: true, Files: true}) {
		t.Fatalf("desktop features changed: %+v", got)
	}
}

func TestMobileTransferHostEpoch(t *testing.T) {
	dir := t.TempDir()
	peer, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	cfg := PairedVideoHostConfig{Store: openPeerStore(dir), Sharing: &sharingBackend{}}
	ready := rendezvous.VideoReady{VideoReadyPayload: rendezvous.VideoReadyPayload{ControlMode: "desktop", FileTransfer: true, FileTransferVersion: 2}}
	scope := rendezvous.MobileScope{OrdinaryOnly: true, FileTransfer: true}
	start := func(caps map[string]bool) *sharingEpoch {
		return cfg.hostSharingEpoch(t.Context(), peer.DeviceID, scope, ready, caps, func() uint64 { return 1 })
	}
	s := start(scope.Caps())
	if s == nil || !s.files || !s.filesV2 || s.controller || s.clipboard || s.v2 || s.lazyFiles {
		t.Fatal("expected only a v2 file manager for the mobile host")
	}
	s.close()
	v1 := scope.Caps()
	delete(v1, rendezvous.CapFileTransferV2)
	if start(v1) != nil {
		t.Fatal("mobile fell back to legacy transfers")
	}
	if err := preferencesFor(dir, peer.DeviceID).set(true, false); err != nil {
		t.Fatal(err)
	}
	if start(scope.Caps()) != nil {
		t.Fatal("disabled transfer preference retained a sharing epoch")
	}
}

func TestMobileTransferSharingRevision(t *testing.T) {
	for _, loss := range []string{"route", "foreground", "source", "policy", "desktop", "disconnect"} {
		t.Run(loss, func(t *testing.T) {
			x := newMobileHarness(t, nil)
			if x.h.sharingRevision(nil) != 0 {
				t.Fatal("file grant without opt-in")
			}
			x.h.scope.FileTransfer = true
			if got := x.h.sharingRevision(nil); got == 0 || got != x.h.access.evidence.Revision {
				t.Fatalf("invalid revision %d for verified mobile control", got)
			}
			switch loss {
			case "route":
				x.m.route = func() bool { return false }
			case "foreground":
				x.m.revoke()
			case "source":
				x.m.source.revoke()
			case "policy":
				x.h.deny()
			case "desktop":
				x.desktop = hostLoginScreen
			case "disconnect":
				x.h.endEpoch(x.ih)
			}
			if got := x.h.sharingRevision(nil); got != 0 {
				t.Fatalf("retained sharing revision %d after %s loss", got, loss)
			}
		})
	}
}
