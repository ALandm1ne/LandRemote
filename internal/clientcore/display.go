package clientcore

import (
	"errors"
	"time"

	"landremote/internal/media"
)

// DisplayPeer opens the optional ordered channel only after signed Answer
// acceptance and reciprocal verification of the input and media paths.
// The adapter calls onSwitch before exposing the transition to the UI.
type DisplayPeer interface {
	BindDisplay(onSwitch func(switching bool, sourceRevision, displayRevision uint64) error) error
}

var errDisplayFrame = errors.New("controller: discarded pre-switch frame")

// displayTransition belongs to control.mu. The notification channel only
// wakes the video loop to adjust its timeout; it never authorizes input.
type displayTransition struct {
	changed                         chan struct{}
	switching, awaitingIDR          bool
	source, display, inputFloor     uint64
	probeFloor, configFloor, config uint32
}

func (c *control) bindDisplay(peer Peer) error {
	d, ok := peer.(DisplayPeer)
	if !ok {
		return ErrNegotiation
	}
	c.display = &displayTransition{changed: make(chan struct{}, 1)}
	return d.BindDisplay(c.switchDisplay)
}

func (c *control) switchDisplay(switching bool, source, display uint64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := c.display
	if c.closed || d == nil || c.peer == nil || !c.peer.InputBound() || d.switching == switching {
		return c.revoke("display_protocol")
	}
	if switching {
		if c.expired(c.now()) || c.text.pending != nil && c.text.pending.sent {
			return c.revoke("display_unsafe")
		}
		// The host closes and neutralizes the old execution before notifying
		// us. No held edge or text preparation may cross that boundary.
		d.configFloor, d.probeFloor = d.config, c.lease.seq
		d.inputFloor = max(d.inputFloor, c.current.tag.Epoch)
		d.source = max(d.source, c.source.SourceRevision, c.lease.source)
		d.display = max(d.display, c.source.DisplayRevision, c.lease.display)
		c.video = false
		c.queue, c.edges = nil, 0
		clear(c.held)
		clear(c.planned)
		c.clearText("cancelled")
		c.challenge = pendingChallenge{}
		c.foregroundUntil, c.heartbeat = time.Time{}, time.Time{}
		c.verifiedSerial = 0
		c.lease = sourceLease{seq: d.probeFloor}
		c.current = Shown{}
		c.source = media.SourceGeometry{}
		c.session.presentation.reset()
		c.setPhase("display_switching")
	} else {
		// The next capture is identified even when two switches happen
		// before the first IDR. The same announced revision may be retried
		// only if no frame from it was admitted.
		if source == 0 || display == 0 || source < d.source || display < d.display ||
			!d.awaitingIDR && (source == d.source || display == d.display) {
			return c.revoke("display_revision")
		}
		d.source, d.display, d.awaitingIDR = source, display, true
		c.setPhase("waiting_visible_frame")
	}
	d.switching = switching
	select {
	case d.changed <- struct{}{}:
	default:
	}
	return nil
}

// planFrame runs before configuring the native decoder. A display switch
// always requires a new IDR and a fresh ConfigID, including DPI-only changes.
func (c *control) planFrame(au media.AccessUnit, config uint32, changed bool) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := c.display
	if c.closed {
		return false, ErrRetired
	}
	if d != nil {
		if d.switching {
			return false, errDisplayFrame
		}
		if d.awaitingIDR {
			if !au.Keyframe || c.focused && !au.Tagged {
				return false, errDisplayFrame
			}
			// An IDR can age out after ConfigAck but before geometry.
			// Reuse that config if it already clears this switch's floor.
			changed = changed || config <= d.configFloor
		}
		if d.source != 0 && au.Tagged {
			g := au.SourceGeometry
			if g == nil || g.SourceRevision != d.source || g.DisplayRevision != d.display || au.Tag.Epoch <= d.inputFloor {
				return false, errDisplayFrame
			}
		}
	}
	if changed {
		// A remembered switch can precede initial focus. An untagged
		// bootstrap IDR might still come from the outgoing encoder. It
		// cannot pin a configuration until tagged geometry is available.
		if config != 0 && (d == nil || !d.awaitingIDR && (d.source == 0 || c.source.Valid())) {
			return false, ErrRetired
		}
		if d != nil {
			d.configFloor, d.config = config, config+1
		}
	}
	return changed, nil
}

// Viewer callbacks already queued at Reset may arrive while configuring
// the new decoder. Discard only older configurations of the same session.
func (s *Session) retiredDisplayEvent(event ViewerEvent) bool {
	c := s.control
	if c == nil || c.display == nil || event.Present != nil {
		return false
	}
	var epoch uint64
	var config uint32
	if r := event.Present3; r != nil && event.Ack == nil && r.Shown && r.Active {
		epoch, config = r.Epoch, r.ConfigID
	} else if a := event.Ack; a != nil && event.Present3 == nil {
		epoch, config = a.Epoch, a.ConfigID
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return epoch == s.epoch && config != 0 && config <= c.display.configFloor
}
