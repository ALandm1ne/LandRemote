package winaudio

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Drive the production owner and gain/route checks without a hardware endpoint.
type playbackTest struct {
	mockControl
	current  atomic.Pointer[PlaybackAuthorization]
	reprimes atomic.Uint32
}

func (x *playbackTest) start(t *testing.T) *RenderSink {
	t.Helper()
	a := &PlaybackAuthorization{Revision: 1, Barrier: 1, MediaEpoch: 1, RouteSeq: 1, RequestedID: "headphones", MediaAllowed: true, SessionAllowed: true, PreferenceVerified: true, Volume: 100}
	x.current.Store(a)
	if x.open == nil {
		x.open = func(id string) (*renderDevice, error) { return new(mockOutput).device(id, 48000, 2, 960), nil }
	}
	opts := RoutedRenderOptions{
		Initial:       RouteIntent{Seq: 1, DeviceID: a.RequestedID},
		Authorization: x.current.Load,
		PullFrame: func(dst []float32, expected *PlaybackAuthorization) PulledFrame {
			x.hit("pull")
			for i := range dst {
				dst[i] = float32(expected.Revision) * .1
			}
			frame := PulledFrame{Identity: FrameIdentity{Revision: expected.Revision, Barrier: expected.Barrier, MediaEpoch: expected.MediaEpoch, RouteSeq: expected.RouteSeq}, HavePCM: true, Kind: FrameDecoded}
			x.hit("unlock")
			return frame
		},
		Reprime: func(epoch, barrier uint64) bool {
			x.hit("reprime")
			a := x.current.Load()
			if a.MediaEpoch != epoch || a.Barrier != barrier {
				return false
			}
			x.reprimes.Add(1)
			return true
		},
	}
	s, err := startRender(t.Context(), opts, nil, nil, x.create)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func (x *playbackTest) change(t *testing.T, s *RenderSink, change func(*PlaybackAuthorization)) uint64 {
	t.Helper()
	old := x.current.Load()
	a := *old
	change(&a)
	a.Revision++
	a.Barrier++
	if err := s.InvalidateAuthorization(a.Revision, a.Closing); err != nil {
		t.Fatal(err)
	}
	if x.revision.Load() != a.Revision || x.current.Load() != old {
		t.Fatal("native fence must precede publication")
	}
	x.current.Store(&a)
	if err := s.NotifyAuthorization(a.Revision, a.Barrier); err != nil {
		t.Fatal(err)
	}
	if a.RouteSeq != old.RouteSeq {
		if err := s.RequestRoute(RouteIntent{Seq: a.RouteSeq, DeviceID: a.RequestedID, Force: a.RequestedID == old.RequestedID}); err != nil {
			t.Fatal(err)
		}
	}
	return a.Revision
}

func TestPlaybackAuthorizationSnapshot(t *testing.T) {
	x := new(playbackTest)
	s := x.start(t)
	old := x.current.Load()
	waitRoute(t, s, func(r RouteSnapshot) bool { return r.Phase == RoutePlaying })
	if err := s.SetOutputDevice("speakers"); !errors.Is(err, ErrRouteManaged) {
		t.Fatal(err)
	}
	if err := s.RequestRoute(RouteIntent{Seq: 1, DeviceID: "speakers"}); !errors.Is(err, ErrStaleRoute) {
		t.Fatal(err)
	}
	x.change(t, s, func(a *PlaybackAuthorization) { a.Muted = true })
	rev := x.change(t, s, func(a *PlaybackAuthorization) { a.Muted = false; a.MediaEpoch++ })
	r := waitRoute(t, s, func(r RouteSnapshot) bool { return r.AppliedRevision == rev })
	if r.Revision != rev || old.Muted || old.Revision != 1 || old.MediaEpoch != 1 || x.reprimes.Load() == 0 {
		t.Fatal(old, r)
	}
	if err := s.NotifyAuthorization(1, 1); !errors.Is(err, ErrStaleAuthorization) {
		t.Fatal(err)
	}
	for _, deny := range []func(*PlaybackAuthorization){
		func(a *PlaybackAuthorization) { a.Muted = true },
		func(a *PlaybackAuthorization) { a.Volume = 0 },
		func(a *PlaybackAuthorization) { a.MediaAllowed = false },
		func(a *PlaybackAuthorization) { a.SessionAllowed = false },
		func(a *PlaybackAuthorization) { a.PreferenceVerified = false },
		func(a *PlaybackAuthorization) { a.Closing = true },
	} {
		a := *old
		deny(&a)
		if a.audible() {
			t.Fatalf("allowed %+v", a)
		}
	}
}

func TestAuthorizationRevokeAtEveryPausePoint(t *testing.T) {
	for _, point := range []string{"resolve", "prepare", "prime", "start", "probe", "padding", "pull", "unlock", "write", "release", "close", "reprime"} {
		t.Run(point, func(t *testing.T) {
			for _, op := range []string{"mute", "zero", "force", "device", "session", "preference", "epoch", "close"} {
				t.Run(op, func(t *testing.T) {
					x := new(playbackTest)
					var out mockOutput
					x.open = func(id string) (*renderDevice, error) {
						if out.control == nil {
							return out.device(id, 48000, 2, 960), nil
						}
						return new(mockOutput).device(id, 48000, 2, 960), nil
					}
					hit, resume := make(chan struct{}), make(chan struct{})
					var once sync.Once
					x.hook = func(at string) {
						if point == at {
							once.Do(func() { close(hit); <-resume })
						}
					}
					s := x.start(t)
					var release sync.Once
					unblock := func() { release.Do(func() { close(resume) }) }
					defer unblock()
					if point == "close" || point == "reprime" {
						waitRoute(t, s, func(r RouteSnapshot) bool { return r.Phase == RoutePlaying })
						x.change(t, s, func(a *PlaybackAuthorization) { a.RouteSeq++ })
					}
					select {
					case <-hit:
					case <-time.After(2 * time.Second):
						t.Fatal("owner missed pause point")
					}
					before := out.writes.Load()
					rev := x.change(t, s, func(a *PlaybackAuthorization) {
						switch op {
						case "mute":
							a.Muted = true
						case "zero":
							a.Volume = 0
						case "force":
							a.RouteSeq++
						case "device":
							a.RouteSeq++
							a.RequestedID = "other"
						case "session":
							a.SessionAllowed = false
						case "preference":
							a.PreferenceVerified = false
						case "epoch":
							a.MediaAllowed = false
							a.MediaEpoch++
						case "close":
							a.Closing = true
						}
					})
					if snap := s.RouteSnapshot(); snap.Revision != rev || snap.AppliedRevision >= rev {
						t.Fatalf("premature acknowledgement %+v", snap)
					}
					unblock()
					waitRoute(t, s, func(r RouteSnapshot) bool { return r.AppliedRevision >= rev })
					if err := s.Close(); err != nil {
						t.Fatal(err)
					}
					// Only a ReleaseBuffer already in progress can complete an old write.
					if point == "release" {
						before++
					}
					if got := out.writes.Load(); got != before {
						t.Fatalf("unexpected real submissions %d, want %d", got, before)
					}
				})
			}
		})
	}
}

func TestRouteCloseKeepsOwnership(t *testing.T) {
	x := new(playbackTest)
	started, release := make(chan struct{}), make(chan struct{})
	x.hook = func(at string) {
		if at == "unregister" {
			close(started)
			<-release
		}
	}
	s := x.start(t)
	waitRoute(t, s, func(r RouteSnapshot) bool { return r.Phase == RoutePlaying })
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := s.CloseContext(ctx)
	<-started
	defer close(release)
	if !errors.Is(err, context.Canceled) || !x.stopped.Load() || isolatedOwner.Load() != s {
		t.Fatal("unfinished disposal lost owner", err)
	}
	select {
	case <-s.Done():
		t.Fatal("premature Done")
	default:
	}
	if err = s.RequestRoute(RouteIntent{Seq: 2}); !errors.Is(err, ErrRenderClosed) {
		t.Fatal(err)
	}
}

func TestRouteStartupTimeoutNoPCM(t *testing.T) {
	x := new(playbackTest)
	out := &mockOutput{frozen: true}
	x.open = func(id string) (*renderDevice, error) { return out.device(id, 48000, 2, 960), nil }
	s := x.start(t)
	waitRoute(t, s, func(r RouteSnapshot) bool { return r.Reason == ReasonStartupTimeout })
	_ = s.Close()
	if s.Stats().FramesPulled != 0 || out.submitted != 480 || out.closed != 1 {
		t.Fatal(s.Stats(), out.submitted, out.closed)
	}
}

func TestRouteDebounceAndBudget(t *testing.T) {
	var d routeDebounce
	at := time.Unix(1, 0)
	for _, ms := range []int{0, 119, 120, 159} {
		if d.stable("A", at.Add(time.Duration(ms)*time.Millisecond)) {
			t.Fatal("early default", ms)
		}
	}
	if !d.stable("A", at.Add(160*time.Millisecond)) {
		t.Fatal("never verified")
	}
	for ms := 0; ms <= 400; ms += 100 {
		id := []string{"A", "B"}[ms/100%2]
		if d.stable(id, at.Add(time.Duration(ms)*time.Millisecond)) {
			t.Fatal("unstable default")
		}
	}
	if d.stable("A", at.Add(450*time.Millisecond)) || !d.stable("A", at.Add(490*time.Millisecond)) {
		t.Fatal("notification storm exceeded debounce and verification deadlines")
	}
	for _, tc := range []struct {
		a     openAttempt
		limit int
		span  time.Duration
	}{
		{openAttempt{}, 60, time.Minute},
		{openAttempt{retry: true}, 8, time.Minute},
		{openAttempt{stall: true}, 3, 10 * time.Second},
		{openAttempt{force: true}, 1, time.Second},
	} {
		var b openBudget
		tc.a.at = at
		for range tc.limit {
			if !b.reserve(tc.a) {
				t.Fatal("premature rejection", tc)
			}
		}
		tc.a.at = at.Add(tc.span - time.Nanosecond)
		if b.reserve(tc.a) {
			t.Fatal("unbounded attempts", tc)
		}
		tc.a.at = at.Add(tc.span)
		if !b.reserve(tc.a) {
			t.Fatal("budget did not recover", tc)
		}
	}
}

func TestRouteFollowDefaultAndForce(t *testing.T) {
	x := new(playbackTest)
	var target atomic.Value
	target.Store("console-A")
	x.lookup = func(id string) (string, error) {
		if id == "" {
			return target.Load().(string), nil
		}
		return id, nil
	}
	s := x.start(t)
	waitRoute(t, s, func(r RouteSnapshot) bool { return r.Generation == 1 })
	x.change(t, s, func(a *PlaybackAuthorization) { a.RequestedID = ""; a.RouteSeq++ })
	waitRoute(t, s, func(r RouteSnapshot) bool { return r.ActiveID == "console-A" })
	// A lost notification must be discovered by audit alone.
	target.Store("console-B")
	r := waitRoute(t, s, func(r RouteSnapshot) bool { return r.Debouncing })
	if r.ActiveID != "" || r.Generation != 2 {
		t.Fatal(r)
	}
	for range 20 {
		x.seq.Add(1)
	}
	r = waitRoute(t, s, func(r RouteSnapshot) bool { return r.ActiveID == "console-B" })
	if r.Generation != 3 || r.Switches != 2 || r.WatchGeneration != 1 || r.Fallbacks != 0 {
		t.Fatal(r)
	}
	x.change(t, s, func(a *PlaybackAuthorization) { a.RouteSeq++ })
	r = waitRoute(t, s, func(r RouteSnapshot) bool { return r.Generation == 4 })
	if r.Opens != 4 || r.Switches != 2 || r.WatchGeneration != 1 {
		t.Fatal(r)
	}
}
