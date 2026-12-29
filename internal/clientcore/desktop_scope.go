package clientcore

import (
	"maps"

	"landremote/internal/media"
	"landremote/internal/rendezvous"
)

const DesktopScopeOrdinaryOnly = rendezvous.DesktopScopeOrdinaryOnly

func controlHello() rendezvous.VideoHello {
	return rendezvous.VideoHello{
		VideoHelloPayload: rendezvous.VideoHelloPayload{Video: true, FrameGeometryV1: true, SourceLeaseV1: true},
		DesktopScope:      DesktopScopeOrdinaryOnly, MobileForegroundV1: true, TextInputV1: true, TextTargetV1: true}
}

func controlReady(h rendezvous.VideoHello, r rendezvous.VideoReady) (rendezvous.MobileScope, error) {
	scope, err := rendezvous.MobileReadyScope(h, r)
	if err != nil || !scope.OrdinaryOnly || r.TextInputV1 != r.TextTargetV1 || r.Audio && !h.Audio {
		return rendezvous.MobileScope{}, rendezvous.ErrMobileScope
	}
	return scope, nil
}

func controlAgreement(h rendezvous.VideoHello, r rendezvous.VideoReady, o, a rendezvous.SDPPayload, want rendezvous.MobileScope) error {
	scope, err := rendezvous.IntersectMobileScope(h, r, o, a)
	if err != nil || !scope.OrdinaryOnly || scope.Text != want.Text || scope.Audio && !want.Audio ||
		scope.Display && !want.Display || scope.FileTransfer && !want.FileTransfer || !maps.Equal(o.Caps, want.Caps()) {
		return rendezvous.ErrMobileScope
	}
	// The host can omit or explicitly decline optional channels. Transfer
	// flags must agree with each other on both SDP legs (checked above).
	accepted := scope.Caps()
	if _, present := a.Caps[rendezvous.CapDisplay]; present && want.Display {
		accepted[rendezvous.CapDisplay] = scope.Display
	}
	if want.FileTransfer {
		for _, key := range []string{rendezvous.CapFileTransfer, rendezvous.CapFileTransferV2} {
			if _, present := a.Caps[key]; present {
				accepted[key] = scope.FileTransfer
			}
		}
	}
	if !maps.Equal(a.Caps, accepted) {
		return rendezvous.ErrMobileScope
	}
	return ValidateSessionSDP(a.SDP, true, want.Audio)
}

func matchingInputPath(p InputPeer, video, proof rendezvous.PathPayload) bool {
	return p != nil && p.InputBound() && video == proof
}

const desktopScopeEcho = rendezvous.CapOrdinaryDesktop

// OrdinaryDesktop requires all four signed legs. Absence is read-only.
func OrdinaryDesktop(hello rendezvous.VideoHello, ready rendezvous.VideoReady, offer, answer rendezvous.SDPPayload) bool {
	return hello.DesktopScope == DesktopScopeOrdinaryOnly && ready.DesktopScope == DesktopScopeOrdinaryOnly &&
		offer.Caps[desktopScopeEcho] && answer.Caps[desktopScopeEcho]
}

// MobilePermissions computes eligibility only. It never sends or enables
// control. A caller still needs a current owner, view, target and consent.
type MobilePermissions struct{ Input, Text, Display, FileTransfer bool }

func EligibleMobile(hello rendezvous.VideoHello, ready rendezvous.VideoReady, offer, answer rendezvous.SDPPayload, render media.PresentAttestationCaps) MobilePermissions {
	// The original eligibility query predates video_v2. For negotiated
	// sessions require the entire B1 agreement, including the paired text bits.
	if hello.VideoV2 != nil || ready.VideoV2 != nil || offer.VideoV2 != nil || answer.VideoV2 != nil {
		scope, err := controlReady(hello, ready)
		if err != nil || !render.ReliableRenderReceipt || !render.SupportsReorderID || controlAgreement(hello, ready, offer, answer, scope) != nil {
			return MobilePermissions{}
		}
		return MobilePermissions{Input: true, Text: scope.Text, Display: scope.Display && answer.Caps[rendezvous.CapDisplay],
			FileTransfer: scope.FileTransfer && answer.Caps[rendezvous.CapFileTransferV2]}
	}
	echo := func(k string) bool { return offer.Caps[k] && answer.Caps[k] }
	control := hello.Video && !hello.ReadOnly && ready.ControlMode == "desktop" &&
		offer.ControlMode == ready.ControlMode && answer.ControlMode == ready.ControlMode &&
		OrdinaryDesktop(hello, ready, offer, answer) && render.ReliableRenderReceipt && render.SupportsReorderID &&
		hello.MobileForegroundV1 && ready.MobileForegroundV1 && echo("mobile_foreground_v1")
	return MobilePermissions{Input: control, Text: control && hello.TextInputV1 && hello.TextTargetV1 &&
		ready.TextInputV1 && ready.TextTargetV1 && echo("text_input_v1") && echo("text_target_v1")}
}
