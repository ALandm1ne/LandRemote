package rendezvous

// These on-wire payloads extend the original envelopes. Embedding keeps
// legacy field names and byte order unchanged when the new flag is absent.
type VideoHello struct {
	VideoHelloPayload
	ClipboardLazyFiles bool `json:"clipboard_lazy_files,omitempty"`
}

type VideoReady struct {
	VideoReadyPayload
	ClipboardLazyFiles bool `json:"clipboard_lazy_files,omitempty"`
}
