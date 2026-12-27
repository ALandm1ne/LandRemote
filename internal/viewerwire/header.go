// Package viewerwire frames records at the boundary between Go and a viewer.
package viewerwire

import (
	"encoding/binary"
	"errors"
	"io"
)

const HeaderSize = 8

type Kind uint16

const (
	KindHello Kind = iota + 1
	KindPresent
	KindKey
	KindPointer
	KindClearInput
	KindSendSAS
	KindSetAudioMute
	KindDisplayApply
	KindDisplayRestore
	KindFileDrop
	KindKeyframeRequest
	KindCloseSession
	KindSetMediaPrefs
	KindSetAudioVolume
	KindSetHudPrefs
	KindVideoAU
	KindCursor
	KindSessionState
	KindDisplayState
	KindTelemetry
	KindControlCommand
	KindMediaState
	KindSuperScreenSet
	KindMonitorMetrics
	KindSetClipboardSync
	KindClipboardState
	KindSetAudioOutput
	KindAudioOutputState
	KindListAudioOutputs
	KindVideoConfig
	KindVideoAU2
	KindConfigAck
	KindPresent2
	KindPathStats
	KindSurfaceVisibility
	KindDecoderRuntimeEvent
	KindPresent3
	KindSourcePresentationState
	KindDecodeLoad
	KindHostUpdateCommand
	KindHostUpdateState
)

const (
	KindExtendedVideoConfig Kind = 44
	KindColorState          Kind = 45
	KindSetHDRPreference    Kind = 46
	KindViewportState       Kind = 50
	KindSetViewportPrefs    Kind = 51
	KindRenderDemand        Kind = 52
	KindFrameGeometry       Kind = 53
	KindRenderStatus        Kind = 54
	KindScalePolicy         Kind = 55
	KindMappedPointer       Kind = 56
	KindMappedFileDrop      Kind = 57
	KindDisplayTransition   Kind = 58
	KindInputEvent2         Kind = 60
	// 61..63 are reserved in both directions.
)

type Direction uint8

const (
	ViewerToCore Direction = iota + 1
	CoreToViewer
)

// Capabilities is the negotiated intersection. Version zero accepts only
// the opening Hello. Extension bits cannot register new wire types.
type Capabilities struct {
	Version                                               uint16
	MaxAU                                                 uint32
	MediaControls, AudioOutputControls, ClipboardControls bool
	Extensions                                            map[Kind]bool
}

type Header struct {
	PayloadLen uint32
	Kind       Kind
}

// ReadHeader consumes exactly the header, validating it before the caller
// allocates or reads a payload. The two reserved bytes must both be zero.
func ReadHeader(r io.Reader, dir Direction, caps Capabilities) (Header, error) {
	var b [HeaderSize]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return Header{}, err
	}
	h := Header{
		PayloadLen: binary.LittleEndian.Uint32(b[:]),
		Kind:       Kind(binary.LittleEndian.Uint16(b[4:])),
	}
	if binary.LittleEndian.Uint16(b[6:]) != 0 || !h.allowed(dir, caps) {
		return Header{}, errors.New("viewerwire: invalid or unnegotiated frame header")
	}
	return h, nil
}
