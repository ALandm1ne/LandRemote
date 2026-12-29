package wininput

import (
	"landremote/internal/hostaccess"
	"sync"
	"time"
)

// FocusIdentity never leaves the host.
type FocusIdentity struct {
	Logon             string
	Desktop           hostaccess.Desktop
	Foreground, Child uintptr
	PID, Thread       uint32
	Created           uint64
}
type TargetCertification func(FocusIdentity) bool
type focusFrame struct {
	epoch, serial, generation uint64
	at                        time.Time
}
type FocusObserver struct {
	mu         sync.Mutex
	current    FocusIdentity
	at         time.Time
	generation uint64
	frames     [512]focusFrame
	next       int
}

func (o *FocusObserver) invalidate() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.current = FocusIdentity{}
	o.generation++
}

func (o *FocusObserver) generationNow() uint64 { o.mu.Lock(); defer o.mu.Unlock(); return o.generation }
func (o *FocusObserver) Observe(now time.Time, id FocusIdentity, certify TargetCertification) uint64 {
	before := o.generationNow()
	if id.Logon == "" || id.Desktop != hostaccess.UserDesktop || id.Foreground == 0 || id.Child == 0 || id.PID == 0 || id.Thread == 0 || id.Created == 0 || certify == nil || !certify(id) {
		o.invalidate()
		return 0
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if before != o.generation || now.Before(o.at) {
		return 0
	}
	if id != o.current || now.Sub(o.at) >= 250*time.Millisecond {
		o.generation++
	}
	o.current, o.at = id, now
	return o.generation
}
func (o *FocusObserver) valid(now time.Time) bool {
	return o.current.Child != 0 && !now.Before(o.at) && now.Sub(o.at) < 250*time.Millisecond
}
func (o *FocusObserver) Associate(now time.Time, epoch, serial uint64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.valid(now) || epoch == 0 || serial == 0 {
		return
	}
	o.frames[o.next] = focusFrame{epoch, serial, o.generation, now}
	o.next = (o.next + 1) % len(o.frames)
}
func (o *FocusObserver) Target(now time.Time, epoch, serial uint64) uint64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.valid(now) {
		return 0
	}
	for _, f := range o.frames {
		if f.epoch == epoch && f.serial == serial && f.generation == o.generation && !now.Before(f.at) && now.Sub(f.at) < 2*time.Second {
			return o.generation
		}
	}
	return 0
}
func (o *FocusObserver) Current(now time.Time) uint64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.valid(now) {
		return o.generation
	}
	return 0
}
