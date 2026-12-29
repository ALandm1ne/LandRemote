package clientcore

import (
	"time"

	"landremote/internal/media"
)

const leaseLifetime = 2 * time.Second

type leaseProbe struct {
	seq uint32
	at  time.Time
}
type sourceLease struct {
	pending                [8]leaseProbe
	seq, accepted          uint32
	started, last, expires time.Time
	source, display        uint64
	revoked                bool
}

func (l *sourceLease) probe(now time.Time) (media.SourceLease, error) {
	if l.revoked || l.seq == ^uint32(0) {
		return media.SourceLease{}, ErrRetired
	}
	for i, q := range l.pending {
		if q.seq == 0 || now.Sub(q.at) >= leaseLifetime {
			if l.started.IsZero() {
				l.started = now
			}
			l.seq++
			l.pending[i] = leaseProbe{l.seq, now}
			l.last = now
			return media.SourceLease{State: media.LeaseQuery, ProbeSeq: l.seq, MediaEpoch: wireEpoch, SourceRevision: l.source, DisplayRevision: l.display}, nil
		}
	}
	return media.SourceLease{}, ErrOverloaded
}

func (l *sourceLease) expired(now time.Time) bool {
	if l.revoked {
		return true
	}
	if !l.expires.IsZero() {
		return !now.Before(l.expires)
	}
	return !l.started.IsZero() && now.Sub(l.started) >= leaseLifetime
}

func (l *sourceLease) accept(r media.SourceLease, now time.Time) bool {
	if r.MediaEpoch != wireEpoch || l.revoked {
		return false
	}
	if r.State == media.LeaseRevoked || l.expired(now) {
		l.revoked = true
		return false
	}
	if r.State != media.LeaseRunning {
		// A host can report rebuilding before it observes its first source.
		if l.accepted != 0 {
			l.revoked = true
		}
		return false
	}
	if r.ProbeSeq <= l.accepted || r.SourceRevision == 0 || r.DisplayRevision == 0 {
		return false
	}
	for i, q := range l.pending {
		if q.seq != r.ProbeSeq {
			continue
		}
		l.pending[i] = leaseProbe{}
		if now.Before(q.at) || now.Sub(q.at) >= leaseLifetime {
			return false
		}
		if l.source != 0 && (r.SourceRevision != l.source || r.DisplayRevision != l.display) {
			l.revoked = true
			return false
		}
		l.accepted, l.source, l.display = r.ProbeSeq, r.SourceRevision, r.DisplayRevision
		l.expires = q.at.Add(leaseLifetime)
		return true
	}
	return false
}

func (l *sourceLease) live(g media.SourceGeometry, now time.Time) bool {
	return l.accepted != 0 && !l.expired(now) && g.Valid() && l.source == g.SourceRevision && l.display == g.DisplayRevision
}
