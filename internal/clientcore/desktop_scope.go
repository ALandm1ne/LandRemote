package clientcore

import (
	"landremote/internal/media"
	"landremote/internal/rendezvous"
)

const DesktopScopeOrdinaryOnly = "ordinary_only"
const desktopScopeEcho = "desktop_scope_ordinary_only"

// OrdinaryDesktop requires all four signed legs. Absence is read-only.
func OrdinaryDesktop(hello rendezvous.VideoHello, ready rendezvous.VideoReady, offer, answer rendezvous.SDPPayload) bool {
	return hello.DesktopScope == DesktopScopeOrdinaryOnly && ready.DesktopScope == DesktopScopeOrdinaryOnly &&
		offer.Caps[desktopScopeEcho] && answer.Caps[desktopScopeEcho]
}

// MobilePermissions computes eligibility only. It never sends or enables
// control. A caller still needs a current owner, view, target and consent.
type MobilePermissions struct{ Input, Text bool }

func EligibleMobile(hello rendezvous.VideoHello, ready rendezvous.VideoReady, offer, answer rendezvous.SDPPayload, render media.PresentAttestationCaps) MobilePermissions {
	echo := func(k string) bool { return offer.Caps[k] && answer.Caps[k] }
	control := hello.Video && !hello.ReadOnly && ready.ControlMode == "desktop" &&
		offer.ControlMode == ready.ControlMode && answer.ControlMode == ready.ControlMode &&
		OrdinaryDesktop(hello, ready, offer, answer) && render.ReliableRenderReceipt && render.SupportsReorderID &&
		hello.MobileForegroundV1 && ready.MobileForegroundV1 && echo("mobile_foreground_v1")
	return MobilePermissions{Input: control, Text: control && hello.TextInputV1 && hello.TextTargetV1 &&
		ready.TextInputV1 && ready.TextTargetV1 && echo("text_input_v1") && echo("text_target_v1")}
}
