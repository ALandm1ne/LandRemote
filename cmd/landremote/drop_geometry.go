package main

import (
	"encoding/json"
	"github.com/pion/webrtc/v4"
	"landremote/internal/input"
)

// The transfer channel's optional host-to-viewer text message describes the
// verified primary capture. Transfer protocol frames are always binary.
type dropGeometry struct {
	Video  input.Rect `json:"video"`
	Width  int32      `json:"width"`
	Height int32      `json:"height"`
}

func (g *dropGeometry) mapPoint(x, y int32) (int32, int32, bool) {
	if g == nil || g.Width <= 0 || g.Height <= 0 || g.Video.Width <= 0 || g.Video.Height <= 0 {
		return 0, 0, false
	}
	dx, dy := int64(x)-int64(g.Video.X), int64(y)-int64(g.Video.Y)
	if dx < 0 || dy < 0 || dx >= int64(g.Video.Width) || dy >= int64(g.Video.Height) {
		return 0, 0, false
	}
	scale := func(offset int64, source, dest int32) int32 {
		if source == 1 {
			return 0
		}
		return int32((offset*int64(dest-1) + int64(source-1)/2) / int64(source-1))
	}
	return scale(dx, g.Video.Width, g.Width), scale(dy, g.Video.Height, g.Height), true
}
func (s *sharingEpoch) publishGeometry(last *dropGeometry) {
	if s.localGeometry == nil {
		return
	}
	s.mu.Lock()
	d := s.fileDC
	s.mu.Unlock()
	if d == nil || d.ReadyState() != webrtc.DataChannelStateOpen {
		return
	}
	var g dropGeometry
	if s.grant().Files {
		g = s.localGeometry()
	}
	if g == *last {
		return
	}
	b, _ := json.Marshal(g)
	if d.SendText(string(b)) == nil {
		*last = g
	}
}
func (s *sharingEpoch) receiveGeometry(b []byte) {
	if !s.controller || len(b) > 256 {
		return
	}
	var g dropGeometry
	if json.Unmarshal(b, &g) == nil {
		s.remoteGeometry.Store(&g)
	}
}
