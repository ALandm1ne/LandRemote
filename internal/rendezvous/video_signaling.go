package rendezvous

// These on-wire payloads extend the original envelopes. Embedding keeps
// legacy field names and byte order unchanged when the new flag is absent.
type VideoHello struct {
	VideoHelloPayload
	ClipboardLazyFiles bool       `json:"clipboard_lazy_files,omitempty"`
	AppVersion         AppVersion `json:"app_version,omitempty"`
}

// SameBaselineSessionScope compares the negotiated permissions and channels.
// The replacement video selection is validated separately by the caller.
func (r VideoReady) SameBaselineSessionScope(other VideoReady) bool {
	r.VideoV2, other.VideoV2 = nil, nil
	return r.VideoReadyPayload == other.VideoReadyPayload && r.ClipboardLazyFiles == other.ClipboardLazyFiles
}

type VideoReady struct {
	VideoReadyPayload
	ClipboardLazyFiles bool       `json:"clipboard_lazy_files,omitempty"`
	AppVersion         AppVersion `json:"app_version,omitempty"`
}
