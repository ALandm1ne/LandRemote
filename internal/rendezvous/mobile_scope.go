package rendezvous

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strings"

	"landremote/internal/media"
)

const (
	DesktopScopeOrdinaryOnly = "ordinary_only"
	CapOrdinaryDesktop       = "desktop_scope_ordinary_only"
	CapMobileForeground      = "mobile_foreground_v1"
	CapFrameGeometry         = "frame_geometry_v1"
	CapSourceLease           = "source_lease_v1"
	CapTextInput             = "text_input_v1"
	CapTextTarget            = "text_target_v1"
	CapAudio                 = "audio"
	CapDisplay               = "display"
	CapFileTransfer          = "file_transfer"
	CapFileTransferV2        = "file_transfer_v2"
)

var ErrMobileScope = errors.New("invalid mobile control agreement")

type MobileScope struct{ OrdinaryOnly, Text, Audio, Display, FileTransfer bool }

func (h VideoHello) HasMobileFields() bool {
	return h.DesktopScope != "" || h.MobileForegroundV1 || h.FrameGeometryV1 || h.SourceLeaseV1 || h.TextInputV1 || h.TextTargetV1
}
func (r VideoReady) HasMobileFields() bool {
	return r.DesktopScope != "" || r.MobileForegroundV1 || r.FrameGeometryV1 || r.SourceLeaseV1 || r.TextInputV1 || r.TextTargetV1
}

var mobileKeys = [...]string{CapOrdinaryDesktop, CapMobileForeground, CapFrameGeometry, CapSourceLease, CapTextInput, CapTextTarget}

// Shared desktop capabilities require canonical spelling too, but alone
// must never classify a desktop peer as mobile.
var signedCaps = append(mobileKeys[:], CapDisplay, CapFileTransfer, CapFileTransferV2, CapHostUpdate,
	"clipboard", "clipboard_v2", "clipboard_lazy_files", "clipboard_version")

func HasMobileCaps(c map[string]bool) bool {
	for _, k := range mobileKeys {
		if _, ok := c[k]; ok {
			return true
		}
	}
	return false
}

func (s MobileScope) Caps() map[string]bool {
	if !s.OrdinaryOnly {
		return nil
	}
	c := map[string]bool{CapOrdinaryDesktop: true, CapMobileForeground: true, CapFrameGeometry: true, CapSourceLease: true}
	if s.Text {
		c[CapTextInput] = true
		c[CapTextTarget] = true
	}
	if s.Audio {
		c[CapAudio] = true
	}
	if s.Display {
		c[CapDisplay] = true
	}
	if s.FileTransfer {
		c[CapFileTransfer], c[CapFileTransferV2] = true, true
	}
	return c
}

// DecodeVideoLeg checks signed payloads before any legacy decoder can fold
// case, merge duplicate objects or interpret null as an omitted restriction.
func DecodeVideoLeg(raw []byte, dst any) error {
	var fields map[string]jsontext.Value
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return ErrMobileScope
	}
	_, sdp := dst.(*SDPPayload)
	for k, v := range fields {
		key := strings.ToLower(k)
		switch key {
		case "host_update", "resume_update_id":
			_, hello := dst.(*VideoHello)
			if sdp || k != key || v.Kind() == 'n' || key == "resume_update_id" && !hello {
				return ErrMobileScope
			}
		case "hostversion", "remoteupdateeligible", "remoteupdateversion", "remoteupdatesecuritycritical":
			_, ready := dst.(*VideoReady)
			if !ready || v.Kind() == 'n' || k != "hostVersion" && k != "remoteUpdateEligible" &&
				k != "remoteUpdateVersion" && k != "remoteUpdateSecurityCritical" {
				return ErrMobileScope
			}
		case "desktop_scope", CapMobileForeground, CapFrameGeometry, CapSourceLease, CapTextInput, CapTextTarget:
			if sdp || key != k || v.Kind() == 'n' {
				return ErrMobileScope
			}
			if key == "desktop_scope" {
				var scope string
				if json.Unmarshal(v, &scope) != nil || scope != DesktopScopeOrdinaryOnly {
					return ErrMobileScope
				}
			}
		case CapOrdinaryDesktop:
			return ErrMobileScope
		case "caps":
			var caps map[string]jsontext.Value
			if !sdp || k != key || json.Unmarshal(v, &caps) != nil || caps == nil {
				return ErrMobileScope
			}
			for name, flag := range caps {
				if flag.Kind() != 't' && flag.Kind() != 'f' || strings.EqualFold(name, "desktop_scope") {
					return ErrMobileScope
				}
				for _, want := range signedCaps {
					if strings.EqualFold(name, want) && name != want {
						return ErrMobileScope
					}
				}
			}
		case CapDisplay, CapFileTransfer, "file_transfer_version", "clipboard", "clipboard_version", "clipboard_lazy_files":
			if sdp || key != k || v.Kind() == 'n' {
				return ErrMobileScope
			}
		case "video", "video_v2", "control_mode", "read_only", "sdp", "audio":
			if key != k || v.Kind() == 'n' {
				return ErrMobileScope
			}
		}
	}
	switch d := dst.(type) {
	case *VideoHello:
		*d = VideoHello{}
	case *VideoReady:
		*d = VideoReady{}
	case *SDPPayload:
		*d = SDPPayload{}
	default:
		return ErrMobileScope
	}
	return json.Unmarshal(raw, dst)
}

// Mobile never falls back to the unversioned desktop transfer protocol.
func validMobileTransfer(enabled bool, version int) bool {
	return enabled && version == 2 || !enabled && version == 0
}

func MobileReadyScope(h VideoHello, r VideoReady) (MobileScope, error) {
	if !h.HasMobileFields() && !r.HasMobileFields() {
		return MobileScope{}, nil
	}
	if h.HostUpdate != 0 || h.ResumeUpdateID != "" || r.HostUpdate != 0 || r.RemoteUpdateEligible ||
		!h.Video || h.ReadOnly || h.DesktopScope != DesktopScopeOrdinaryOnly || r.DesktopScope != h.DesktopScope ||
		r.Display && !h.Display || h.Clipboard || h.ClipboardLazyFiles || h.ClipboardVersion != 0 ||
		r.Clipboard || r.ClipboardLazyFiles || r.ClipboardVersion != 0 || r.FileTransfer && !h.FileTransfer ||
		!validMobileTransfer(h.FileTransfer, h.FileTransferVersion) || !validMobileTransfer(r.FileTransfer, r.FileTransferVersion) ||
		!h.MobileForegroundV1 || !r.MobileForegroundV1 || !h.FrameGeometryV1 || !r.FrameGeometryV1 ||
		!h.SourceLeaseV1 || !r.SourceLeaseV1 || r.ControlMode != "desktop" || h.VideoV2 == nil || r.VideoV2 == nil ||
		!r.VideoV2.Format.FrameProof || VerifyVideoSDPAgreement(r.VideoV2, (*VideoSDPV2)(r.VideoV2)) != nil {
		return MobileScope{}, ErrMobileScope
	}
	f := r.VideoV2.Format
	for _, candidate := range h.VideoV2.Formats {
		within := func(n, limit uint32) bool { return limit == 0 || n > 0 && n <= limit }
		dimensionsFit := within(f.MaxWidth, candidate.MaxWidth) && within(f.MaxHeight, candidate.MaxHeight)
		if r.Display && !dimensionsFit {
			dimensionsFit = media.FitsVideoDimensions(f.MaxWidth, f.MaxHeight, candidate.MaxWidth, candidate.MaxHeight)
		}
		if !dimensionsFit || !within(f.MaxFPS, candidate.MaxFPS) || !within(f.MaxAU, candidate.MaxAU) {
			continue
		}
		candidate.MaxWidth, candidate.MaxHeight, candidate.MaxFPS, candidate.MaxAU = f.MaxWidth, f.MaxHeight, f.MaxFPS, f.MaxAU
		if candidate == f {
			return MobileScope{
				OrdinaryOnly: true,
				Text:         h.TextInputV1 && h.TextTargetV1 && r.TextInputV1 && r.TextTargetV1,
				Audio:        h.Audio && r.Audio,
				Display:      h.Display && r.Display,
				FileTransfer: h.FileTransfer && r.FileTransfer,
			}, nil
		}
	}
	return MobileScope{}, ErrMobileScope
}

func IntersectMobileScope(h VideoHello, r VideoReady, offer, answer SDPPayload) (MobileScope, error) {
	s, err := MobileReadyScope(h, r)
	if err != nil {
		return MobileScope{}, err
	}
	for _, p := range []SDPPayload{offer, answer} {
		if !s.OrdinaryOnly {
			if HasMobileCaps(p.Caps) {
				return MobileScope{}, ErrMobileScope
			}
			continue
		}
		if p.Caps[CapHostUpdate] || p.ControlMode != r.ControlMode || VerifyVideoSDPAgreement(r.VideoV2, p.VideoV2) != nil ||
			p.Caps[CapDisplay] && !s.Display || p.Caps["clipboard"] || p.Caps["clipboard_v2"] || p.Caps["clipboard_lazy_files"] ||
			p.Caps["clipboard_version"] || p.Caps[CapFileTransfer] != p.Caps[CapFileTransferV2] || p.Caps[CapFileTransfer] && !s.FileTransfer ||
			!p.Caps[CapOrdinaryDesktop] || !p.Caps[CapMobileForeground] || !p.Caps[CapFrameGeometry] || !p.Caps[CapSourceLease] {
			return MobileScope{}, ErrMobileScope
		}
		s.Text = s.Text && p.Caps[CapTextInput] && p.Caps[CapTextTarget]
		s.Audio = s.Audio && p.Caps[CapAudio]
		s.Display = s.Display && p.Caps[CapDisplay]
		s.FileTransfer = s.FileTransfer && p.Caps[CapFileTransfer]
	}
	return s, nil
}
