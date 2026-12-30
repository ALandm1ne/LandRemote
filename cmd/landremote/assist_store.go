package main

import (
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"landremote/internal/assist"
)

// This is the complete disk schema. In particular neither the master switch
// nor any part of an authenticated session belongs to the preferences.
type assistPrefs struct {
	DeviceID string `json:"deviceId"`
	RefreshPolicy string `json:"refreshPolicy"`
	RecentIDs []string `json:"recentIds"`
}

func validAssistID(id string) bool {
	normalized, err := assist.NormalizeID(id)
	return err == nil && normalized == id
}

func (p *assistPrefs) recent(id string, add bool) {
	p.RecentIDs = slices.DeleteFunc(p.RecentIDs, func(s string) bool { return s == id })
	if add {
		p.RecentIDs = append([]string{id}, p.RecentIDs...)
		p.RecentIDs = p.RecentIDs[:min(10, len(p.RecentIDs))]
	}
}

// Serialize first creation and read-modify-write across workbench processes.
func updateAssistPrefs(dir string, edit func(*assistPrefs)) (assistPrefs, error) {
	var p assistPrefs
	path, err := canonicalStorePath(filepath.Join(dir, "assist_prefs.json"))
	if err != nil || dir == "" {
		return p, errors.New("无法定位协助设置")
	}
	unlock, err := lockStore(path)
	if err != nil {
		return p, err
	}
	defer unlock()
	data, err := os.ReadFile(path)
	create := errors.Is(err, os.ErrNotExist)
	switch {
	case create:
		p.DeviceID, err = assist.GenerateID()
		if err != nil {
			return p, err
		}
		p.RefreshPolicy, p.RecentIDs = assist.RefreshAfterSession, []string{}
	case err != nil:
		return p, err
	default:
		if len(data) > 4096 || json.Unmarshal(data, &p, json.RejectUnknownMembers(true)) != nil ||
			!validAssistID(p.DeviceID) || !assist.ValidRefreshPolicy(p.RefreshPolicy) ||
			p.RecentIDs == nil || len(p.RecentIDs) > 10 {
			return p, errors.New("协助设置格式错误")
		}
		for i, id := range p.RecentIDs {
			if !validAssistID(id) || slices.Contains(p.RecentIDs[:i], id) {
				return p, errors.New("最近协助记录格式错误")
			}
		}
	}
	if edit != nil {
		edit(&p)
	}
	if create || edit != nil {
		err = writePreferenceJSON(path, ".assist-*", p)
	}
	return p, err
}
