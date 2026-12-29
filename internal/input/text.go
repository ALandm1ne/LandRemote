package input

import (
	"crypto/rand"
	"sync"
	"time"
	"unicode/utf16"
)

const (
	TextOK byte = iota
	TextDenied
	TextExpired
	TextTargetChanged
	TextRestricted
	TextUnknown
)

const (
	TargetLifetime = 30 * time.Second
	CommitLifetime = 500 * time.Millisecond
)

type TextGuard struct {
	mu              sync.Mutex
	session         *TextLimit
	target, highest uint64
	ref             [16]byte
	expires         time.Time
	pending         TextPreparation
	validate        func([]byte) error
}
type TextPreparation struct {
	Request, Serial uint64
	Bytes, Units    uint16
	Deadline        time.Time
}

func NewTextGuard(session *TextLimit, validate func([]byte) error) *TextGuard {
	return &TextGuard{session: session, validate: validate}
}

// target is a locally observed generation, never supplied by the peer.
func (t *TextGuard) BindTarget(now time.Time, target uint64) ([16]byte, byte) {
	var ref [16]byte
	if target == 0 {
		return ref, TextRestricted
	}
	for ref == [16]byte{} {
		rand.Read(ref[:])
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.target != 0 && now.Before(t.expires) {
		return [16]byte{}, TextDenied
	}
	t.ref, t.target, t.expires, t.pending = ref, target, now.Add(TargetLifetime), TextPreparation{}
	return ref, TextOK
}
func (t *TextGuard) CancelTarget(ref [16]byte) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.target == 0 || ref != t.ref {
		return false
	}
	t.retire()
	return true
}
func (t *TextGuard) retire() { t.ref = [16]byte{}; t.target = 0; t.pending = TextPreparation{} }
func (t *TextGuard) check(now time.Time, target uint64) byte {
	if t.target == 0 {
		return TextDenied
	}
	if !now.Before(t.expires) {
		t.retire()
		return TextExpired
	}
	if t.target != target {
		t.retire()
		return TextTargetChanged
	}
	return TextOK
}
func (t *TextGuard) PrepareText(now time.Time, target uint64, ref [16]byte, p TextPreparation) (uint16, byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if ref != t.ref || p.Request == 0 || p.Serial <= t.highest || p.Bytes == 0 || p.Bytes > 256 || p.Units == 0 || p.Units > 64 {
		return 0, TextDenied
	}
	if status := t.check(now, target); status != TextOK {
		return 0, status
	}
	if now.Before(t.pending.Deadline) || t.session == nil || !t.session.Allow(now, 4) || !processTextLimit.Allow(now, 16) {
		return 0, TextDenied
	}
	p.Deadline = now.Add(CommitLifetime)
	if p.Deadline.After(t.expires) {
		p.Deadline = t.expires
	}
	ms := p.Deadline.Sub(now).Milliseconds()
	if ms <= 0 {
		return 0, TextExpired
	}
	t.highest, t.pending = p.Serial, p
	return uint16(ms), TextOK
}

// Consume removes the preparation even when the payload fails validation.
// The caller must already own the generation's execution claim.
func (t *TextGuard) Consume(now time.Time, target, serial uint64, raw []byte) (uint64, byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	p := t.pending
	t.pending = TextPreparation{}
	if p.Serial == 0 || p.Serial != serial {
		return 0, TextDenied
	}
	if !now.Before(p.Deadline) {
		return p.Request, TextExpired
	}
	if status := t.check(now, target); status != TextOK {
		return p.Request, status
	}
	if len(raw) != int(p.Bytes) || t.validate == nil || t.validate(raw) != nil || len(utf16.Encode([]rune(string(raw)))) != int(p.Units) {
		return p.Request, TextRestricted
	}
	return p.Request, TextOK
}
