package rendezvous

const CapHostUpdate = "host_update_v1"

// These on-wire payloads extend the original envelopes. Embedding keeps
// legacy field names and byte order unchanged when the new flag is absent.
type VideoHello struct {
	VideoHelloPayload
	HostUpdate         uint16     `json:"host_update,omitempty"`
	ResumeUpdateID     string     `json:"resume_update_id,omitempty"`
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
	if r.HostVersion == "" && other.HostVersion == "" && r.HostUpdate == 0 && other.HostUpdate == 0 {
		// Legacy app_version is advisory. Negotiated update snapshots
		// bind both the installed and the proposed version to this SID.
		r.AppVersion, other.AppVersion = "", ""
	}
	return r == other
}

type VideoReady struct {
	VideoReadyPayload
	HostUpdate                   uint16     `json:"host_update,omitempty"`
	HostVersion                  AppVersion `json:"hostVersion,omitempty"`
	RemoteUpdateEligible         bool       `json:"remoteUpdateEligible,omitempty"`
	RemoteUpdateVersion          string     `json:"remoteUpdateVersion,omitempty"`
	RemoteUpdateSecurityCritical bool       `json:"remoteUpdateSecurityCritical,omitempty"`
	ClipboardLazyFiles           bool       `json:"clipboard_lazy_files,omitempty"`
	AppVersion                   AppVersion `json:"app_version,omitempty"`
	DesktopScope                 string     `json:"desktop_scope,omitempty"`
	MobileForegroundV1           bool       `json:"mobile_foreground_v1,omitempty"`
	TextInputV1                  bool       `json:"text_input_v1,omitempty"`
	TextTargetV1                 bool       `json:"text_target_v1,omitempty"`
}
