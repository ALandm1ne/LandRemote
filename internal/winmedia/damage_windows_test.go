//go:build windows && cgo

package winmedia

import (
	"testing"
	"time"

	"landremote/internal/hostaccess"
)

type damageFixture struct {
	*fixtureCapture
	damage FrameDamageInfo
}

func (f *damageFixture) latestDamage() FrameDamageInfo { return f.damage }

func TestDamageNotificationsPreservePacing(t *testing.T) {
	if d := (&capture{}).latestDamage(); d != (FrameDamageInfo{}) {
		t.Fatalf("empty capture returned %+v", d)
	}
	var reports []CaptureDamageStats
	c := &damageFixture{fixtureCapture: &fixtureCapture{fresh: true}}
	d := c.source(SourceControl{OnCaptureDamage: func(s CaptureDamageStats) {
		reports = append(reports, s)
	}})
	d.cap = c
	raw := make([]byte, FrameBytes(2, 2))
	now := time.Now()
	next := func(key bool) bool {
		t.Helper()
		now = now.Add(time.Millisecond)
		due, err := d.next(now, raw, key)
		if err != nil {
			t.Fatal(err)
		}
		return due
	}
	// A static delta cannot suppress the initial picture or a forced IDR.
	c.damage = FrameDamageInfo{HasMetadata: true, Width: 2, Height: 2, FrameAreaPixels: 4}
	if !next(false) || len(reports) != 1 || reports[0].StaticFrames != 1 {
		t.Fatal("lost initial delivery", reports)
	}
	d.pacer.accepted(now, raw)
	d.pacer.trailing = 0
	c.fresh = false
	if next(false) || !next(true) || len(reports) != 1 {
		t.Fatal("timeout replayed damage or lost keyframe request", reports)
	}
	// Conversely, full damage cannot change the pacer's CPU pixel equality check.
	c.fresh = true
	c.damage = FrameDamageInfo{Width: 2, Height: 2, FrameAreaPixels: 4, DirtyAreaPixels: 4, DirtyCoverageMilli: 1000}
	if next(false) || len(reports) != 2 || reports[1].Frames != 2 || reports[1].FullFrames != 1 ||
		reports[1].Latest != c.damage {
		t.Fatal("incorrect full damage delivery", reports)
	}
	d.observeDesktop = func() (hostaccess.Desktop, string) { return hostaccess.Unknown, "lost" }
	next(true)
	if len(reports) != 2 {
		t.Fatal("unverified capture leaked metadata")
	}
}

type gpuDamageFixture struct {
	desktopSurfaceFixture
	info FrameDamageInfo
}

func (c *gpuDamageFixture) latestDamage() FrameDamageInfo { return c.info }

func TestDXGIDamagePacing(t *testing.T) {
	static := FrameDamageInfo{HasMetadata: true, Width: 2, Height: 2, FrameAreaPixels: 4}
	c := &gpuDamageFixture{info: static}
	c.stats.path = CaptureDXGIVP
	c.fresh = true
	d := c.source(SourceControl{})
	d.cap = c
	defer d.close()
	now := time.Now()
	raw := make([]byte, 6)
	tick := func(ms int, key, want, accept bool) {
		t.Helper()
		at := now.Add(time.Duration(ms) * time.Millisecond)
		due, err := d.nextSurface(at, 0, raw, key)
		if err != nil || due != want {
			t.Fatalf("at %d ms due=%v want=%v err=%v", ms, due, want, err)
		}
		d.forceIDR = false
		if accept {
			d.accepted(at, int64(ms), raw)
		}
	}
	tick(0, false, true, true)
	tick(1, false, true, true)
	tick(2, false, false, false)
	tick(140, false, true, true) // delayed refinement
	tick(339, false, false, false)
	tick(340, false, true, true) // keepalive
	tick(341, true, true, true)
	d.forceIDR = true
	tick(342, false, true, true)
	c.info.DirtyAreaPixels = 1
	tick(343, false, true, false) // busy
	c.info = static
	tick(344, false, true, true) // still owe that motion
	tick(345, false, true, true)
	tick(346, false, false, false)
	tick(483, false, false, false)
	if d.damage.Frames != 13 || d.damage.PartialFrames != 1 {
		t.Fatal(d.damage)
	}
	c.info.MetadataOverflowFallback = true
	tick(484, false, true, false) // new motion takes priority over refinement
	if !d.pacer.changed || d.refinePending {
		t.Fatal("metadata fallback did not replace delayed refinement")
	}
	d.pacer.changed = false
	c.info = FrameDamageInfo{}
	tick(485, false, true, false)
	d.pacer.changed = false
	c.info = static
	c.recoveries = 1
	tick(486, false, true, false)
	d.pacer.changed = false
	d.revoked = true
	c.stats.cursorInVideo, c.stats.mouseUpdated = true, true
	tick(487, false, true, false)
}
