package main

import (
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"

	"landremote/internal/prefs"
)

type peerDisplayConfig struct {
	SuperScreenOnConnect bool              `json:"superScreenOnConnect,omitempty"`
	ResolutionMode       string            `json:"resolutionMode"`
	CustomWidth          uint32            `json:"customWidth,omitempty"`
	CustomHeight         uint32            `json:"customHeight,omitempty"`
	RefreshHz            uint32            `json:"refreshHz,omitempty"`
	DPIMode              string            `json:"dpiMode"`
	CustomDPIPercent     uint32            `json:"customDpiPercent,omitempty"`
	DPIByResolution      map[string]uint32 `json:"dpiByResolution,omitempty"`
	RestoreOnDisconnect  *bool             `json:"restoreOnDisconnect,omitempty"`
}

func defaultPeerDisplayConfig() peerDisplayConfig {
	restore := true
	return peerDisplayConfig{ResolutionMode: "keep", DPIMode: "keep", RestoreOnDisconnect: &restore}
}
func (c peerDisplayConfig) restoreOnDisconnect() bool {
	return c.RestoreOnDisconnect == nil || *c.RestoreOnDisconnect
}
func (c peerDisplayConfig) isNoOp() bool {
	return c.ResolutionMode == "keep" && c.RefreshHz == 0 && c.DPIMode == "keep"
}
func (c peerDisplayConfig) hasStartupIntent() bool { return !c.isNoOp() || c.SuperScreenOnConnect }
func validDimensions(w, h uint32) bool             { return w >= 640 && h >= 480 && w <= 16384 && h <= 16384 }
func validScale(p uint32) bool {
	switch p {
	case 100, 125, 150, 175, 200, 225, 250, 300, 350, 400, 450, 500:
		return true
	}
	return false
}
func resolutionKey(w, h uint32) string { return fmt.Sprintf("%dx%d", w, h) }
func (c peerDisplayConfig) validate() error {
	switch c.ResolutionMode {
	case "keep", "follow_controller":
	case "custom":
		if !validDimensions(c.CustomWidth, c.CustomHeight) {
			return errors.New("invalid custom display dimensions")
		}
	default:
		return fmt.Errorf("invalid resolution mode %q", c.ResolutionMode)
	}
	if c.RefreshHz != 0 && (c.RefreshHz < 24 || c.RefreshHz > 1000) {
		return fmt.Errorf("invalid refresh rate %d Hz", c.RefreshHz)
	}
	if c.CustomDPIPercent != 0 && !validScale(c.CustomDPIPercent) {
		return fmt.Errorf("invalid custom DPI scale %d", c.CustomDPIPercent)
	}
	switch c.DPIMode {
	case "keep", "recommended", "follow_controller":
	case "custom":
		if c.CustomDPIPercent == 0 && len(c.DPIByResolution) == 0 {
			return errors.New("custom DPI requires a scale or a per-resolution scale")
		}
	default:
		return fmt.Errorf("invalid DPI mode %q", c.DPIMode)
	}
	for key, percent := range c.DPIByResolution {
		mode, w, h, err := parseDisplayResFlag(key)
		if err != nil || mode != "custom" || key != resolutionKey(w, h) || !validScale(percent) {
			return fmt.Errorf("invalid DPI entry %q=%d", key, percent)
		}
	}
	return nil
}

func parseDisplayResFlag(raw string) (string, uint32, uint32, error) {
	value := strings.ToLower(strings.TrimSpace(raw))
	switch value {
	case "keep":
		return "keep", 0, 0, nil
	case "follow", "follow_controller":
		return "follow_controller", 0, 0, nil
	}
	ws, hs, ok := strings.Cut(value, "x")
	w, e1 := strconv.ParseUint(ws, 10, 32)
	h, e2 := strconv.ParseUint(hs, 10, 32)
	if !ok || e1 != nil || e2 != nil || !validDimensions(uint32(w), uint32(h)) {
		return "", 0, 0, fmt.Errorf("invalid display resolution %q", raw)
	}
	return "custom", uint32(w), uint32(h), nil
}
func parseDisplayRefreshFlag(raw string) (uint32, error) {
	value := strings.ToLower(strings.TrimSpace(raw))
	if value == "auto" || value == "0" {
		return 0, nil
	}
	hz, err := strconv.ParseUint(value, 10, 32)
	if err != nil || hz < 24 || hz > 1000 {
		return 0, fmt.Errorf("invalid refresh rate %q", raw)
	}
	return uint32(hz), nil
}
func parseDisplayScaleFlag(raw string) (string, uint32, error) {
	value := strings.ToLower(strings.TrimSpace(raw))
	switch value {
	case "keep", "recommended":
		return value, 0, nil
	case "follow", "follow_controller":
		return "follow_controller", 0, nil
	}
	n, err := strconv.ParseUint(strings.TrimSuffix(value, "%"), 10, 32)
	if err != nil || !validScale(uint32(n)) {
		return "", 0, fmt.Errorf("invalid Windows scale %q", raw)
	}
	return "custom", uint32(n), nil
}

// A zero percent removes the override.
func parseScaleForFlag(raw string) (string, uint32, error) {
	res, scale, ok := strings.Cut(raw, "=")
	mode, w, h, err := parseDisplayResFlag(res)
	if !ok || err != nil || mode != "custom" {
		return "", 0, fmt.Errorf("invalid per-resolution scale %q", raw)
	}
	key := resolutionKey(w, h)
	if strings.EqualFold(scale, "clear") {
		return key, 0, nil
	}
	m, n, err := parseDisplayScaleFlag(scale)
	if err != nil || m != "custom" {
		return "", 0, fmt.Errorf("invalid per-resolution scale %q", raw)
	}
	return key, n, nil
}

func displayPrefsPath(dir, id string) (string, error) {
	return peerConfigPath(dir, id, "display")
}

func displayConfig(d prefs.DisplayPrefs) peerDisplayConfig {
	c := peerDisplayConfig{
		SuperScreenOnConnect: d.SuperScreenOnConnect, ResolutionMode: d.ResolutionMode,
		CustomWidth: uint32(d.CustomWidth), CustomHeight: uint32(d.CustomHeight), RefreshHz: uint32(d.RefreshHz),
		DPIMode: d.DPIMode, CustomDPIPercent: uint32(d.CustomDPIPercent), RestoreOnDisconnect: new(d.RestoreOnDisconnect),
	}
	if len(d.DPIByResolution) > 0 {
		c.DPIByResolution = make(map[string]uint32, len(d.DPIByResolution))
		for k, v := range d.DPIByResolution {
			c.DPIByResolution[k] = uint32(v)
		}
	}
	return c
}

func loadPeerDisplayConfig(dir, id string) (peerDisplayConfig, error) {
	k, err := peerPrefsFor(dir, id)
	if err != nil {
		return peerDisplayConfig{}, err
	}
	c, err := k.readPrefs("display")
	if err != nil {
		return peerDisplayConfig{}, err
	}
	return displayConfig(c.ForPeer(k.id).Display), nil
}

func savePeerDisplayConfig(dir, id string, c peerDisplayConfig) error {
	_, err := changeDisplayPrefs(dir, id, "", func(peerDisplayConfig) (peerDisplayConfig, error) { return c, nil })
	return err
}

func resetPeerDisplayConfig(dir, id string) error {
	return removePeerDisplayConfig(dir, id)
}

func removePeerDisplayConfig(dir, id string) error {
	k, err := peerPrefsFor(dir, id)
	if err != nil {
		return err
	}
	return k.updatePrefs("", nil, func(o *prefs.PeerOverride, _ prefs.Prefs) error {
		o.Display = prefs.DisplayOverride{}
		return nil
	})
}

func updateDisplayPrefs(dir, id string, edit func(peerDisplayConfig) (peerDisplayConfig, error)) (peerDisplayConfig, error) {
	return changeDisplayPrefs(dir, id, "display", edit)
}

func changeDisplayPrefs(dir, id, required string, edit func(peerDisplayConfig) (peerDisplayConfig, error)) (peerDisplayConfig, error) {
	k, err := peerPrefsFor(dir, id)
	if err != nil {
		return peerDisplayConfig{}, err
	}
	var result peerDisplayConfig
	err = k.updatePrefs(required, nil, func(o *prefs.PeerOverride, p prefs.Prefs) error {
		old := p.Display
		c, err := edit(displayConfig(old))
		if err != nil {
			return err
		}
		if err := c.validate(); err != nil {
			return err
		}
		d := &o.Display
		replace := required == ""
		setOverride(&d.SuperScreenOnConnect, old.SuperScreenOnConnect, c.SuperScreenOnConnect, replace)
		setOverride(&d.ResolutionMode, old.ResolutionMode, c.ResolutionMode, replace)
		setOverride(&d.CustomWidth, old.CustomWidth, int(c.CustomWidth), replace)
		setOverride(&d.CustomHeight, old.CustomHeight, int(c.CustomHeight), replace)
		setOverride(&d.RefreshHz, old.RefreshHz, int(c.RefreshHz), replace)
		setOverride(&d.DPIMode, old.DPIMode, c.DPIMode, replace)
		setOverride(&d.CustomDPIPercent, old.CustomDPIPercent, int(c.CustomDPIPercent), replace)
		setOverride(&d.RestoreOnDisconnect, old.RestoreOnDisconnect, c.restoreOnDisconnect(), replace)
		table := make(map[string]int, len(c.DPIByResolution))
		for k, v := range c.DPIByResolution {
			table[k] = int(v)
		}
		if replace || !maps.Equal(table, old.DPIByResolution) {
			d.DPIByResolution = table
		}
		result = c
		return nil
	})
	return result, err
}
