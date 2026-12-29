// Package displaywire defines the ordered landremote-display-v1 channel used
// by desktop and mobile controllers. No platform display APIs are required.
package displaywire

import "landremote/internal/media"

const (
	ChannelLabel = "landremote-display-v1"
	MaxMessage   = 64 * 1024
)

// ResolutionOption retains the original desktop protocol's capitalized fields.
type ResolutionOption struct {
	Width, Height  uint32
	RefreshRatesHz []uint32
}

type Mode struct {
	Width     uint32 `json:"width"`
	Height    uint32 `json:"height"`
	RefreshHz uint32 `json:"refreshHz"`
}
type DPI struct {
	Supported          bool     `json:"supported"`
	CurrentPercent     uint32   `json:"currentPercent"`
	RecommendedPercent uint32   `json:"recommendedPercent"`
	AvailablePercents  []uint32 `json:"availablePercents,omitempty"`
	Error              string   `json:"error,omitempty"`
}
type State struct {
	SuperScreenSupported      bool               `json:"superScreenSupported,omitempty"`
	SuperScreenActive         bool               `json:"superScreenActive,omitempty"`
	SuperScreenPendingRestore bool               `json:"superScreenPendingRestore,omitempty"`
	SuperScreenError          string             `json:"superScreenError,omitempty"`
	CurrentMode               Mode               `json:"currentMode"`
	Resolutions               []ResolutionOption `json:"resolutions,omitempty"`
	DPI                       DPI                `json:"dpi"`
	HasBaseline               bool               `json:"hasBaseline,omitempty"`
	PendingUnlock             bool               `json:"pendingUnlock,omitempty"`
}
type SuperScreen struct {
	PreferredRefreshHz uint32 `json:"preferredRefreshHz,omitempty"`
	Enabled            bool   `json:"enabled,omitempty"`
	Width              uint32 `json:"width,omitempty"`
	Height             uint32 `json:"height,omitempty"`
	RefreshHz          uint32 `json:"refreshHz,omitempty"`
	DPIPercent         uint32 `json:"dpiPercent,omitempty"`
	DPIRecommended     bool   `json:"dpiRecommended,omitempty"`
	DPIAllowNearest    bool   `json:"dpiAllowNearest,omitempty"`
}
type Apply struct {
	Width                              uint32 `json:"width,omitempty"`
	Height                             uint32 `json:"height,omitempty"`
	RefreshHz                          uint32 `json:"refreshHz,omitempty"`
	DPIPercent                         uint32 `json:"dpiPercent,omitempty"`
	DPIRecommended                     bool   `json:"dpiRecommended,omitempty"`
	DPIAllowNearest                    bool   `json:"dpiAllowNearest,omitempty"`
	AllowUnsupportedResolutionFallback bool   `json:"allowUnsupportedResolutionFallback,omitempty"`
	// Only needed when Winlogon hides the resolution used to select a scale.
	DPIByResolution     map[string]uint32 `json:"dpiByResolution,omitempty"`
	RestoreOnDisconnect *bool             `json:"restoreOnDisconnect,omitempty"`
}
type Result struct {
	SuperScreenChanged bool   `json:"superScreenChanged,omitempty"`
	SuperScreenActive  bool   `json:"superScreenActive,omitempty"`
	OK                 bool   `json:"ok"`
	Deferred           bool   `json:"deferred,omitempty"`
	DegradedReason     string `json:"degradedReason,omitempty"`
	Error              string `json:"error,omitempty"`
	ResolutionChanged  bool   `json:"resolutionChanged,omitempty"`
	RefreshChanged     bool   `json:"refreshChanged,omitempty"`
	DPIChanged         bool   `json:"dpiChanged,omitempty"`
	State              *State `json:"state,omitempty"`
}
type Message struct {
	// A mobile display_resuming message names the next capture, including
	// when the mode is unchanged or the display operation failed.
	SourceRevision  uint64       `json:"sourceRevision,omitempty"`
	DisplayRevision uint64       `json:"displayRevision,omitempty"`
	StartupPending  bool         `json:"startupPending,omitempty"`
	SuperScreen     *SuperScreen `json:"superScreen,omitempty"`
	Type            string       `json:"type"`
	RequestID       string       `json:"requestId,omitempty"`
	State           *State       `json:"state,omitempty"`
	Apply           *Apply       `json:"apply,omitempty"`
	Result          *Result      `json:"result,omitempty"`
}

// ValidScale reports whether p is a Windows scale step. The active target
// may expose only a subset of these steps.
func ValidScale(p uint32) bool {
	switch p {
	case 100, 125, 150, 175, 200, 225, 250, 300, 350, 400, 450, 500:
		return true
	}
	return false
}

// ValidMobileDisplayMode bounds the requested virtual output independently
// of the encoded stream's negotiated resolution. Zero DPI means recommended.
func ValidMobileDisplayMode(width, height, dpi uint32) bool {
	b := media.ProductBudget()
	return width >= 640 && height >= 480 && media.FitsVideoDimensions(width, height, b.MaxWidth, b.MaxHeight) && (dpi == 0 || ValidScale(dpi))
}
