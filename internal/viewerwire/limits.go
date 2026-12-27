package viewerwire

import "landremote/internal/media"

const (
	MaxJSON   = 65536
	MaxCursor = 131072
)

// allowed keeps the full uint16 kind throughout. Unknown gaps, including
// extension IDs supplied by an untrusted peer, have no fallback rule.
func (h Header) allowed(dir Direction, c Capabilities) bool {
	k, n := h.Kind, h.PayloadLen
	if k == KindHello {
		return c.Version == 0 && dir == ViewerToCore && n >= 2 && n <= MaxJSON
	}
	if c.Version != 1 && c.Version != 2 {
		return false
	}
	switch {
	case k == KindPresent || k == KindVideoAU:
		if c.Version != 1 {
			return false
		}
	case k >= KindVideoConfig:
		if c.Version != 2 || k > KindPathStats && !c.Extensions[k] {
			return false
		}
	case k == KindSetClipboardSync || k == KindClipboardState:
		if !c.ClipboardControls {
			return false
		}
	case k >= KindSetAudioOutput && k <= KindListAudioOutputs:
		if !c.AudioOutputControls {
			return false
		}
	case k >= KindSetMediaPrefs && k <= KindSetHudPrefs || k == KindMediaState:
		if !c.MediaControls {
			return false
		}
	}

	switch k {
	case KindVideoAU, KindVideoAU2:
		prefix := uint32(32)
		if k == KindVideoAU2 {
			prefix = AU2HeaderSize
		}
		limit := uint32(media.MaxAU)
		if c.MaxAU != 0 {
			limit = min(limit, c.MaxAU)
		}
		return dir == CoreToViewer && n > prefix && n <= prefix+limit
	case KindCursor:
		return dir == CoreToViewer && n >= 2 && n <= MaxCursor
	}
	if n < 2 || n == 2 && k >= KindVideoConfig {
		return false
	}
	switch k {
	case KindPresent, KindKey, KindPointer, KindClearInput, KindSendSAS, KindSetAudioMute,
		KindDisplayApply, KindDisplayRestore, KindFileDrop, KindKeyframeRequest, KindCloseSession,
		KindSetMediaPrefs, KindSetAudioVolume, KindSetHudPrefs, KindSuperScreenSet,
		KindMonitorMetrics, KindSetClipboardSync, KindSetAudioOutput, KindListAudioOutputs,
		KindConfigAck, KindPresent2, KindMappedFileDrop:
		return dir == ViewerToCore && n <= MaxJSON
	case KindSessionState, KindDisplayState, KindTelemetry, KindControlCommand, KindMediaState,
		KindClipboardState, KindAudioOutputState, KindVideoConfig, KindPathStats, KindExtendedVideoConfig:
		return dir == CoreToViewer && n <= MaxJSON
	case KindSurfaceVisibility, KindPresent3, KindDecodeLoad, KindSetHDRPreference, KindInputEvent2:
		return dir == ViewerToCore && n <= 1024
	case KindDecoderRuntimeEvent:
		return dir == ViewerToCore && n <= 2048
	case KindHostUpdateCommand, KindSetViewportPrefs:
		return dir == ViewerToCore && n <= 4096
	case KindRenderDemand, KindMappedPointer:
		return dir == ViewerToCore && n <= 512
	case KindColorState, KindFrameGeometry, KindRenderStatus, KindScalePolicy:
		return dir == CoreToViewer && n <= 1024
	case KindSourcePresentationState, KindDisplayTransition:
		return dir == CoreToViewer && n <= 2048
	case KindHostUpdateState, KindViewportState:
		return dir == CoreToViewer && n <= 8192
	}
	return false
}
