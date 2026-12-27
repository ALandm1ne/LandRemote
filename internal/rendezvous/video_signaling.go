package rendezvous

// These on-wire payloads extend the original envelopes. Embedding keeps
// legacy field names and byte order unchanged when the new flag is absent.
type VideoHello struct {
	VideoHelloPayload
	ClipboardLazyFiles bool       `json:"clipboard_lazy_files,omitempty"`
	AppVersion         AppVersion `json:"app_version,omitempty"`
	DesktopScope       string     `json:"desktop_scope,omitempty"`
	MobileForegroundV1 bool       `json:"mobile_foreground_v1,omitempty"`
	TextInputV1        bool       `json:"text_input_v1,omitempty"`
	TextTargetV1       bool       `json:"text_target_v1,omitempty"`
}

// SameBaselineSessionScope compares the negotiated permissions and channels.
// The replacement video selection is validated separately by the caller.
func (r VideoReady) SameBaselineSessionScope(other VideoReady) bool {
	r.VideoV2, other.VideoV2 = nil, nil
	r.AppVersion, other.AppVersion = "", ""
	return r == other
}

type VideoReady struct {
	VideoReadyPayload
	ClipboardLazyFiles bool       `json:"clipboard_lazy_files,omitempty"`
	AppVersion         AppVersion `json:"app_version,omitempty"`
	DesktopScope       string     `json:"desktop_scope,omitempty"`
	MobileForegroundV1 bool       `json:"mobile_foreground_v1,omitempty"`
	TextInputV1        bool       `json:"text_input_v1,omitempty"`
	TextTargetV1       bool       `json:"text_target_v1,omitempty"`
}
