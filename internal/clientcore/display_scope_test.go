package clientcore

import (
	"errors"
	"testing"

	"landremote/internal/media"
	"landremote/internal/rendezvous"
)

func TestMobileDisplayAgreement(t *testing.T) {
	h := controlHello()
	f := rendezvous.BaselineH264VideoFormat()
	h.VideoV2 = &rendezvous.VideoHelloV2{PreferredCodec: f.Codec, Formats: []rendezvous.VideoFormat{f}}
	r := rendezvous.VideoReady{DesktopScope: DesktopScopeOrdinaryOnly, MobileForegroundV1: true}
	r.ControlMode, r.FrameGeometryV1, r.SourceLeaseV1 = "desktop", true, true
	r.VideoV2 = &rendezvous.VideoReadyV2{SelectionID: "mobile", Format: f, Digest: f.Digest()}
	render := media.PresentAttestationCaps{ReliableRenderReceipt: true, SupportsReorderID: true}
	leg := func(display bool) rendezvous.SDPPayload {
		const sdp = "m=video 9 UDP/TLS/RTP/SAVPF 96\r\na=rtpmap:96 H264/90000\r\nm=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\na=sctp-port:5000\r\n"
		scope := rendezvous.MobileScope{OrdinaryOnly: true, Display: display}
		return rendezvous.SDPPayload{ControlMode: "desktop", VideoV2: (*rendezvous.VideoSDPV2)(r.VideoV2), Caps: scope.Caps(), SDP: sdp}
	}
	// The host can decline display in Ready or Answer. The controller
	// must offer the exact Ready scope, even when the Answer downgrades.
	for mask := range 16 {
		h.Display, r.Display = mask&1 != 0, mask&2 != 0
		o, a := leg(mask&4 != 0), leg(mask&8 != 0)
		scope, err := controlReady(h, r)
		if err == nil {
			err = controlAgreement(h, r, o, a, scope)
		}
		offered, answered := o.Caps[rendezvous.CapDisplay], a.Caps[rendezvous.CapDisplay]
		allowed := (!r.Display || h.Display) && offered == r.Display && (!answered || offered)
		if (err == nil) != allowed {
			t.Errorf("mask %04b, scope %+v, err %v", mask, scope, err)
		}
		got := EligibleMobile(h, r, o, a, render)
		if got.Input != allowed || got.Display != (mask == 15) {
			t.Errorf("mask %04b: %+v", mask, got)
		}
	}
	h.Display, r.Display = true, true
	scope, err := controlReady(h, r)
	checkControl(t, err)
	o, a := leg(true), leg(true)
	a.Caps[rendezvous.CapDisplay] = false
	checkControl(t, controlAgreement(h, r, o, a, scope))
	if got := EligibleMobile(h, r, o, a, render); !got.Input || got.Display {
		t.Fatalf("explicit downgrade: %+v", got)
	}
	for _, mutate := range []func(*rendezvous.VideoReady){
		func(r *rendezvous.VideoReady) { r.Clipboard = true },
		func(r *rendezvous.VideoReady) { r.ClipboardLazyFiles = true },
		func(r *rendezvous.VideoReady) { r.ClipboardVersion = 2 },
		func(r *rendezvous.VideoReady) { r.FileTransfer = true },
		func(r *rendezvous.VideoReady) { r.FileTransferVersion = 2 },
	} {
		bad := r
		mutate(&bad)
		if _, err := controlReady(h, bad); !errors.Is(err, rendezvous.ErrMobileScope) {
			t.Errorf("accepted sharing %+v", bad)
		}
	}
	for _, key := range []string{"clipboard", "clipboard_v2", "clipboard_lazy_files", "file_transfer", "file_transfer_v2"} {
		bad := leg(true)
		bad.Caps[key] = true
		for _, pair := range [][2]rendezvous.SDPPayload{{bad, leg(true)}, {leg(true), bad}} {
			if _, err := rendezvous.IntersectMobileScope(h, r, pair[0], pair[1]); !errors.Is(err, rendezvous.ErrMobileScope) {
				t.Errorf("accepted %s", key)
			}
		}
	}
}

func TestMobileDisplayRequiresDesktopControl(t *testing.T) {
	if _, err := NewRuntime(Ports{}).Start(t.Context(), Request{Display: true}); !errors.Is(err, ErrReadOnly) {
		t.Fatal(err)
	}
	if rendezvous.HasMobileCaps(map[string]bool{rendezvous.CapDisplay: true}) {
		t.Fatal("legacy desktop display misidentified as mobile")
	}
	for _, raw := range []string{`{"display":true}`, `{"caps":{"Display":true}}`, `{"caps":{"display":null}}`, `{"caps":{"display":false,"display":true}}`} {
		if err := rendezvous.DecodeVideoLeg([]byte(raw), new(rendezvous.SDPPayload)); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}

func TestMobileDisplayPortraitReady(t *testing.T) {
	h := controlHello()
	f := rendezvous.BaselineH264VideoFormat()
	h.VideoV2 = &rendezvous.VideoHelloV2{PreferredCodec: f.Codec, Formats: []rendezvous.VideoFormat{f}}
	r := rendezvous.VideoReady{DesktopScope: DesktopScopeOrdinaryOnly, MobileForegroundV1: true}
	r.ControlMode, r.FrameGeometryV1, r.SourceLeaseV1 = "desktop", true, true
	f.MaxWidth, f.MaxHeight = 1260, 2800
	r.VideoV2 = &rendezvous.VideoReadyV2{SelectionID: "portrait", Format: f, Digest: f.Digest()}
	if _, err := controlReady(h, r); err == nil || withinOffer(f, h.VideoV2.Formats[0], false) {
		t.Fatal("legacy session accepted rotated offer")
	}
	h.Display, r.Display = true, true
	if scope, err := controlReady(h, r); err != nil || !scope.Display || !withinOffer(f, h.VideoV2.Formats[0], true) {
		t.Fatal("portrait", scope, err)
	}
	h.VideoV2.Formats[0].MaxHeight = 1440
	if _, err := controlReady(h, r); err == nil || withinOffer(f, h.VideoV2.Formats[0], true) {
		t.Fatal("rotated a narrower decoder limit")
	}
}
