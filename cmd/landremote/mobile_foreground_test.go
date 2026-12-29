package main

import (
	"landremote/internal/inputwire"
	"landremote/internal/media"
	"testing"
	"time"
)

func replyTo(c inputwire.MobileGuard) inputwire.MobileGuard {
	c.Op = inputwire.OpForegroundReply
	c.PresentID = c.FrameSerial
	c.VisibilityEpoch, c.WindowGeneration, c.FocusGeneration = 1, 1, 1
	return c
}
func foregroundFixture(t *testing.T) (*mobileForeground, *time.Time, inputwire.MobileGuard) {
	at := time.Unix(10, 0)
	f := &mobileForeground{now: func() time.Time { return at }}
	t.Cleanup(f.revoke)
	if !f.present(7, inputwire.FrameRef{FrameSerial: 1, SourceRevision: 2, DisplayRevision: 3}) {
		t.Fatal("present")
	}
	c, ok := f.issue()
	if !ok {
		t.Fatal("challenge")
	}
	return f, &at, replyTo(c)
}
func TestMobileForegroundColdStart(t *testing.T) {
	f, _, r := foregroundFixture(t)
	if f.live(7) || !f.accept(r) || !f.live(7) || f.live(6) {
		t.Fatal("cold start")
	}
}
func TestMobileForegroundExpiryWinsRace(t *testing.T) {
	f, at, r := foregroundFixture(t)
	*at = at.Add(1500 * time.Millisecond)
	if !f.accept(r) {
		t.Fatal("late valid reply")
	}
	*at = at.Add(500 * time.Millisecond)
	if f.live(7) || f.accept(r) {
		t.Fatal("deadline must start at issuance")
	}
}
func TestMobileForegroundRejectsReplayAndWrongGeneration(t *testing.T) {
	f, at, r := foregroundFixture(t)
	bad := r
	bad.InputEpoch++
	if f.accept(bad) || !f.accept(r) || f.accept(r) {
		t.Fatal("replay")
	}
	*at = at.Add(time.Second)
	r.FrameSerial++
	if !f.present(7, r.FrameRef) {
		t.Fatal("frame")
	}
	c, ok := f.issue()
	bad = replyTo(c)
	bad.FocusGeneration++
	if !ok || f.accept(bad) {
		t.Fatal("focus change")
	}
}
func TestMobileSourceRevocationSticky(t *testing.T) {
	now := time.Now()
	g := media.SourceGeometry{SourceRevision: 1, DisplayRevision: 1, VideoW: 1, VideoH: 1, EncodedW: 1, EncodedH: 1, CaptureW: 1, CaptureH: 1}
	for _, explicit := range []bool{true, false} {
		s := mobileSource{epoch: 9}
		s.observe(g, now)
		if s.reply(now, 1).State != media.LeaseRunning {
			t.Fatal("cold")
		}
		if explicit {
			s.revoke()
		} else {
			now = now.Add(sourceStale)
		}
		if s.reply(now, 2).State != media.LeaseRevoked {
			t.Fatal("stale")
		}
		s.observe(g, now)
		if s.reply(now, 3).State != media.LeaseRevoked {
			t.Fatal("resurrected")
		}
	}
}
