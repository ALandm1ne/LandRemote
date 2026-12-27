package clientcore

import (
	"math"
	"sync"
	"testing"
	"time"

	"landremote/internal/inputwire"
	"landremote/internal/media"
	"landremote/internal/viewerwire"
)

// Identical wall-clock fields and PTS exercise matching by AUIdentity alone.
func foregroundAU(seq uint64) media.AccessUnit {
	return media.AccessUnit{
		ID:         media.AUIdentity{Epoch: 3, ConfigID: 4, Seq: seq},
		ReceivedNS: 789, CaptureNS: 456, ContinuousPTS: 9000,
		Tagged: true, Tag: media.FrameTag{Epoch: 8, Serial: seq + 10, Proof: [16]byte{99}},
	}
}

func foregroundRecord(p *Presentation, au media.AccessUnit, at time.Time) viewerwire.PresentReceipt {
	p.record(au, at, 1920, 1080)
	return viewerwire.PresentReceipt{
		Epoch: au.ID.Epoch, ConfigID: au.ID.ConfigID, Seq: au.ID.Seq,
		Shown: true, Active: true, Tagged: au.Tagged, Width: 1920, Height: 1080,
		ReceivedNS: au.ReceivedNS, CaptureNS: au.CaptureNS,
	}
}

func TestPresentationHistoryRing(t *testing.T) {
	now := time.Unix(1234, 0)
	var p Presentation
	var receipts [513]viewerwire.PresentReceipt
	for i := range receipts {
		receipts[i] = foregroundRecord(&p, foregroundAU(uint64(i+1)), now)
	}
	if _, err := p.Present(receipts[0], now); err == nil {
		t.Fatal("evicted receipt")
	}
	for _, mutate := range []func(*viewerwire.PresentReceipt){
		func(r *viewerwire.PresentReceipt) { r.Epoch++ },
		func(r *viewerwire.PresentReceipt) { r.ConfigID++ },
		func(r *viewerwire.PresentReceipt) { r.ReceivedNS++ },
		func(r *viewerwire.PresentReceipt) { r.CaptureNS++ },
		func(r *viewerwire.PresentReceipt) { r.Width++ },
		func(r *viewerwire.PresentReceipt) { r.Height++ },
		func(r *viewerwire.PresentReceipt) { r.Tagged = false },
	} {
		r := receipts[1]
		mutate(&r)
		if _, err := p.Present(r, now); err == nil {
			t.Fatalf("accepted altered receipt %+v", r)
		}
	}
	for _, i := range []int{1, 512} {
		got, err := p.Present(receipts[i], now)
		want := foregroundAU(uint64(i + 1))
		if err != nil || got.ID != want.ID || got.tag != want.Tag {
			t.Fatalf("history %d: %+v %v", i, got, err)
		}
	}
	if _, err := p.Present(receipts[511], now); err == nil {
		t.Fatal("regressed to older AU")
	}
	p.reset()
	if _, err := p.Present(receipts[512], now); err == nil {
		t.Fatal("retained previous view")
	}
	p.serial = math.MaxUint64
	if _, err := p.Present(foregroundRecord(&p, foregroundAU(1), now), now); err != ErrRetired {
		t.Fatal("present ID wrapped", err)
	}
}

func TestPresentationFreshness(t *testing.T) {
	start := time.Unix(1234, 0)
	var p Presentation
	r := foregroundRecord(&p, foregroundAU(1), start)
	boundary := start.Add(500 * time.Millisecond)
	if _, err := p.Present(r, start.Add(-1)); err == nil {
		t.Fatal("presentation before receipt")
	}
	shown, err := p.Present(r, start.Add(200*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Present(r, boundary.Add(-1)); err == nil {
		t.Fatal("redraw renewed frame")
	}
	if current, err := p.Current(boundary.Add(-1)); err != nil || current != shown {
		t.Fatalf("current %+v %v", current, err)
	}
	for _, at := range []time.Time{boundary, start.Add(1500*time.Millisecond - 1)} {
		if _, err := p.Current(at); err != ErrPresentation {
			t.Fatal("stale", at, err)
		}
	}
	revoked := start.Add(1500 * time.Millisecond)
	if _, err := p.Current(revoked); err != ErrRetired {
		t.Fatal("missed generation deadline", err)
	}
	// A later read-only frame cannot undo revocation without a new view.
	next := foregroundRecord(&p, foregroundAU(2), revoked)
	p.Present(next, revoked)
	if _, err := p.Current(revoked); err != ErrRetired {
		t.Fatal("revived generation")
	}
	p.reset()
	next = foregroundRecord(&p, foregroundAU(3), revoked)
	if _, err := p.Present(next, revoked.Add(500*time.Millisecond)); err == nil {
		t.Fatal("late first display")
	}
}

func foregroundChallenge(t *testing.T, f *ForegroundTracker, at time.Time) inputwire.MobileGuard {
	t.Helper()
	m, err := f.Issue(inputwire.FrameRef{FrameSerial: 10, SourceRevision: 2, DisplayRevision: 3}, at)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestForegroundShownAndUI(t *testing.T) {
	start := time.Unix(1234, 0)
	f := NewForegroundTracker(8)
	m := foregroundChallenge(t, f, start)
	var p Presentation
	au := foregroundAU(1)
	r := foregroundRecord(&p, au, start)
	shown, err := p.Present(r, start)
	if err != nil {
		t.Fatal(err)
	}
	ui := UIObservation{PresentID: shown.PresentID, SourceRevision: 2, DisplayRevision: 3,
		VisibilityEpoch: 4, WindowGeneration: 5, FocusGeneration: 6, CheckedAt: start}
	now := start.Add(100*time.Millisecond - 1)
	reply, err := p.Reply(m, ui, now)
	if err != nil || reply.FrameSerial != au.Tag.Serial || reply.PresentID != shown.PresentID {
		t.Fatalf("reply %+v %v", reply, err)
	}
	if err := f.Accept(reply, au.Tag.Serial, now); err != nil {
		t.Fatal(err)
	}
	if err := f.Accept(reply, au.Tag.Serial, now); err == nil {
		t.Fatal("replay")
	}
	if _, err := p.Reply(m, ui, now.Add(1)); err == nil {
		t.Fatal("100 ms UI sample")
	}
	for _, mutate := range []func(*UIObservation){
		func(u *UIObservation) { u.CheckedAt = now.Add(1) }, func(u *UIObservation) { u.CheckedAt = start.Add(-1) },
		func(u *UIObservation) { u.SourceRevision++ }, func(u *UIObservation) { u.DisplayRevision++ },
		func(u *UIObservation) { u.PresentID++ }, func(u *UIObservation) { u.FocusGeneration = 0 },
	} {
		altered := ui
		mutate(&altered)
		if _, err := p.Reply(m, altered, now); err == nil {
			t.Fatalf("stale observation %+v", altered)
		}
	}
	wrong := m
	wrong.FrameSerial = au.Tag.Serial + 1
	if _, err := p.Reply(wrong, ui, now); err == nil {
		t.Fatal("challenge ahead of shown frame")
	}
	ui.CheckedAt = start.Add(500 * time.Millisecond)
	if _, err := p.Reply(m, ui, ui.CheckedAt); err == nil {
		t.Fatal("fresh UI renewed stale frame")
	}
	for _, mutate := range []func(*media.AccessUnit){
		func(au *media.AccessUnit) { au.Tagged = false },
		func(au *media.AccessUnit) { au.Tag.Proof = [16]byte{} },
		func(au *media.AccessUnit) { au.Tag.Epoch++ },
	} {
		p.reset()
		a := au
		mutate(&a)
		current, err := p.Present(foregroundRecord(&p, a, start), start)
		if err != nil {
			t.Fatal(err)
		}
		ui.PresentID, ui.CheckedAt = current.PresentID, start
		if _, err := p.Reply(m, ui, now); err == nil {
			t.Fatal("answered without matching Go proof")
		}
	}
}

func foregroundResponse(m inputwire.MobileGuard) inputwire.MobileGuard {
	m.Op = inputwire.OpForegroundReply
	m.FrameSerial += m.RequestSeq
	m.PresentID = m.RequestSeq
	m.VisibilityEpoch, m.WindowGeneration, m.FocusGeneration = 4, 5, 6
	return m
}

func TestC3ForegroundExpiry(t *testing.T) {
	now := time.Unix(1234, 0)
	for _, age := range []time.Duration{-1, 2*time.Second - 1, 2 * time.Second} {
		f := NewForegroundTracker(8)
		reply := foregroundResponse(foregroundChallenge(t, f, now))
		err := f.Accept(reply, reply.FrameSerial, now.Add(age))
		if (err == nil) != (age >= 0 && age < 2*time.Second) {
			t.Fatalf("age %v: %v", age, err)
		}
	}
	f := NewForegroundTracker(8)
	first := foregroundChallenge(t, f, now)
	if _, err := f.Issue(first.FrameRef, now.Add(500*time.Millisecond-1)); err == nil {
		t.Fatal("early challenge")
	}
	for i := 1; i <= 20; i++ {
		m := foregroundChallenge(t, f, now.Add(time.Duration(i)*500*time.Millisecond))
		if m.RequestSeq != uint64(i+1) {
			t.Fatal("challenge counter", m.RequestSeq)
		}
	}
	if len(f.pending) != 8 {
		t.Fatal("pending bound", len(f.pending))
	}
	// At the normal cadence expiry reclaims slots before this limit.
	for i := range f.pending {
		f.pending[i] = pendingChallenge{message: first, at: now.Add(10 * time.Second)}
	}
	if _, err := f.Issue(first.FrameRef, now.Add(11*time.Second)); err == nil {
		t.Fatal("overwrote live challenge")
	}
	f.seq = math.MaxUint64
	if _, err := f.Issue(first.FrameRef, now.Add(14*time.Second)); err != ErrRetired {
		t.Fatal("wrapped challenge counter", err)
	}
}

func TestForegroundContinuity(t *testing.T) {
	now := time.Unix(1234, 0)
	for _, mutate := range []func(*inputwire.MobileGuard){
		func(m *inputwire.MobileGuard) { m.FocusGeneration++ }, func(m *inputwire.MobileGuard) { m.WindowGeneration++ },
		func(m *inputwire.MobileGuard) { m.VisibilityEpoch++ }, func(m *inputwire.MobileGuard) { m.SourceRevision++ },
		func(m *inputwire.MobileGuard) { m.DisplayRevision++ }, func(m *inputwire.MobileGuard) { m.PresentID-- },
		func(m *inputwire.MobileGuard) { m.FrameSerial-- }, func(m *inputwire.MobileGuard) { m.InputEpoch++ },
	} {
		f := NewForegroundTracker(8)
		a := foregroundResponse(foregroundChallenge(t, f, now))
		if err := f.Accept(a, a.FrameSerial, now); err != nil {
			t.Fatal(err)
		}
		b := foregroundResponse(foregroundChallenge(t, f, now.Add(time.Second)))
		mutate(&b)
		if err := f.Accept(b, b.FrameSerial, now.Add(time.Second)); err == nil {
			t.Fatalf("discontinuous reply %+v", b)
		}
	}
	f := NewForegroundTracker(8)
	m := foregroundResponse(foregroundChallenge(t, f, now))
	if err := f.Accept(m, m.FrameSerial-1, now); err == nil {
		t.Fatal("missing prior Presented")
	}
}

func TestForegroundSingleConsumer(t *testing.T) {
	now := time.Unix(1234, 0)
	f := NewForegroundTracker(8)
	reply := foregroundResponse(foregroundChallenge(t, f, now))
	var wg sync.WaitGroup
	accepted := make(chan struct{}, 16)
	for range cap(accepted) {
		wg.Go(func() {
			if f.Accept(reply, reply.FrameSerial, now) == nil {
				accepted <- struct{}{}
			}
		})
	}
	wg.Wait()
	if len(accepted) != 1 {
		t.Fatal("successful concurrent replies", len(accepted))
	}
}
