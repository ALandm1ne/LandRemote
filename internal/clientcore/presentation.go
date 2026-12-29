package clientcore

import (
	"errors"
	"sync"
	"time"

	"landremote/internal/media"
	"landremote/internal/viewerwire"
)

const (
	freshness   = 500 * time.Millisecond
	revokeAfter = 1500 * time.Millisecond
)

var ErrPresentation = errors.New("controller: no current rendered frame")

// delivered stores no pixels. Both clocks in a receipt are echoes, never
// freshness inputs. Only the locally recorded monotonic arrival counts.
type delivered struct {
	geometry              media.SourceGeometry
	id                    media.AUIdentity
	received              time.Time
	tag                   media.FrameTag
	tagged                bool
	receivedNS, captureNS int64
	width, height         uint32
}

type Shown struct {
	geometry  media.SourceGeometry
	ID        media.AUIdentity
	PresentID uint64
	received  time.Time
	tag       media.FrameTag
}

func (s Shown) Fresh(now time.Time) bool {
	age := now.Sub(s.received)
	return s.ID.Valid() && s.PresentID != 0 && age >= 0 && age < freshness
}

type Presentation struct {
	mu      sync.Mutex
	history [512]delivered
	next    int
	shown   Shown
	revoked bool
	closed  bool
	serial  uint64
}

func (p *Presentation) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed, p.revoked = true, true
	p.shown = Shown{}
	clear(p.history[:])
}

func (p *Presentation) reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	clear(p.history[:])
	p.shown = Shown{}
	p.next = 0
	p.revoked = p.closed
}

// The single delivery worker calls record only after Submit succeeds.
func (p *Presentation) record(au media.AccessUnit, arrival time.Time, width, height uint32) {
	if !au.Tagged {
		au.Tag = media.FrameTag{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	var geometry media.SourceGeometry
	if au.SourceGeometry != nil {
		geometry = *au.SourceGeometry
	}
	p.history[p.next] = delivered{geometry: geometry, id: au.ID, received: arrival, tag: au.Tag, tagged: au.Tagged, receivedNS: au.ReceivedNS, captureNS: au.CaptureNS, width: width, height: height}
	p.next = (p.next + 1) % len(p.history)
}

func (p *Presentation) expire(now time.Time) {
	if p.shown.PresentID == 0 {
		return
	}
	age := now.Sub(p.shown.received)
	if age < 0 || age >= revokeAfter {
		p.revoked = true
	}
}

func (p *Presentation) Present(r viewerwire.PresentReceipt, now time.Time) (Shown, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.presentLocked(r, nil, now)
}

func (p *Presentation) present3(r viewerwire.Present3, now time.Time) (Shown, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !r.PresentationID.Valid() || r.AUSeq != r.Seq || r.GeometryRevision != r.Epoch || r.PresentID <= p.serial {
		return Shown{}, ErrPresentation
	}
	return p.presentLocked(r.PresentReceipt, &r.PresentationID, now)
}

func (p *Presentation) presentLocked(r viewerwire.PresentReceipt, mobile *viewerwire.PresentationID, now time.Time) (Shown, error) {
	if p.closed {
		return Shown{}, ErrRetired
	}
	p.expire(now)
	if !r.Active || !r.Shown {
		p.revoked = true
		return Shown{}, ErrPresentation
	}
	id := r.Identity()
	if !id.Valid() || id.Seq <= p.shown.ID.Seq {
		return Shown{}, ErrPresentation
	}
	for i := range p.history {
		d := &p.history[i]
		if d.id != id {
			continue
		}
		if d.tagged != r.Tagged || d.receivedNS != r.ReceivedNS || d.captureNS != r.CaptureNS || d.width != r.Width || d.height != r.Height || now.Before(d.received) || now.Sub(d.received) >= freshness {
			return Shown{}, ErrPresentation
		}
		n, err := nextCounter(p.serial)
		if err != nil {
			p.revoked = true
			return Shown{}, err
		}
		if mobile != nil {
			if p.revoked || d.geometry.SourceRevision != mobile.SourceRevision || d.geometry.DisplayRevision != mobile.DisplayRevision ||
				d.tagged && (!d.geometry.Valid() || d.tag.Epoch == 0 || d.tag.Serial == 0 || d.tag.Proof == [16]byte{} || d.tag.Serial <= p.shown.tag.Serial) {
				return Shown{}, ErrPresentation
			}
			n = mobile.PresentID
		}
		p.serial = n
		p.shown = Shown{geometry: d.geometry, ID: id, PresentID: n, received: d.received, tag: d.tag}
		return p.shown, nil
	}
	return Shown{}, ErrPresentation
}

func (p *Presentation) Current(now time.Time) (Shown, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.expire(now)
	if p.revoked {
		return Shown{}, ErrRetired
	}
	if !p.shown.Fresh(now) {
		return Shown{}, ErrPresentation
	}
	return p.shown, nil
}
