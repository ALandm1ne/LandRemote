package audio

import "sync/atomic"

type MuteSnapshot struct {
	Revision uint64
	Muted    bool
}

// MuteState publishes the level and revision as one immutable value. Its
// zero value is unmuted. Repeating an absolute command is a no-op.
type MuteState struct {
	current atomic.Pointer[MuteSnapshot]
}

func (m *MuteState) Load() MuteSnapshot {
	if s := m.current.Load(); s != nil {
		return *s
	}
	return MuteSnapshot{}
}

func (m *MuteState) Set(muted bool) MuteSnapshot { return m.update(muted, false) }
func (m *MuteState) Toggle() MuteSnapshot        { return m.update(false, true) }

func (m *MuteState) update(muted, toggle bool) MuteSnapshot {
	for {
		old := m.current.Load()
		var next MuteSnapshot
		if old != nil {
			next = *old
		}
		if !toggle && next.Muted == muted {
			return next
		}
		next.Revision++
		next.Muted = !next.Muted
		if m.current.CompareAndSwap(old, &next) {
			return next
		}
	}
}
