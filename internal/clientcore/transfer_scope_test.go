package clientcore

import (
	"errors"
	"testing"

	"landremote/internal/media"
	"landremote/internal/rendezvous"
)

func TestMobileTransferAgreement(t *testing.T) {
	h := controlHello()
	f := rendezvous.BaselineH264VideoFormat()
	h.VideoV2 = &rendezvous.VideoHelloV2{PreferredCodec: f.Codec, Formats: []rendezvous.VideoFormat{f}}
	r := rendezvous.VideoReady{DesktopScope: DesktopScopeOrdinaryOnly, MobileForegroundV1: true}
	r.ControlMode, r.FrameGeometryV1, r.SourceLeaseV1 = "desktop", true, true
	r.VideoV2 = &rendezvous.VideoReadyV2{SelectionID: "mobile", Format: f, Digest: f.Digest()}
	render := media.PresentAttestationCaps{ReliableRenderReceipt: true, SupportsReorderID: true}
	leg := func(transfer bool) rendezvous.SDPPayload {
		const sdp = "m=video 9 UDP/TLS/RTP/SAVPF 96\r\na=rtpmap:96 H264/90000\r\nm=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\na=sctp-port:5000\r\n"
		caps := rendezvous.MobileScope{OrdinaryOnly: true}.Caps()
		if transfer {
			caps["file_transfer"], caps["file_transfer_v2"] = true, true
		}
		return rendezvous.SDPPayload{ControlMode: "desktop", VideoV2: (*rendezvous.VideoSDPV2)(r.VideoV2), Caps: caps, SDP: sdp}
	}
	// A controller must echo the exact Ready. The host may decline in
	// Ready or Answer, and no other leg may reinstate the permission.
	for mask := range 16 {
		hello, ready := h, r
		if mask&1 != 0 {
			hello.FileTransfer, hello.FileTransferVersion = true, 2
		}
		if mask&2 != 0 {
			ready.FileTransfer, ready.FileTransferVersion = true, 2
		}
		offer, answer := leg(mask&4 != 0), leg(mask&8 != 0)
		got := EligibleMobile(hello, ready, offer, answer, render)
		if got.Input != (mask == 0 || mask == 1 || mask == 7 || mask == 15) || got.FileTransfer != (mask == 15) {
			t.Errorf("mask %04b: %+v", mask, got)
		}
	}

	h.FileTransfer, h.FileTransferVersion = true, 2
	r.FileTransfer, r.FileTransferVersion = true, 2
	scope, err := controlReady(h, r)
	checkControl(t, err)
	answer := leg(true)
	answer.Caps["file_transfer"], answer.Caps["file_transfer_v2"] = false, false
	checkControl(t, controlAgreement(h, r, leg(true), answer, scope))
	if got := EligibleMobile(h, r, leg(true), answer, render); !got.Input || got.FileTransfer {
		t.Fatalf("explicit downgrade: %+v", got)
	}

	for _, key := range []string{"file_transfer", "file_transfer_v2", "clipboard", "clipboard_v2", "clipboard_lazy_files", "clipboard_version"} {
		bad := leg(true)
		bad.Caps[key] = !bad.Caps[key]
		for _, pair := range [][2]rendezvous.SDPPayload{{bad, leg(true)}, {leg(true), bad}} {
			if _, err := rendezvous.IntersectMobileScope(h, r, pair[0], pair[1]); !errors.Is(err, rendezvous.ErrMobileScope) {
				t.Errorf("accepted invalid %s on signed SDP", key)
			}
		}
	}

	for _, version := range []int{-1, 0, 1, 3} {
		hello, ready := h, r
		hello.FileTransferVersion, ready.FileTransferVersion = version, version
		if _, err := controlReady(hello, r); err == nil {
			t.Errorf("accepted Hello version %d", version)
		}
		if _, err := controlReady(h, ready); err == nil {
			t.Errorf("accepted Ready version %d", version)
		}
	}
	for _, change := range []func(*rendezvous.VideoHello, *rendezvous.VideoReady){
		func(h *rendezvous.VideoHello, _ *rendezvous.VideoReady) { h.Clipboard = true },
		func(h *rendezvous.VideoHello, _ *rendezvous.VideoReady) { h.ClipboardVersion = 2 },
		func(h *rendezvous.VideoHello, _ *rendezvous.VideoReady) { h.ClipboardLazyFiles = true },
		func(h *rendezvous.VideoHello, _ *rendezvous.VideoReady) { h.FileTransfer = false },
		func(_ *rendezvous.VideoHello, r *rendezvous.VideoReady) { r.Clipboard = true },
		func(_ *rendezvous.VideoHello, r *rendezvous.VideoReady) { r.ClipboardVersion = 2 },
		func(_ *rendezvous.VideoHello, r *rendezvous.VideoReady) { r.ClipboardLazyFiles = true },
		func(_ *rendezvous.VideoHello, r *rendezvous.VideoReady) { r.FileTransfer = false },
	} {
		hello, ready := h, r
		change(&hello, &ready)
		if _, err := controlReady(hello, ready); !errors.Is(err, rendezvous.ErrMobileScope) {
			t.Errorf("accepted invalid transfer agreement: %+v %+v", hello, ready)
		}
	}
}

func TestMobileTransferRequiresDesktopControl(t *testing.T) {
	if _, err := NewRuntime(Ports{}).Start(t.Context(), Request{FileTransfer: true}); !errors.Is(err, ErrReadOnly) {
		t.Fatal(err)
	}
}
