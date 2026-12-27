package winaudio

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"landremote/internal/audio"
)

func (m *mockOutput) stopReset() error {
	m.control.hit("stopReset")
	m.started = false
	m.queued = 0
	return nil
}

func TestQueueTelemetryTypedNil(t *testing.T) {
	var s RenderSink
	var j *audio.JitterBuffer
	s.SetJitterBuffer(audio.NewJitterBuffer(audio.JitterConfig{}))
	if s.Telemetry().TargetMs != 60 {
		t.Fatal("queue absent")
	}
	s.SetQueueTelemetry(j, 0, 0)
	if s.Telemetry().TargetMs != 0 {
		t.Fatal("typed nil retained queue")
	}
	if err := s.BindPlayout(t.Context(), PlayoutBinding{1, 1, j}); !errors.Is(err, ErrStaleAuthorization) {
		t.Fatal("typed nil grant", err)
	}
}

// Run the actual owner with a queue that transfers decoded blocks into the
// prefetch ledger. Device writes are deliberately smaller than an Opus block.
func TestBoundOwnerConsumesPrefetchOnce(t *testing.T) {
	j := audio.NewJitterBuffer(audio.JitterConfig{})
	var control mockControl
	var d mockOutput
	control.open = func(id string) (*renderDevice, error) { return d.device(id, 48000, 2, 240), nil }
	var pulls atomic.Int32
	var once sync.Once
	reached, resume := make(chan struct{}), make(chan struct{})
	fed := make(chan struct{})
	control.hook = func(stage string) {
		if stage == "release" && pulls.Load() == 2 {
			once.Do(func() { close(reached); <-resume })
		}
	}
	var current atomic.Pointer[PlaybackAuthorization]
	current.Store(&PlaybackAuthorization{Revision: 1, Barrier: 1, RouteSeq: 1, SessionAllowed: true, PreferenceVerified: true, Volume: 100})
	opts := RoutedRenderOptions{
		Initial:       RouteIntent{Seq: 1},
		Authorization: current.Load,
		Reprime:       func(uint64, uint64) bool { j.Reprime(); return true },
		PullFrame: func(dst []float32, a *PlaybackAuthorization) PulledFrame {
			// Hold the first scheduled pull until all ten arrivals are visible.
			select {
			case <-fed:
			case <-t.Context().Done():
				return PulledFrame{}
			}
			pulls.Add(1)
			_, action := j.PopForRender()
			j.FinishDecode(action == audio.PopDecode)
			for i := range dst {
				dst[i] = .25
			}
			return PulledFrame{HavePCM: true, Kind: FrameDecoded, Identity: FrameIdentity{MediaEpoch: a.MediaEpoch, Revision: a.Revision, Barrier: a.Barrier, RouteSeq: a.RouteSeq}}
		},
	}
	s, err := startRender(t.Context(), opts, nil, nil, control.create)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.RequirePlayoutBinding()
	a := *current.Load()
	a.MediaEpoch, a.Revision, a.Barrier, a.MediaAllowed = 1, 2, 2, true
	if err := s.InvalidateAuthorization(2, false); err != nil {
		t.Fatal(err)
	}
	current.Store(&a)
	if err := s.NotifyAuthorization(2, 2); err != nil {
		t.Fatal(err)
	}
	if err := s.BindPlayout(t.Context(), PlayoutBinding{1, 1, j}); err != nil {
		t.Fatal(err)
	}
	for seq := range 10 {
		j.Push(audio.Packet{Seq: uint16(seq), Payload: []byte{1}})
	}
	close(fed)
	select {
	case <-reached:
	case <-time.After(2 * time.Second):
		close(resume)
		t.Fatal("second block never reached device")
	}
	st, tele := s.PlayoutStatus(), s.Telemetry()
	close(resume)
	// At +100 ppm the second block enters the FIR and still has 48
	// unallocated frames. Four split writes did not advance four cycles.
	if !st.Bound || st.LastSubmit.IsZero() || st.EndpointGeneration != 1 || tele.DriftPPM != 100 || tele.BufferedMs != 160 {
		t.Fatal(st, tele)
	}
	if err := s.RevokePlayout(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if j.Telemetry().DriftPPM != 0 || s.PlayoutStatus().Bound {
		t.Fatal("drift survived revoke")
	}
}

func TestBindWhileRouteIntentPending(t *testing.T) {
	var x playbackTest
	s := x.start(t)
	waitRoute(t, s, func(r RouteSnapshot) bool { return r.Phase == RoutePlaying })
	// The controller publishes the grant before the output worker delivers
	// its matching intent. A valid receiver must survive this interval.
	a := *x.current.Load()
	a.RouteSeq, a.Revision, a.Barrier, a.RequestedID = 2, 2, 2, "speakers"
	if err := s.InvalidateAuthorization(a.Revision, false); err != nil {
		t.Fatal(err)
	}
	x.current.Store(&a)
	if err := s.NotifyAuthorization(a.Revision, a.Barrier); err != nil {
		t.Fatal(err)
	}
	j := audio.NewJitterBuffer(audio.JitterConfig{})
	if err := s.BindPlayout(t.Context(), PlayoutBinding{1, 1, j}); err != nil {
		t.Fatal(err)
	}
	count := x.reprimes.Load()
	if count == 0 || !s.PlayoutStatus().Bound || s.RouteSnapshot().AppliedRevision == a.Revision {
		t.Fatal("binding must clear history without acknowledging the pending route")
	}
	if err := s.RequestRoute(RouteIntent{Seq: a.RouteSeq, DeviceID: a.RequestedID}); err != nil {
		t.Fatal(err)
	}
	waitRoute(t, s, func(r RouteSnapshot) bool {
		return r.AppliedRevision == a.Revision && r.ActiveID == a.RequestedID && r.Phase == RoutePlaying
	})
	if !s.PlayoutStatus().Bound || x.reprimes.Load() != count {
		t.Fatal("matching route discarded the newly bound receiver or its first packets")
	}
}

func TestRevokeDuringAgainAndReopen(t *testing.T) {
	for _, stage := range []string{"write", "release", "again", "reopen", "stopReset", "no-output"} {
		t.Run(stage, func(t *testing.T) {
			var x playbackTest
			var armed atomic.Bool
			var writes, resets atomic.Int32
			var first mockOutput
			var once, release sync.Once
			hit, resume := make(chan struct{}), make(chan struct{})
			unblock := func() { release.Do(func() { close(resume) }) }
			pause := func() { once.Do(func() { close(hit); <-resume }) }
			defer unblock()
			x.open = func(id string) (*renderDevice, error) {
				if stage == "no-output" {
					return nil, ErrOutputDeviceUnavailable
				}
				if first.control == nil {
					return first.device(id, 48000, 2, 480), nil
				}
				if stage == "reopen" {
					pause()
				}
				return new(mockOutput).device(id, 44100, 2, 960), nil
			}
			x.hook = func(at string) {
				if !armed.Load() {
					return
				}
				switch at {
				case "write":
					if stage == "again" {
						if first.writeErr == errAgain {
							pause()
						}
						first.writeErr = errAgain
					}
					if stage == "reopen" {
						first.writeErr = errChanged
					}
				case "release":
					writes.Add(1)
				case "stopReset":
					resets.Add(1)
				}
				if stage == at {
					pause()
				}
			}
			s := x.start(t)
			j := audio.NewJitterBuffer(audio.JitterConfig{})
			if err := s.BindPlayout(t.Context(), PlayoutBinding{1, 10, j}); err != nil {
				t.Fatal(err)
			}
			s.SetJitterBuffer(nil)
			if !s.PlayoutStatus().Bound || s.Telemetry().TargetMs != 60 {
				t.Fatal("compatibility API displaced binding")
			}
			armed.Store(true)
			if stage == "no-output" {
				waitRoute(t, s, func(r RouteSnapshot) bool { return r.Phase == RouteWaiting })
			} else if stage == "stopReset" {
				waitRoute(t, s, func(r RouteSnapshot) bool { return r.Phase == RoutePlaying })
			} else {
				select {
				case <-hit:
				case <-time.After(2 * time.Second):
					t.Fatal("missing hold point")
				}
			}
			ack := make(chan error, 1)
			go func() { ack <- s.RevokePlayout(t.Context(), 10) }()
			if stage != "no-output" {
				select {
				case <-hit:
				case <-time.After(time.Second):
					t.Fatal("missing stop")
				}
				until := time.Now().Add(time.Second)
				for s.PlayoutStatus().Bound && time.Now().Before(until) {
					time.Sleep(time.Millisecond)
				}
				if s.PlayoutStatus().Bound || s.Telemetry().TargetMs != 0 {
					t.Fatal("old queue visible during revoke")
				}
				select {
				case err := <-ack:
					t.Fatal("premature ACK", err)
				default:
				}
				unblock()
			}
			if err := <-ack; err != nil {
				t.Fatal(err)
			}
			before := writes.Load()
			if stage != "no-output" && resets.Load() == 0 {
				t.Fatal("missing Stop/Reset")
			}
			if err := s.BindPlayout(t.Context(), PlayoutBinding{1, 10, j}); !errors.Is(err, ErrStaleAuthorization) {
				t.Fatal("stale bind", err)
			}
			time.Sleep(3 * pollInterval)
			if writes.Load() != before || s.PlayoutStatus().Bound {
				t.Fatal("post-ACK submission")
			}
			if err := s.BindPlayout(t.Context(), PlayoutBinding{1, 11, j}); err != nil {
				t.Fatal(err)
			}
			if err := s.RevokePlayout(t.Context(), 10); !errors.Is(err, ErrStaleAuthorization) || !s.PlayoutStatus().Bound {
				t.Fatal("late revoke", err)
			}
		})
	}
}

func TestPlayoutTimeoutSealsOwner(t *testing.T) {
	var x playbackTest
	var armed atomic.Bool
	hit, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	x.hook = func(point string) {
		if armed.Load() && point == "write" {
			once.Do(func() { close(hit); <-resume })
		}
	}
	s := x.start(t)
	defer close(resume)
	b := PlayoutBinding{1, 1, audio.NewJitterBuffer(audio.JitterConfig{})}
	if err := s.BindPlayout(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	armed.Store(true)
	select {
	case <-hit:
	case <-time.After(time.Second):
		t.Fatal("write timeout")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := s.RevokePlayout(ctx, 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	b.Generation++
	if err := s.BindPlayout(t.Context(), b); !errors.Is(err, ErrRenderClosed) || !s.closing.Load() || isolatedOwner.Load() != s {
		t.Fatal("reused sealed sink", err)
	}
}
