package main

import "landremote/internal/winmedia"

// Wire allocation only. A new message also needs an implementation and
// explicit capability negotiation on this pipe, never an app version check.
const (
	qtSurfaceVisibility       qtFrameType = 35
	qtDecoderRuntimeEvent     qtFrameType = 36
	qtPresent3                qtFrameType = 37
	qtSourcePresentationState qtFrameType = 38
	qtDecodeLoadV1            qtFrameType = 39
	qtHostUpdateCommand       qtFrameType = 40
	qtHostUpdateState         qtFrameType = 41
	qtExtendedVideoConfig     qtFrameType = 44
	qtColorState              qtFrameType = 45
	qtSetHDRPreference        qtFrameType = 46
	qtViewportState           qtFrameType = 50
	qtSetViewportPrefs        qtFrameType = 51
	qtRenderDemand            qtFrameType = 52
	qtFrameGeometry           qtFrameType = 53
	qtRenderStatus            qtFrameType = 54
	qtScalePolicy             qtFrameType = 55
	qtMappedPointer           qtFrameType = 56
	qtMappedFileDrop          qtFrameType = 57
	qtDisplayTransition       qtFrameType = 58
	qtInputEvent2             qtFrameType = 60
)

// An unassigned entry is forbidden in both directions. Keep the read-only
// Qt mirror in desktop/qt/viewer_pipe_registry.h in lockstep.
var viewerPipeRules = [64]struct {
	limit  int
	fromQt bool
}{
	qtHello:                   {64 << 10, true},
	qtPresent:                 {64 << 10, true},
	qtKey:                     {64 << 10, true},
	qtPointer:                 {64 << 10, true},
	qtClearInput:              {64 << 10, true},
	qtSendSAS:                 {64 << 10, true},
	qtSetAudioMute:            {64 << 10, true},
	qtDisplayApply:            {64 << 10, true},
	qtDisplayRestore:          {64 << 10, true},
	qtFileDrop:                {64 << 10, true},
	qtKeyframeRequest:         {64 << 10, true},
	qtCloseSession:            {64 << 10, true},
	qtMsgSetMediaPrefs:        {64 << 10, true},
	qtMsgSetAudioVolume:       {64 << 10, true},
	qtMsgSetHudPrefs:          {64 << 10, true},
	qtVideoAU:                 {winmedia.MaxAU + qtVideoPrefix, false},
	qtCursor:                  {128 << 10, false},
	qtSessionState:            {64 << 10, false},
	qtDisplayState:            {64 << 10, false},
	qtTelemetry:               {64 << 10, false},
	qtControlCommand:          {64 << 10, false},
	qtMsgMediaState:           {64 << 10, false},
	qtSuperScreenSet:          {64 << 10, true},
	qtMonitorMetrics:          {64 << 10, true},
	qtSetClipboardSync:        {64 << 10, true},
	qtClipboardState:          {64 << 10, false},
	qtSetAudioOutput:          {64 << 10, true},
	qtAudioOutputState:        {64 << 10, false},
	qtListAudioOutputs:        {64 << 10, true},
	qtVideoConfig:             {64 << 10, false},
	qtVideoAU2:                {winmedia.MaxAU + qtVideoPrefix2, false},
	qtConfigAck:               {64 << 10, true},
	qtPresent2:                {64 << 10, true},
	qtPathStats:               {64 << 10, false},
	qtSurfaceVisibility:       {1 << 10, true},
	qtDecoderRuntimeEvent:     {2 << 10, true},
	qtPresent3:                {1 << 10, true},
	qtSourcePresentationState: {2 << 10, false},
	qtDecodeLoadV1:            {1 << 10, true},
	qtHostUpdateCommand:       {4 << 10, true},
	qtHostUpdateState:         {8 << 10, false},
	qtExtendedVideoConfig:     {64 << 10, false},
	qtColorState:              {1 << 10, false},
	qtSetHDRPreference:        {1 << 10, true},
	qtViewportState:           {8 << 10, false},
	qtSetViewportPrefs:        {4 << 10, true},
	qtRenderDemand:            {512, true},
	qtFrameGeometry:           {1 << 10, false},
	qtRenderStatus:            {1 << 10, false},
	qtScalePolicy:             {1 << 10, false},
	qtMappedPointer:           {512, true},
	qtMappedFileDrop:          {64 << 10, true},
	qtDisplayTransition:       {2 << 10, false},
	qtInputEvent2:             {1 << 10, true},
}

func viewerPipeLimit(kind byte, fromQt bool) (int, bool) {
	if int(kind) >= len(viewerPipeRules) {
		return 0, false
	}
	rule := viewerPipeRules[kind]
	if rule.limit == 0 || rule.fromQt != fromQt {
		return 0, false
	}
	return rule.limit, true
}

func (k qtFrameType) sizeOK(n uint32) bool {
	// The wire uses u16. Never narrow the kind until it is in range.
	if int(k) >= len(viewerPipeRules) {
		return false
	}
	limit, ok := viewerPipeLimit(byte(k), viewerPipeRules[k].fromQt)
	if !ok || n > uint32(limit) {
		return false
	}
	switch k {
	case qtVideoAU:
		return n > qtVideoPrefix
	case qtVideoAU2:
		return n > qtVideoPrefix2
	default:
		return n >= 2 && (k < qtVideoConfig || n > 2)
	}
}

// Only implemented extensions are eligible. The production descriptor is
// empty until the paired process identity checks are available.
type viewerPipeCapabilities struct {
	Present3 bool `json:"present3,omitempty"`
}

func (offer viewerPipeCapabilities) intersect(version int, hello *viewerPipeCapabilities) viewerPipeCapabilities {
	if version != 2 || hello == nil {
		return viewerPipeCapabilities{}
	}
	return viewerPipeCapabilities{Present3: offer.Present3 && hello.Present3}
}

// Enforce direction, version and negotiated capabilities before allocating
// the payload on receive or starting a record on send. Hello is read separately.
func (p *qtViewerPipe) permits(k qtFrameType, fromQt bool) bool {
	if int(k) >= len(viewerPipeRules) {
		return false
	}
	if _, ok := viewerPipeLimit(byte(k), fromQt); !ok {
		return false
	}
	switch k {
	case qtHello:
		return false
	case qtPresent:
		return p.version == 1
	case qtVideoAU:
		return p.version != 2
	case qtSetClipboardSync, qtClipboardState:
		return p.clipboardControls
	case qtSetAudioOutput, qtListAudioOutputs, qtAudioOutputState:
		return p.audioOutputControls
	case qtVideoConfig, qtVideoAU2, qtConfigAck, qtPathStats:
		return p.version == 2
	case qtPresent2:
		return p.version == 2 && !p.capabilities.Present3
	case qtPresent3:
		return p.version == 2 && p.capabilities.Present3
	default:
		return k < qtVideoConfig
	}
}
