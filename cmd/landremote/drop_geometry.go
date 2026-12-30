package main

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"
	"landremote/internal/displayobserve"
	"landremote/internal/dropwire"
	"landremote/internal/input"
	"landremote/internal/interactiondiag"
	"landremote/internal/wintransfer"
)

// The transfer channel's optional host-to-viewer text message describes the
// verified primary capture. Transfer protocol frames are always binary.
type dropGeometry struct {
	Video  input.Rect `json:"video"`
	Width  int32      `json:"width"`
	Height int32      `json:"height"`
}

// Keep the three-field capture callback compatible with paired_video. Only
// peers with a live ticket handler advertise the versioned extension.
type dropGeometryMessage struct {
	dropGeometry
	Epoch            uint64 `json:"epoch,omitempty"`
	GeometryRevision uint64 `json:"geometryRevision,omitempty"`
	Serial           uint64 `json:"serial,omitempty"`
}

// Session geometry samples cover the primary capture exposed by localGeometry.
// Serial identifies a successful geometry publication on this connection.
// The legacy viewer callback does not supply an RTP or Qt presentation ID.
type dropDisplay struct {
	dropGeometry
	desktop, files uint64
	primary        displayobserve.TopologyPath // local only, including DPI
}

func (m dropGeometryMessage) geometry() dropwire.Geometry {
	v := m.Video
	return dropwire.Geometry{
		GeometryRevision: m.GeometryRevision, SourceID: m.GeometryRevision, FirstCaptureSerial: m.Serial,
		EncodedWidth: uint32(v.X) + uint32(v.Width), EncodedHeight: uint32(v.Y) + uint32(v.Height),
		Video: dropwire.Rect(v), Monitor: dropwire.Rect{Width: m.Width, Height: m.Height},
		Flags: dropwire.VerifiedPrimary | dropwire.PixelsUpright,
	}
}

type dropPublisher struct {
	mu               sync.Mutex
	epoch            uint64
	history          *wintransfer.FrameHistory
	last             dropDisplay
	revision, serial uint64
	sent             time.Time
}

func newDropPublisher() *dropPublisher {
	epoch := interactiondiag.NewTrace()
	return &dropPublisher{epoch: epoch, history: wintransfer.NewFrameHistory(epoch)}
}

func (p *dropPublisher) publish(display dropDisplay, send func(string) error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.revision != 0 && p.last == display && !p.sent.IsZero() &&
		(display.desktop == 0 || time.Since(p.sent) < time.Second) {
		return
	}
	changed := p.revision == 0 || p.last != display
	if changed {
		p.history.Invalidate(p.revision, p.revision)
		p.last, p.sent = display, time.Time{}
		p.revision++
	}
	p.serial++
	m := dropGeometryMessage{display.dropGeometry, p.epoch, p.revision, p.serial}
	valid := display.desktop != 0 && m.geometry().Validate() == nil
	if !valid {
		m.dropGeometry = dropGeometry{}
	} else if changed {
		if err := p.history.Activate(m.geometry()); err != nil {
			return
		}
	}
	b, err := json.Marshal(m)
	if err != nil || len(b) > 256 || send(string(b)) != nil {
		return
	}
	if valid {
		id := dropwire.CaptureIdentity{SessionEpoch: p.epoch, SourceID: p.revision,
			GeometryRevision: p.revision, CaptureSerial: p.serial}
		if p.history.RecordSent(id, true) != nil {
			return
		}
	}
	p.sent = time.Now()
}

// Check again on the disk worker. The desktop or DPI may have changed while
// the control records were queued or the shell was resolving an Explorer tab.
func (p *dropPublisher) validate(display dropDisplay, req dropwire.Prepare) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := wintransfer.ValidateDropRevision(p.revision, req.GeometryRevision); err != nil {
		return err
	}
	if p.last != display || display.desktop == 0 {
		p.history.Invalidate(p.revision, p.revision)
		p.last, p.sent = dropDisplay{}, time.Time{}
		return wintransfer.ErrStaleDropGeometry
	}
	_, _, err := p.history.MapPoint(req.Identity(p.epoch), req.X, req.Y)
	return err
}

func (g *dropGeometry) mapPoint(x, y int32) (int32, int32, bool) {
	if g == nil {
		return 0, 0, false
	}
	if px, py, ok := bindDropPoint(g, x, y); ok {
		return px, py, true
	}
	// Legacy peers expect physical pixels and have no revision field.
	state := wintransfer.DropGeometryState{GeometryRevision: 1, Video: g.Video,
		Monitor: input.Rect{Width: g.Width, Height: g.Height}}
	px, py, err := state.MapPoint(wintransfer.DropCoordinateRequest{GeometryRevision: 1, X: x, Y: y})
	return px, py, err == nil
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
	grant := s.grant()
	var g dropGeometry
	if grant.Files {
		g = s.localGeometry()
	}
	if publishDropRevision(s, d, grant, g) {
		return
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
	var m dropGeometryMessage
	if json.Unmarshal(b, &m) != nil || receiveDropRevision(s, &m) {
		return
	}
	if m.GeometryRevision == 0 && m.Epoch == 0 && m.Serial == 0 {
		s.remoteGeometry.Store(&m.dropGeometry)
	}
}
