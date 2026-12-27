//go:build windows && cgo

package main

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"landremote/internal/audio"
	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"landremote/internal/rendezvous"
	"landremote/internal/winaudio"
	"landremote/internal/winmedia"
)

type audioPacketTrace struct {
	rtp.Packetizer
	packets []*rtp.Packet
}

func (tr *audioPacketTrace) Packetize(payload []byte, samples uint32) []*rtp.Packet {
	packets := tr.Packetizer.Packetize(payload, samples)
	tr.packets = append(tr.packets, packets...)
	return packets
}

func TestPairedAudioQtRefreshAfterSignedTimeout(t *testing.T) {
	t.Run("muted", func(t *testing.T) { testAudioReplacement(t, true) })
	t.Run("playing", func(t *testing.T) { testAudioReplacement(t, false) })
}

func testAudioReplacement(t *testing.T, initiallyMuted bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	first, expire := context.WithCancel(ctx)
	defer expire()
	host, _ := rendezvous.NewEphemeralIdentity()
	viewer, _ := rendezvous.NewEphemeralIdentity()
	hs, vs := pairStores(t, host, viewer)
	hc, vc := &workbenchTestSignal{testSignal: newTestSignal()}, newTestSignal()
	hc.out, vc.out = vc.in, hc.in
	// The first host signs a reservation timeout. The same controller
	// must negotiate a fresh READY with the replacement video-only host.
	hc.send = func(to string, e rendezvous.Envelope) error {
		if e.Kind == rendezvous.KindBye && first.Err() != nil && ctx.Err() == nil {
			var err error
			e, err = rendezvous.SignEnvelope(host, to, e.Kind, e.SessionID, e.Epoch, 0, rendezvous.ByePayload{Reason: rendezvous.ByeReconnectTimeout}, time.Now())
			if err != nil {
				t.Error(err)
				return err
			}
		}
		return hc.testSignal.SendRelay(to, e)
	}
	ep := loopEndpoint(t)
	sample := func(context.Context) (endpoint, error) { return ep, nil }
	hostCfg := PairedVideoHostConfig{
		AudioPolicy: newTestHostAudioPolicy(),
		Identity:    host, Store: hs, Client: hc, AllowLoopback: true,
		NewPeer: loopbackVideoPeerFactory(), SampleEndpoint: sample,
		Source: "pattern", Fixture: &videoFixture{}, Policy: tempPolicy(t),
		RunSource: func(c context.Context, _ string, _ *atomic.Bool, _ func(winmedia.Sample) error, _ winmedia.LogFunc, _ winmedia.SourceControl) error {
			<-c.Done()
			return c.Err()
		},
		AudioCapture: func(c context.Context, _ winaudio.LogFunc, emit func([]float32, bool) error) error {
			var tone [audio.FrameFloats]float32
			for i := range tone {
				tone[i] = float32(.3 * math.Cos(2*math.Pi*500*float64(i/2)/audio.SampleRate))
			}
			tick := time.NewTicker(audio.FrameDuration)
			defer tick.Stop()
			for {
				select {
				case <-c.Done():
					return c.Err()
				case <-tick.C:
					if err := emit(tone[:], false); err != nil {
						return err
					}
				}
			}
		},
	}
	p := newQtViewerPipe(nil, qtViewerSession{DeviceID: host.DeviceID, ReadOnly: true})
	var muted atomic.Bool
	muted.Store(initiallyMuted)
	var pull func([]float32) bool
	var peer *webrtc.PeerConnection
	states := make(chan qtSessionMsg, 8)
	publish := func() {
		p.mu.Lock()
		state := p.state
		p.mu.Unlock()
		if state.Phase == "connected" && (peer == nil || state.AudioAvailable != pairedAudioAvailable(peer)) {
			t.Error("Qt audio capability disagrees with the verified peer")
		}
		states <- state
	}
	cfg := PairedVideoControllerConfig{
		Identity: viewer, Store: vs, Client: vc, PeerID: host.DeviceID, AllowLoopback: true,
		NewPeer: loopbackVideoPeerFactory(), SampleEndpoint: sample, AudioMuted: &muted,
		AudioRender: func(_ context.Context, _ winaudio.LogFunc, read func([]float32) bool) (*winaudio.RenderSink, error) {
			pull = read
			return nil, nil
		},
		OnEpochPeer: func(_ uint64, pc *webrtc.PeerConnection) { peer = pc },
		OnConnected: func(uint64, videoPath, string) { publish() },
		OnTearDown:  func(string) { publish() },
	}
	p.configure(&cfg, t.TempDir())
	done := make(chan error, 2)
	go func() {
		if err := RunPairedVideoHost(first, hostCfg); err != nil || ctx.Err() != nil {
			done <- err
			return
		}
		hostCfg.Client, hostCfg.DisableAudio = hc.testSignal, true
		done <- RunPairedVideoHost(ctx, hostCfg)
	}()
	go func() { done <- RunPairedVideoController(ctx, cfg) }()
	defer func() {
		cancel()
		for range 2 {
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
	}()
	check := func(phase string, available bool) {
		t.Helper()
		s := displayAwait(t, ctx, states, phase)
		if s.Phase != phase || s.AudioAvailable != available || s.AudioMuted != initiallyMuted || muted.Load() != initiallyMuted {
			t.Fatalf("phase=%q audio=%t muted=%t, want %q audio=%t and preserved mute", s.Phase, s.AudioAvailable, s.AudioMuted, phase, available)
		}
	}
	check("connected", true)
	var pcm [audio.FrameFloats]float32
	if !initiallyMuted {
		// Prove that the injected render clock received real audio and leave
		// the queued tail in place when the host withdraws audio capability.
		for !pull(pcm[:]) || audio.IsSilent(pcm[:]) {
			select {
			case <-ctx.Done():
				t.Fatal("no real audio before replacement")
			case <-time.After(audio.FrameDuration):
			}
		}
	}
	expire()
	check("reconnecting", false)
	check("connected", false)
	for range 8 {
		if pull(pcm[:]) || !audio.IsSilent(pcm[:]) {
			t.Fatal("old media reached the video-only replacement")
		}
	}
}

func TestPairedAudioSilenceTimestamps(t *testing.T) {
	track, err := newAudioTrack()
	if err != nil {
		t.Fatal(err)
	}
	bindTestAudioTrack(t, track)
	trace := &audioPacketTrace{Packetizer: track.packets}
	track.packets = trace
	// Exercise packetization deterministically without simulating a
	// four-second burst into the real-time capture queue.
	sender := newEpochAudioSender(t.Context(), 1)
	defer sender.revoke()
	encoder, err := audio.NewEncoder(audio.DefaultBitrate)
	if err != nil {
		t.Fatal(err)
	}
	writer := epochAudioWriter{sender: sender, track: track, encoder: encoder}
	for frame := 1; frame <= 206; frame++ {
		if err := writer.send(&epochAudioItem{Generation: 1, Silent: frame != 205, queuedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	want := []uint32{1, 2, 3, 4, 5, 205, 206}
	if len(trace.packets) != len(want) {
		t.Fatalf("sent %d packets, want %d", len(trace.packets), len(want))
	}
	first := trace.packets[0]
	for i, frame := range want {
		p := trace.packets[i]
		if p.Timestamp-first.Timestamp != (frame-1)*audio.FrameSamples || p.SequenceNumber-first.SequenceNumber != uint16(i) {
			t.Fatalf("wrong RTP clock or sequence at captured frame %d", frame)
		}
	}
}

func authorizeTestPlayout(t *testing.T, p *pairedPlayout) mediaReadToken {
	t.Helper()
	p.control.route(outputRequest{seq: 1})
	p.control.setSession(true)
	token := p.beginEpoch(1)
	if !p.control.authorize(token, true) {
		t.Fatal("failed test authorization")
	}
	return token
}

func TestProductionBindsCurrentQueue(t *testing.T) {
	p := pairedPlayout{control: newAudioControl(nil), jitter: audio.NewJitterBuffer(audio.JitterConfig{})}
	sink := new(winaudio.RenderSink)
	var pull func([]float32) bool
	p.open(t.Context(), func(_ context.Context, _ winaudio.LogFunc, f func([]float32) bool) (*winaudio.RenderSink, error) {
		pull = f
		return sink, nil
	}, func(msg string) { t.Error(msg) })
	defer p.close()
	p.control.route(outputRequest{seq: 1})
	token := p.beginEpoch(1)
	if sink.Telemetry().TargetMs != 0 || sink.PlayoutStatus().Bound {
		t.Fatal("queue visible before verified receiver")
	}
	if !p.bind(t.Context(), token) {
		t.Fatal("initial bind")
	}
	// A callback-driven output consumes the real queue and samples the same
	// telemetry as the render owner. Its local clock is deterministic.
	r, err := audio.NewSincResampler(audio.ResampleConfig{SrcRate: 48000, DstRate: 48000, SrcLayout: audio.StereoFLFR, DstLayout: audio.StereoFLFR})
	if err != nil {
		t.Fatal(err)
	}
	var frame, out [audio.FrameFloats]float32
	played := 0
	for seq := range 108 {
		if !p.push(t.Context(), token, p.boundary.Load(), audio.Packet{Seq: uint16(seq), Payload: []byte{0xf8, 0xff, 0xfe}}) {
			t.Fatal("push")
		}
		if seq < 8 {
			continue
		}
		pull(frame[:])
		r.SetDriftPPM(sink.Telemetry().DriftPPM)
		result, err := r.Process(frame[:], out[:])
		if err != nil {
			t.Fatal(err)
		}
		played += result.ProducedFrames
	}
	if got := sink.Telemetry(); got.DriftPPM <= 0 || got.BufferedMs != 160 || got != p.jitter.Telemetry() || played >= 96000 || played < 95040 {
		t.Fatal(got, played)
	}
	p.revoke(token)
	if sink.PlayoutStatus().Bound || sink.Telemetry().DriftPPM != 0 || p.push(t.Context(), token, p.boundary.Load(), audio.Packet{}) {
		t.Fatal("old receiver still active")
	}
	next := p.beginEpoch(2)
	if !p.bind(t.Context(), next) || sink.PlayoutStatus().Generation != 2 || sink.Telemetry().BufferedMs != 0 {
		t.Fatal("replacement")
	}
	p.revoke(token)
	if !sink.PlayoutStatus().Bound || sink.Telemetry().TargetMs != 60 {
		t.Fatal("late revoke crossed generation")
	}
}

func TestRevokeWithoutReceiver(t *testing.T) {
	p := pairedPlayout{control: newAudioControl(nil), jitter: audio.NewJitterBuffer(audio.JitterConfig{})}
	sink := new(winaudio.RenderSink)
	p.open(t.Context(), func(context.Context, winaudio.LogFunc, func([]float32) bool) (*winaudio.RenderSink, error) {
		return sink, nil
	}, func(msg string) { t.Error(msg) })
	defer p.close()
	p.control.route(outputRequest{seq: 1})
	first := p.beginEpoch(1)
	if !p.bind(t.Context(), first) {
		t.Fatal("grant")
	}
	second := p.beginEpoch(2)
	if sink.PlayoutStatus().Bound || p.bind(t.Context(), first) {
		t.Fatal("retained old receiver")
	}
	p.revoke(second)
	if p.control.current.Load().MediaEpoch != 0 || p.bind(t.Context(), second) || p.AudioHealth(time.Now()).PlayoutHealthy {
		t.Fatal("no-track epoch survived teardown")
	}
	if err := sink.BindPlayout(t.Context(), winaudio.PlayoutBinding{Epoch: 2, Generation: 2, Queue: p.jitter}); !errors.Is(err, winaudio.ErrStaleAuthorization) {
		t.Fatal("missing owner barrier", err)
	}
}

type pausedAudioReader struct{ interrupted chan struct{} }

func (r pausedAudioReader) SetReadDeadline(time.Time) error {
	close(r.interrupted)
	return nil
}

func TestRevokeDuringAgainAndReopen(t *testing.T) {
	p := pairedPlayout{control: newAudioControl(nil), jitter: audio.NewJitterBuffer(audio.JitterConfig{})}
	s := new(winaudio.RenderSink)
	p.open(t.Context(), func(context.Context, winaudio.LogFunc, func([]float32) bool) (*winaudio.RenderSink, error) {
		return s, nil
	}, func(msg string) { t.Error(msg) })
	defer p.close()
	p.control.route(outputRequest{seq: 1})
	first := p.beginEpoch(1)
	if !p.bind(t.Context(), first) {
		t.Fatal("initial grant")
	}
	// Hold the receiver while the output has a borrowed old frame to retry.
	// The owner tests exercise the corresponding WASAPI write and reopen.
	a := p.control.current.Load()
	reader := pausedAudioReader{make(chan struct{})}
	done := make(chan struct{})
	p.reader, p.readerDone = reader, done
	ack := make(chan struct{})
	go func() { p.revoke(first); close(ack) }()
	select {
	case <-reader.interrupted:
	case <-time.After(time.Second):
		t.Fatal("reader not interrupted")
	}
	select {
	case <-ack:
		t.Fatal("ACK preceded reader stop")
	default:
	}
	if p.push(t.Context(), first, p.boundary.Load(), audio.Packet{Seq: 1, Payload: []byte{1}}) || p.AudioHealth(time.Now()).ReceiverBound {
		t.Fatal("in-flight reader could still publish")
	}
	close(done)
	select {
	case <-ack:
	case <-time.After(time.Second):
		t.Fatal("no revoke ACK")
	}
	second := p.beginEpoch(2)
	if !p.bind(t.Context(), second) {
		t.Fatal("replacement")
	}
	var dst [audio.FrameFloats]float32
	dst[0] = 1
	if frame := p.pullFrame(dst[:], a); frame.HavePCM || !audio.IsExactSilence(dst[:]) || s.PlayoutStatus().Generation != 2 {
		t.Fatal("old retry crossed reopen")
	}
}

func TestPairedAudioPlayoutResetAndMute(t *testing.T) {
	p := pairedPlayout{jitter: audio.NewJitterBuffer(audio.JitterConfig{TargetFrames: 1}), control: newAudioControl(nil)}
	device := new(winaudio.RenderSink)
	p.control.setMuted(true)
	p.open(context.Background(), func(context.Context, winaudio.LogFunc, func([]float32) bool) (*winaudio.RenderSink, error) {
		return device, nil
	}, func(s string) { t.Fatal(s) })
	token := authorizeTestPlayout(t, &p)
	if !device.Muted() || p.control.toggle() || device.Muted() {
		t.Fatal("initial mute or viewer toggle did not reach device")
	}
	p.control.setMuted(true)
	var pcm [audio.FrameFloats]float32
	p.pull(pcm[:])
	if !device.Muted() {
		t.Fatal("external mute did not reach render device")
	}
	p.jitter.Push(audio.Packet{Seq: 300, Payload: []byte{1}})
	p.jitter.Push(audio.Packet{Seq: 301, Payload: []byte{2}})
	p.jitter.Pop()
	p.revoke(token)
	// A packet from the previous epoch is queued, and the new sequence starts
	// behind its played minimum. Both queue and late-packet floor must be cleared.
	if _, action := p.jitter.Pop(); action != audio.PopSilence {
		t.Fatal("old epoch still queued")
	}
	p.jitter.Push(audio.Packet{Seq: 100, Payload: []byte{3}})
	if payload, action := p.jitter.Pop(); action != audio.PopDecode || payload[0] != 3 {
		t.Fatal("new epoch packet lost")
	}
	if stats := p.stats(); stats.PacketsReceived != 3 || stats.PacketsPlayed != 2 || stats.DroppedLate != 0 {
		t.Fatal(stats)
	}
}

func TestPairedAudioPLCFadeAndSilenceSuppression(t *testing.T) {
	enc, err := audio.NewEncoder(0)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := audio.NewDecoder()
	if err != nil {
		t.Fatal(err)
	}
	p := pairedPlayout{
		jitter:  audio.NewJitterBuffer(audio.JitterConfig{TargetFrames: 1, MaxConsecutivePLC: 6}),
		control: newAudioControl(nil),
	}
	p.open(context.Background(), func(context.Context, winaudio.LogFunc, func([]float32) bool) (*winaudio.RenderSink, error) {
		return nil, nil
	}, func(s string) { t.Fatal(s) })

	authorizeTestPlayout(t, &p)
	var tone, silence, raw, out [audio.FrameFloats]float32
	for i := range audio.FrameSamples {
		tone[2*i] = float32(.5 * math.Cos(2*math.Pi*500*float64(i)/audio.SampleRate))
		tone[2*i+1] = -tone[2*i]
	}
	var seq uint16
	decode := func(pcm []float32) bool {
		t.Helper()
		var packet [audio.MaxPacketBytes]byte
		n, err := enc.Encode(pcm, packet[:])
		if err != nil {
			t.Fatal(err)
		}
		p.jitter.Push(audio.Packet{Seq: seq, Payload: packet[:n]})
		seq++
		if n, err := ref.Decode(packet[:n], raw[:]); err != nil || n != audio.FrameSamples {
			t.Fatalf("reference decode: %d frames, %v", n, err)
		}
		return p.pull(out[:])
	}
	checkRamp := func(frames int, start, end float64) {
		t.Helper()
		for i, sample := range out {
			f := min(i/audio.Channels, frames-1)
			gain := start + (end-start)*float64(f)/float64(frames-1)
			want := gain * float64(raw[i])
			if math.Abs(float64(sample)-want) > 1e-6 || math.Abs(float64(sample)) > 1 || math.IsNaN(float64(sample)) {
				t.Fatalf("sample %d is %g, want %g (gain %g)", i, sample, want, gain)
			}
		}
	}
	checkZero := func() {
		t.Helper()
		if out != silence {
			t.Fatal("suppressed output contains nonzero samples")
		}
	}

	if !decode(silence[:]) || !audio.IsSilent(raw[:]) {
		t.Fatal("expected a decoded silent packet")
	}
	out = tone // ensure the suppressed pull clears reused sample storage
	if p.pull(out[:]) {
		t.Fatal("PLC rendered after a silent packet")
	}
	checkZero()
	if !decode(tone[:]) {
		t.Fatal("missing resumed tone")
	}
	checkRamp(144, 0, 1)
	for range 4 {
		if !decode(tone[:]) {
			t.Fatal("missing tone during decoder warm-up")
		}
	}
	for _, gain := range [][2]float64{{1, .85}, {.85, .4}, {.4, .1}, {.1, 0}} {
		if n, err := ref.DecodePLC(raw[:]); err != nil || n != audio.FrameSamples || audio.IsSilent(raw[:]) {
			t.Fatalf("expected audible reference PLC, frames %d, error %v", n, err)
		}
		if !p.pull(out[:]) {
			t.Fatal("missing PLC during fade-out")
		}
		checkRamp(audio.FrameSamples, gain[0], gain[1])
	}
	if p.pull(out[:]) {
		t.Fatal("PLC rendered after fade reached zero")
	}
	checkZero()
	if !decode(tone[:]) {
		t.Fatal("missing resumed tone after PLC")
	}
	checkRamp(144, 0, 1)
	p.control.setMuted(true)
	if decode(tone[:]) {
		t.Fatal("muted frame rendered")
	}
	checkZero()
	p.control.setMuted(false)
	if !decode(tone[:]) {
		t.Fatal("missing tone after unmute")
	}
	checkRamp(144, 0, 1)
}

// Correlate each decoded channel with both frequencies, independent of Opus delay.
func toneEnergy(pcm []float32, channel int, hz float64) float64 {
	var re, im float64
	for i := 0; i < len(pcm)/2; i++ {
		s, c := math.Sincos(2 * math.Pi * hz * float64(i) / audio.SampleRate)
		sample := float64(pcm[2*i+channel])
		re += sample * c
		im += sample * s
	}
	return re*re + im*im
}

func TestPairedAudio(t *testing.T) {
	for _, scenario := range []string{"stereo", "control", "host-disabled", "capture-error", "render-error", "mute", "reconnect", "invalid-pin"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			url, pin, _, stop := startLocalRendezvous(t, "audio-fixture")
			defer stop()
			host, _ := rendezvous.NewEphemeralIdentity()
			viewer, _ := rendezvous.NewEphemeralIdentity()
			hs, vs := pairStores(t, host, viewer)
			client := func(id *rendezvous.Identity) *rendezvous.Client {
				c, err := rendezvous.StartClient(ctx, rendezvous.ClientConfig{URL: url, CertPin: pin, Token: "audio-fixture", Identity: id})
				if err != nil {
					t.Fatal(err)
				}
				if err = c.WaitConnected(ctx); err != nil {
					t.Fatal(err)
				}
				return c
			}
			hc, vc := client(host), client(viewer)
			defer hc.Close()
			defer vc.Close()
			ep := loopEndpoint(t)
			nextEP := secondLoopEndpoint(ep)
			var moved, muted atomic.Bool
			notify := make(chan struct{}, 1)
			var captures, stops, opens, frames atomic.Int32
			var ctl winmedia.SinkControl
			sinkReady := make(chan struct{})
			var pull func([]float32) bool
			var bind func(*viewerMediaControls)
			var selectOutput func(outputRequest)
			var playback *audioControl
			if scenario == "invalid-pin" {
				playback = newAudioControl(&muted)
				bind = func(live *viewerMediaControls) {
					if live != nil {
						selectOutput = live.setOutputDevice
						selectOutput(outputRequest{1, "invalid\x00pin"})
					}
				}
			}
			capture := func(ctx context.Context, _ winaudio.LogFunc, emit func([]float32, bool) error) error {
				epoch := captures.Add(1)
				defer stops.Add(1)
				if scenario == "capture-error" {
					return errors.New("private-capture-endpoint")
				}
				tick := time.NewTicker(audio.FrameDuration)
				defer tick.Stop()
				var frame [audio.FrameFloats]float32
				left, right := 440., 880.
				if epoch > 1 {
					left, right = right, left
				}
				sample := 0
				for {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-tick.C:
					}
					for i := 0; i < audio.FrameSamples; i++ {
						phase := 2 * math.Pi * float64(sample) / audio.SampleRate
						frame[2*i] = float32(.4 * math.Sin(phase*left))
						frame[2*i+1] = float32(.4 * math.Sin(phase*right))
						sample++
					}
					if err := emit(frame[:], false); err != nil {
						return err
					}
				}
			}
			render := func(_ context.Context, _ winaudio.LogFunc, read func([]float32) bool) (*winaudio.RenderSink, error) {
				opens.Add(1)
				if scenario == "render-error" {
					return nil, errors.New("private-render-endpoint")
				}
				pull = read // deterministic device clock driven by this test
				return nil, nil
			}
			var hostLog, viewLog strings.Builder
			ctrlCtx, closeViewer := context.WithCancel(ctx)
			defer closeViewer()
			hDone, vDone := make(chan error, 1), make(chan error, 1)
			connected := make(chan uint64, 4)
			var stats audio.JitterStats
			var peer atomic.Pointer[webrtc.PeerConnection]
			var wg sync.WaitGroup
			defer func() { cancel(); wg.Wait() }()
			var mode string
			var fixture *videoFixture
			policy := tempPolicy(t)
			if scenario == "control" {
				mode = "sim"
				fixture = &videoFixture{testRect: &input.Rect{Width: 640, Height: 480}, testDevice: new(inputtest.Memory)}
			}
			wg.Add(2)
			go func() {
				defer wg.Done()
				hDone <- RunPairedVideoHost(ctx, PairedVideoHostConfig{
					Identity: host, Store: hs, Client: hc, SampleEndpoint: func(context.Context) (endpoint, error) { return ep, nil },
					Source: "pattern", ControlMode: mode, Policy: policy, Fixture: fixture, NewPeer: loopbackVideoPeerFactory(), AllowLoopback: true, ExitOnPeerClose: true,
					DisableAudio: scenario == "host-disabled", AudioPolicy: newTestHostAudioPolicy(), AudioCapture: capture, Out: &hostLog,
				})
			}()
			go func() {
				defer wg.Done()
				vDone <- RunPairedVideoController(ctrlCtx, PairedVideoControllerConfig{
					Identity: viewer, Store: vs, PeerID: host.DeviceID, Client: vc, NewPeer: loopbackVideoPeerFactory(), AllowLoopback: true,
					SampleEndpoint: func(context.Context) (endpoint, error) {
						if moved.Load() {
							return nextEP, nil
						}
						return ep, nil
					},
					OSNotify: notify, DebounceWindow: 30 * time.Millisecond, PollInterval: 80 * time.Millisecond, RetryBackoff: 80 * time.Millisecond,
					AudioMuted: &muted, AudioRender: render, Out: &viewLog,
					BindMedia: bind, playback: playback,
					OnAudioStats: func(s audio.JitterStats) { stats = s },
					OnEpochPeer:  func(_ uint64, pc *webrtc.PeerConnection) { peer.Store(pc) },
					OnConnected: func(epoch uint64, _ videoPath, _ string) {
						select {
						case connected <- epoch:
						case <-ctx.Done():
						}
					},
					Frame: func([]byte, bool) { frames.Add(1) },
					RunSink: func(c context.Context, visible bool, q <-chan winmedia.Sample, control winmedia.SinkControl, log winmedia.LogFunc) error {
						ctl = control
						close(sinkReady)
						return winmedia.SinkWithControl(c, visible, q, control, log)
					},
				})
			}()
			wait := func(label string, f func() bool) {
				t.Helper()
				for !f() {
					select {
					case <-ctx.Done():
						t.Fatalf("timeout waiting for %s", label)
					case err := <-vDone:
						t.Fatalf("viewer ended during %s: %v", label, err)
					case err := <-hDone:
						t.Fatalf("host ended during %s: %v", label, err)
					case <-time.After(audio.FrameDuration):
					}
				}
			}
			if epoch := simAwait(t, ctx, connected); epoch != 1 {
				t.Fatal("initial epoch", epoch)
			}
			simAwait(t, ctx, sinkReady)
			enabled := scenario != "host-disabled"
			sdp := peer.Load().LocalDescription().SDP
			if strings.Contains(sdp, "m=application") != (mode != "") || !strings.Contains(sdp, "m=video ") || strings.Contains(sdp, "m=audio ") != enabled || ctl.AudioEnabled != enabled {
				t.Fatal("unexpected SDP media or viewer capabilities")
			}
			if strings.Contains(sdp, "opus/48000/2") != enabled || strings.Contains(sdp, opus.SDPFmtpLine) != enabled {
				t.Fatal("missing stereo Opus parameters")
			}
			var pcm [audio.FrameFloats]float32
			awaitStereo := func(left, right float64) {
				t.Helper()
				wait("separated stereo tones", func() bool {
					if !pull(pcm[:]) {
						return false
					}
					l, r := toneEnergy(pcm[:], 0, left), toneEnergy(pcm[:], 1, right)
					return l > 100 && r > 100 && l > 4*toneEnergy(pcm[:], 0, right) && r > 4*toneEnergy(pcm[:], 1, left)
				})
			}
			switch scenario {
			case "host-disabled":
				if opens.Load() != 0 || captures.Load() != 0 {
					t.Fatal("video-only session opened audio")
				}
			case "capture-error":
				wait("capture failure", func() bool { return stops.Load() == 1 })
			case "render-error":
				wait("capture despite render failure", func() bool { return captures.Load() == 1 })
			case "invalid-pin":
				wait("verified audio track", func() bool { return playback.current.Load().MediaAllowed })
				if playback.current.Load().PreferenceVerified || pull(pcm[:]) || !audio.IsSilent(pcm[:]) {
					t.Fatal("rejected binding silently selected the console default")
				}
				selectOutput(outputRequest{2, "headphones"})
				awaitStereo(440, 880)
			default:
				awaitStereo(440, 880)
				if ctl.AudioMuted != &muted {
					t.Fatal("viewer lost shared mute state")
				}
				if scenario == "mute" {
					if !ctl.OnToggleAudioMute() || !muted.Load() {
						t.Fatal("viewer failed to mute")
					}
					if pull(pcm[:]) || !audio.IsSilent(pcm[:]) {
						t.Fatal("muted playout produced samples")
					}
					if ctl.OnToggleAudioMute() {
						t.Fatal("unmute failed")
					}
					awaitStereo(440, 880)
				}
				if scenario == "reconnect" {
					moved.Store(true)
					notify <- struct{}{}
					if epoch := simAwait(t, ctx, connected); epoch != 2 {
						t.Fatal("reconnect epoch", epoch)
					}
					awaitStereo(880, 440)
					if opens.Load() != 1 || captures.Load() != 2 || stops.Load() != 1 {
						t.Fatal("wrong audio lifetime across epochs")
					}
				}
			}
			before := frames.Load()
			wait("fresh decoded H.264 frames", func() bool { return frames.Load() > before+2 })
			closeViewer()
			if err := simAwait(t, ctx, vDone); err != nil {
				t.Fatal(err)
			}
			if err := simAwait(t, ctx, hDone); err != nil {
				t.Fatal(err)
			}
			if captures.Load() != stops.Load() {
				t.Fatal("capture still running")
			}
			if enabled && scenario != "capture-error" && scenario != "render-error" && stats.PacketsPlayed == 0 {
				t.Fatal("no audio packets played")
			}
			if !enabled && (strings.Contains(hostLog.String(), "audio:") || strings.Contains(viewLog.String(), "audio:")) {
				t.Fatal("audio activity in video-only session")
			}
			if scenario == "capture-error" && !strings.Contains(hostLog.String(), "audio: capture or encode stopped") {
				t.Fatal("missing capture diagnostic")
			}
			if scenario == "render-error" && !strings.Contains(viewLog.String(), "audio: render unavailable") {
				t.Fatal("missing render diagnostic")
			}
			for _, log := range []string{hostLog.String(), viewLog.String()} {
				for _, private := range []string{ep.IP.String(), host.DeviceID[:8], viewer.DeviceID[:8], "private-capture-endpoint", "private-render-endpoint"} {
					if strings.Contains(log, private) {
						t.Fatal("session diagnostic contains private details")
					}
				}
			}
		})
	}
}

func TestPairedAudioVolumeAndJitter(t *testing.T) {
	enc, err := audio.NewEncoder(0)
	if err != nil {
		t.Fatal(err)
	}
	pcm := make([]float32, audio.FrameFloats)
	for i := range pcm {
		pcm[i] = float32(.4 * math.Cos(2*math.Pi*300*float64(i/2)/audio.SampleRate))
	}
	var packet [audio.MaxPacketBytes]byte
	n, err := enc.Encode(pcm, packet[:])
	if err != nil {
		t.Fatal(err)
	}
	var full []float32
	for _, volume := range []int{100, 50, 0} {
		decoder, err := audio.NewDecoder()
		if err != nil {
			t.Fatal(err)
		}
		p := pairedPlayout{decoder: decoder, control: newAudioControl(nil), jitter: audio.NewJitterBuffer(audio.JitterConfig{TargetFrames: 1})}
		authorizeTestPlayout(t, &p)
		p.control.setVolume(volume)
		p.jitter.Push(audio.Packet{Payload: packet[:n]})
		out := make([]float32, audio.FrameFloats)
		if p.pull(out) != (volume > 0) || p.control.mirror.Load() {
			t.Fatal("volume/mute", volume)
		}
		if volume == 100 {
			full = out
			if audio.IsSilent(out) {
				t.Fatal("silent reference")
			}
		}
		for i, v := range out {
			want := full[i] * (float32(volume) / 100)
			if math.Abs(float64(v-want)) > 1e-7 {
				t.Fatal(i, v)
			}
		}
		p.control.setMuted(true)
		p.control.setVolume(100)
		if !p.control.mirror.Load() {
			t.Fatal("volume changed mute")
		}
		for _, m := range []struct {
			mode string
			ms   int
		}{{"low", 40}, {"balanced", 60}, {"smooth", 100}} {
			p.SetJitterMode(m.mode)
			if target, _, _ := p.liveStats(); target != m.ms {
				t.Fatal(target, m)
			}
		}
	}
}

func TestPairedAudioRouteGate(t *testing.T) {
	control := newAudioControl(nil)
	p := pairedPlayout{control: control, jitter: audio.NewJitterBuffer(audio.JitterConfig{TargetFrames: 1})}
	dst := []float32{1, 1}
	if p.pull(dst) || dst[0] != 0 || dst[1] != 0 {
		t.Fatal("rendered before route selection")
	}
	if !control.route(outputRequest{1, "headphones"}) {
		t.Fatal("initial route")
	}
	control.setSession(true)
	first := p.beginEpoch(1)
	if !control.authorize(first, true) {
		t.Fatal("first grant")
	}
	original := control.current.Load()
	if !p.push(t.Context(), first, p.boundary.Load(), audio.Packet{Seq: 100, Payload: []byte{1}}) {
		t.Fatal("first packet")
	}
	control.setVolume(70)
	if gain := control.current.Load(); gain.Barrier != original.Barrier || gain.Revision != original.Revision+1 {
		t.Fatal("nonzero volume invalidated decoder or left a stale gain", gain)
	}
	control.setMuted(true)
	control.setMuted(false)
	current := control.current.Load()
	if current.Barrier != original.Barrier+2 || current.Muted || control.mirror.Load() {
		t.Fatal("merged mute missed boundary", current)
	}
	if frame := p.pullFrame(dst, original); frame.HavePCM || dst[0] != 0 {
		t.Fatal("old frame authorized")
	}
	if p.reprime(original.MediaEpoch, original.Barrier) || p.jitter.Snapshot().QueuedFrames != 1 {
		t.Fatal("old recovery cleared current queue")
	}
	priorRead := p.boundary.Load()
	if !p.reprime(current.MediaEpoch, current.Barrier) {
		t.Fatal("current recovery denied")
	}
	if !p.push(t.Context(), first, priorRead, audio.Packet{Seq: 101, Payload: []byte{1}}) || p.jitter.Snapshot().QueuedFrames != 0 {
		t.Fatal("old in-flight packet crossed Reprime")
	}
	p.revoke(first)
	if control.authorize(first, true) || p.push(t.Context(), first, p.boundary.Load(), audio.Packet{Seq: 102}) {
		t.Fatal("delayed old reader resurrected")
	}
	second := p.beginEpoch(2)
	if control.current.Load().MediaAllowed || p.jitter.Snapshot().QueuedFrames != 0 {
		t.Fatal("replacement without audio retained old permission/content")
	}
	if !control.authorize(second, true) || !p.push(t.Context(), second, p.boundary.Load(), audio.Packet{Seq: 4, Payload: []byte{2}}) {
		t.Fatal("new network epoch retained old sequence floor")
	}
	p.revoke(first)
	if newAuth := control.current.Load(); newAuth.MediaEpoch != second.Epoch || !newAuth.MediaAllowed ||
		p.reprime(current.MediaEpoch, current.Barrier) || p.jitter.Snapshot().QueuedFrames != 1 {
		t.Fatal("old revoke reached new epoch")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if p.push(ctx, second, p.boundary.Load(), audio.Packet{Seq: 5}) {
		t.Fatal("ReadRTP committed after cancellation")
	}
	p.revoke(second)
	p.revoke(second)
	if s := p.stats(); s.PacketsReceived != 2 || p.jitter.Snapshot().QueuedFrames != 0 {
		t.Fatal("epoch statistics repeated or dropped", s)
	}
	control.close()
	if control.route(outputRequest{2, "speakers"}) || p.beginEpoch(3).Epoch != 0 {
		t.Fatal("closing accepted new content")
	}
}
