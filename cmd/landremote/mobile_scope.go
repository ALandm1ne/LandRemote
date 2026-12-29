package main

import (
	"landremote/internal/rendezvous"
)

func mobileReady(h rendezvous.VideoHello, r *rendezvous.VideoReady, textEnabled bool) error {
	if !h.HasMobileFields() {
		return nil
	}
	r.DesktopScope = h.DesktopScope
	r.MobileForegroundV1 = h.MobileForegroundV1
	r.FrameGeometryV1 = h.FrameGeometryV1
	r.SourceLeaseV1 = h.SourceLeaseV1
	r.TextInputV1 = textEnabled && h.TextInputV1 && h.TextTargetV1
	r.TextTargetV1 = r.TextInputV1
	_, err := rendezvous.MobileReadyScope(h, *r)
	return err
}

func mobileAnswer(h rendezvous.VideoHello, r rendezvous.VideoReady, offer rendezvous.SDPPayload) (rendezvous.MobileScope, error) {
	// First narrow to what the offer actually echoed. Sign exactly that set.
	s, err := rendezvous.IntersectMobileScope(h, r, offer, offer)
	if err != nil {
		return s, err
	}
	answer := rendezvous.SDPPayload{ControlMode: r.ControlMode, VideoV2: (*rendezvous.VideoSDPV2)(r.VideoV2), Caps: s.Caps()}
	return rendezvous.IntersectMobileScope(h, r, offer, answer)
}

func sameMobileHello(h, p rendezvous.VideoHello) bool {
	return h.DesktopScope == p.DesktopScope && h.MobileForegroundV1 == p.MobileForegroundV1 && h.FrameGeometryV1 == p.FrameGeometryV1 && h.SourceLeaseV1 == p.SourceLeaseV1 && h.TextInputV1 == p.TextInputV1 && h.TextTargetV1 == p.TextTargetV1
}
