package clientcore

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"landremote/internal/hid"
	"landremote/internal/input"
	"landremote/internal/inputwire"
	"landremote/internal/media"
	"landremote/internal/rendezvous"
	"landremote/internal/viewerwire"
)

type controlFixture struct {
	InputPeer
	*Session
	at      time.Time
	unbound bool
	sent    [][]byte
	receipt viewerwire.Present3
}

func (f *controlFixture) Now() time.Time   { return f.at }
func (f *controlFixture) InputBound() bool { return !f.unbound }
func (f *controlFixture) SendInput(b []byte) error {
	f.sent = append(f.sent, bytes.Clone(b))
	return nil
}
func (f *controlFixture) Probe(media.SourceLease) error        { return nil }
func (f *controlFixture) Guards() <-chan inputwire.MobileGuard { return nil }
func (f *controlFixture) Leases() <-chan media.SourceLease     { return nil }
func checkControl(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func testControl(t *testing.T) *controlFixture {
	t.Helper()
	f := &controlFixture{at: time.Unix(100, 0)}
	s := &Session{ctx: t.Context(), epoch: 3, runtime: NewRuntime(Ports{Clock: f})}
	f.Session = s
	c := newControl(s, 0, 0)
	s.control = c
	checkControl(t, c.bind(f, true))
	g := media.SourceGeometry{SourceRevision: 5, DisplayRevision: 7, EncodedW: 1920, EncodedH: 1080, CaptureW: 1920, CaptureH: 1080, VideoW: 1920, VideoH: 1080}
	c.source = g
	q, err := c.lease.probe(f.at)
	checkControl(t, err)
	q.State, q.SourceRevision, q.DisplayRevision = media.LeaseRunning, g.SourceRevision, g.DisplayRevision
	if !c.lease.accept(q, f.at) {
		t.Fatal("lease")
	}
	boot := foregroundAU(1)
	boot.Tagged = false
	boot.SourceGeometry = &media.SourceGeometry{SourceRevision: 3, DisplayRevision: 3}
	checkControl(t, c.present(viewerwire.Present3{PresentReceipt: foregroundRecord(&s.presentation, boot, f.at), PresentationID: viewerwire.PresentationID{AUSeq: 1, PresentID: 9, GeometryRevision: 3, SourceRevision: 3, DisplayRevision: 3, WindowGeneration: 4, VisibilityEpoch: 5, FocusGeneration: 6}}))
	au := foregroundAU(2)
	au.SourceGeometry = &g
	id := viewerwire.PresentationID{AUSeq: 2, PresentID: 10, GeometryRevision: 3, SourceRevision: 5, DisplayRevision: 7, WindowGeneration: 4, VisibilityEpoch: 5, FocusGeneration: 6}
	f.receipt = viewerwire.Present3{PresentationID: id, PresentReceipt: foregroundRecord(&s.presentation, au, f.at)}
	// Retention must copy geometry before another worker can mutate the AU.
	g.SourceRevision++
	return f
}
func (f *controlFixture) challenge(t *testing.T) ForegroundResponse {
	t.Helper()
	c := f.control
	checkControl(t, c.present(f.receipt))
	checkControl(t, c.issue(inputwire.MobileGuard{Op: inputwire.OpForegroundChallenge, InputEpoch: 8, RequestSeq: 1, FrameRef: c.frameRef()}, f.at))
	return ForegroundResponse{ChallengeID: 1, AUSeq: 2, PresentID: 10, WindowGeneration: 4, VisibilityEpoch: 5, FocusGeneration: 6}
}
func activeControl(t *testing.T) *controlFixture {
	f := testControl(t)
	checkControl(t, f.SubmitForeground(f.challenge(t)))
	if !f.control.active(f.at) {
		t.Fatal("inactive")
	}
	return f
}

func TestControlConnectRequiresExplicitIntent(t *testing.T) {
	var legacy Request
	if legacy.normalizeMode() != nil || !legacy.ReadOnly {
		t.Fatal("implicit control")
	}
	for _, r := range []Request{{ControlMode: "desktop", ReadOnly: true}, {ControlMode: "sim"}, {ControlMode: "Desktop"}} {
		if _, err := NewRuntime(Ports{}).Start(t.Context(), r); !errors.Is(err, ErrNegotiation) {
			t.Fatal(err)
		}
	}
}
func TestControlRejectsLegacyDesktopReady(t *testing.T) {
	var r rendezvous.VideoReady
	r.ControlMode = "desktop"
	if _, err := controlReady(controlHello(), r); !errors.Is(err, rendezvous.ErrMobileScope) {
		t.Fatal("legacy host")
	}
}
func TestControlRequiresCertifiedPresentation(t *testing.T) {
	for _, att := range []media.PresentAttestationCaps{{}, {ReliableRenderReceipt: true}, {SupportsReorderID: true}} {
		r, l, req := newTestLink(t)
		req.ControlMode, req.PresentAttestationCaps = "desktop", att
		if _, err := r.Start(context.Background(), req); !errors.Is(err, ErrAttestation) || l.checks != 0 || l.opens.Load() != 0 {
			t.Fatal("attestation")
		}
	}
}
func TestControlFourLegIntersection(t *testing.T) {
	h := controlHello()
	f := rendezvous.BaselineH264VideoFormat()
	h.VideoV2 = &rendezvous.VideoHelloV2{PreferredCodec: f.Codec, Formats: []rendezvous.VideoFormat{f}}
	r := rendezvous.VideoReady{DesktopScope: DesktopScopeOrdinaryOnly, MobileForegroundV1: true, TextInputV1: true, TextTargetV1: true}
	r.ControlMode, r.FrameGeometryV1, r.SourceLeaseV1 = "desktop", true, true
	r.VideoV2 = &rendezvous.VideoReadyV2{SelectionID: "mobile", Format: f, Digest: f.Digest()}
	scope, err := controlReady(h, r)
	checkControl(t, err)
	const sdp = "m=video 9 UDP/TLS/RTP/SAVPF 96\r\na=rtpmap:96 H264/90000\r\nm=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\na=sctp-port:5000\r\n"
	p := rendezvous.SDPPayload{ControlMode: "desktop", VideoV2: (*rendezvous.VideoSDPV2)(r.VideoV2), Caps: scope.Caps(), SDP: sdp}
	checkControl(t, controlAgreement(h, r, p, p, scope))
	for _, change := range []func(*rendezvous.VideoHello){
		func(h *rendezvous.VideoHello) { h.FrameGeometryV1 = false }, func(h *rendezvous.VideoHello) { h.SourceLeaseV1 = false },
		func(h *rendezvous.VideoHello) { h.MobileForegroundV1 = false }, func(h *rendezvous.VideoHello) { h.DesktopScope = "" }, func(h *rendezvous.VideoHello) { h.VideoV2 = nil },
	} {
		bad := h
		change(&bad)
		if controlAgreement(bad, r, p, p, scope) == nil {
			t.Fatal("missing hello capability")
		}
	}
	for k := range p.Caps {
		bad := p
		bad.Caps = scope.Caps()
		delete(bad.Caps, k)
		if controlAgreement(h, r, bad, p, scope) == nil || controlAgreement(h, r, p, bad, scope) == nil {
			t.Fatal("missing capability", k)
		}
	}
	bad := p
	bad.Caps = scope.Caps()
	bad.Caps["unknown"] = false
	if controlAgreement(h, r, p, bad, scope) == nil {
		t.Fatal("unexpected capability")
	}
}

func TestControlSDPRequiresOneOrderedApplication(t *testing.T) {
	const video = "m=video 9 UDP/TLS/RTP/SAVPF 96\r\na=rtpmap:96 H264/90000\r\n"
	const app = "m=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\na=sctp-port:5000\r\n"
	checkControl(t, ValidateControlSDP(video+app))
	for _, s := range []string{video, app, video + app + app, video + video + app, video + app + "a=dcmap:1 ordered=false", video + app + "a=max-retr:1", video + app + "m=audio 0 x y"} {
		if ValidateControlSDP(s) == nil {
			t.Fatal(s)
		}
	}
}
func TestControlInputPathMustMatchVideoPath(t *testing.T) {
	path := rendezvous.PathPayload{Local: "10.0.0.1:1", Remote: "10.0.0.2:2"}
	if matchingInputPath(new(controlFixture), path, rendezvous.PathPayload{Local: path.Local, Remote: "10.0.0.2:3"}) {
		t.Fatal("path mismatch")
	}
}
func TestControlRejectsUnboundDataChannel(t *testing.T) {
	f := activeControl(t)
	f.unbound = true
	if matchingInputPath(f, rendezvous.PathPayload{}, rendezvous.PathPayload{}) || f.Pointer(viewerwire.MappedPointer{PresentationID: f.receipt.PresentationID}) == nil {
		t.Fatal("unbound")
	}
}
func TestControlPresentedUsesRetainedProof(t *testing.T) {
	f := testControl(t)
	checkControl(t, f.control.present(f.receipt))
	if len(f.sent) != 2 || !bytes.Equal(f.sent[0], []byte{5, 1, 0}) || !bytes.Equal(f.sent[1], inputwire.EncodePresented(input.Frame(foregroundAU(2).Tag))) {
		t.Fatal("wrong ordered proof")
	}
	if f.control.present(f.receipt) == nil || len(f.sent) != 2 {
		t.Fatal("duplicate")
	}
	for _, change := range []func(*viewerwire.Present3){
		func(p *viewerwire.Present3) { p.AUSeq++ }, func(p *viewerwire.Present3) { p.SourceRevision++ }, func(p *viewerwire.Present3) { p.DisplayRevision++ }, func(p *viewerwire.Present3) { p.GeometryRevision++ }, func(p *viewerwire.Present3) { p.ConfigID++ }, func(p *viewerwire.Present3) { p.Epoch++ },
	} {
		f := testControl(t)
		change(&f.receipt)
		if f.control.present(f.receipt) == nil || len(f.sent) != 1 {
			t.Fatal("altered receipt")
		}
	}
}
func TestControlGenerationCannotAdoptNewSession(t *testing.T) {
	f := activeControl(t)
	stale := viewerwire.MappedPointer{PresentationID: f.receipt.PresentationID}
	f.control.fence()
	replacement := activeControl(t)
	replacement.control.id.GeometryRevision++
	if f.Pointer(stale) == nil || replacement.Pointer(stale) == nil {
		t.Fatal("stale producer")
	}
}

func TestControlRecoveryIDRAfterConfigAck(t *testing.T) {
	for _, tt := range []struct {
		name          string
		delay         time.Duration
		switchDisplay bool
		wantSeq       uint64
	}{
		{"fast", 40 * time.Millisecond, false, 1},
		{"slow", 600 * time.Millisecond, false, 2},
		{"switch_with_prior_pli", 450 * time.Millisecond, true, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, l, req := newTestLink(t)
				v := req.Sink.(*testSink)
				v.stall = true
				var geometry []ControlEvent
				req.ControlMode = "desktop"
				req.OnControl = func(e ControlEvent) {
					if e.Event == "frame_geometry" {
						geometry = append(geometry, e)
					}
				}
				s := &Session{runtime: r, req: req, epoch: 3, done: make(chan struct{}), workerDone: make(chan struct{})}
				s.ctx, s.cancel = context.WithCancel(t.Context())
				s.control = newControl(s, 0, 0)
				checkControl(t, s.control.bind(&controlFixture{Session: s}, false))
				if tt.switchDisplay {
					s.control.display = &displayTransition{changed: make(chan struct{}, 1)}
					checkControl(t, s.control.switchDisplay(true, 0, 0))
					checkControl(t, s.control.switchDisplay(false, 6, 8))
				}
				defer s.BeginClose()
				go func() {
					defer close(s.workerDone)
					s.finish(s.stream(l, media.ProductBudget(), l.host.Public))
				}()
				send := func(data []byte) {
					l.units <- media.AccessUnit{Data: data}
					synctest.Wait()
				}
				if tt.switchDisplay {
					send(nil)
					if l.plis.Load() != 1 {
						t.Fatal("missing initial PLI")
					}
				}
				send(testIDR(t))
				if s.State() != Configuring || len(v.configs) != 1 {
					t.Fatal("missing initial config", s.State())
				}
				time.Sleep(tt.delay)
				v.events <- ViewerEvent{Ack: &viewerwire.ConfigAck{OK: true, Epoch: s.epoch, ConfigID: 1}}
				synctest.Wait()
				if tt.wantSeq == 2 {
					if s.State() != AwaitPresent || len(geometry) != 0 || len(v.received) != 0 {
						t.Fatal("stale IDR reached the viewer", s.State(), geometry, len(v.received))
					}
					if tt.switchDisplay {
						if l.plis.Load() != 1 {
							t.Fatal("ignored PLI throttle")
						}
						time.Sleep(pliInterval - tt.delay)
						synctest.Wait()
						if l.plis.Load() != 2 {
							t.Fatal("throttled PLI lost on quiet link")
						}
					} else if l.plis.Load() != 1 {
						t.Fatal("missing replacement PLI")
					}
					send(testIDR(t))
				} else if l.plis.Load() != 0 {
					t.Fatal("unnecessary PLI for fresh IDR")
				}
				if len(v.configs) != 1 || len(geometry) != 1 || len(v.received) != 1 ||
					v.received[0].ID.Seq != tt.wantSeq || v.received[0].ID.ConfigID != 1 ||
					geometry[0].AUSeq != tt.wantSeq || geometry[0].ConfigID != 1 || !geometry[0].Provisional {
					t.Fatal("incorrect config or frame geometry", v.configs, geometry, len(v.received))
				}
				present := func(i int) {
					g := geometry[i]
					id := viewerwire.PresentationID{AUSeq: g.AUSeq, PresentID: uint64(i + 1), GeometryRevision: g.Epoch,
						SourceRevision: g.Geometry.SourceRevision, DisplayRevision: g.Geometry.DisplayRevision,
						WindowGeneration: 1, VisibilityEpoch: 1, FocusGeneration: 1}
					v.events <- ViewerEvent{Present3: &viewerwire.Present3{PresentReceipt: *testReceipt(v.received[i]), PresentationID: id}}
					synctest.Wait()
				}
				present(0)
				if s.State() != Streaming || !s.control.focused {
					t.Fatal("fresh Present3 failed", s.State(), s.control.reason)
				}
				send(testIDR(t))
				if len(geometry) != 2 || len(v.received) != 2 {
					t.Fatal("missing next frame")
				}
				time.Sleep(500 * time.Millisecond)
				present(1)
				if err := s.Wait(); !errors.Is(err, ErrRetired) || s.control.reason != "invalid_present" {
					t.Fatal("stale Present3 accepted", err, s.control.reason)
				}
			})
		})
	}
}

func TestControlFreshness500And1500ms(t *testing.T) {
	f := activeControl(t)
	c := f.control
	f.at = f.at.Add(500*time.Millisecond - time.Nanosecond)
	if !c.active(f.at) {
		t.Fatal("premature suspension")
	}
	f.at = f.at.Add(time.Nanosecond)
	if c.active(f.at) || c.expired(f.at) {
		t.Fatal("500ms boundary")
	}
	checkControl(t, c.step(f.at, inputwire.MobileGuard{}, media.SourceLease{}, true))
	if f.sent[len(f.sent)-1][0] != inputwire.MsgHeartbeat {
		t.Fatal("heartbeat")
	}
	f.at = f.at.Add(time.Second)
	if !c.expired(f.at) || c.step(f.at, inputwire.MobileGuard{}, media.SourceLease{}, true) == nil || !c.closed {
		t.Fatal("revocation")
	}
}
func TestControlQueueOverflowFailsClosed(t *testing.T) {
	f := activeControl(t)
	k := viewerwire.InputEvent2{PresentationID: f.receipt.PresentationID, Kind: "key", Code: hid.KeyA}
	for i := range 128 {
		k.Down = i%2 == 0
		checkControl(t, f.Key(k))
	}
	k.Down = true
	if f.Key(k) == nil || !f.control.closed || f.control.flush(f.at) == nil {
		t.Fatal("overflow")
	}
}
func TestControlWheelIsOrderedAndStateless(t *testing.T) {
	f := activeControl(t)
	p := viewerwire.MappedPointer{PresentationID: f.receipt.PresentationID}
	w := viewerwire.InputEvent2{PresentationID: p.PresentationID, Kind: "wheel", X: -120, Y: 240}
	checkControl(t, f.Pointer(p))
	checkControl(t, f.Key(w))
	checkControl(t, f.Key(w))
	checkControl(t, f.Pointer(p))
	c := f.control
	if len(c.queue) != 4 || c.edges != 2 || len(c.planned) != 0 {
		t.Fatal("wheel coalesced or treated as a held edge")
	}
	checkControl(t, c.flush(f.at))
	want := inputwire.EncodeInput(inputwire.StampedEvent{Epoch: c.current.tag.Epoch, Event: input.Event{Kind: input.Wheel, X: -120, Y: 240}})
	if len(c.held) != 0 || !bytes.Equal(f.sent[len(f.sent)-2], want) {
		t.Fatal("wheel encoding or holder")
	}
	w.Down = true
	if f.Key(w) == nil {
		t.Fatal("wheel down")
	}
	w.Down = false
	w.AUSeq++
	if f.Key(w) == nil {
		t.Fatal("stale wheel")
	}
}

func TestControlEdgesAndResidence(t *testing.T) {
	f := activeControl(t)
	p := viewerwire.MappedPointer{PresentationID: f.receipt.PresentationID}
	for i := range 10 {
		p.X = int32(i)
		checkControl(t, f.Pointer(p))
	}
	if len(f.control.queue) != 1 || f.control.queue[0].event.X != 9 {
		t.Fatal("motion coalescing")
	}
	for _, key := range []uint16{hid.KeyCapsLock, hid.KeyNumLock, hid.KeyScrollLock, 1, 0xff} {
		if f.Key(viewerwire.InputEvent2{PresentationID: p.PresentationID, Kind: "key", Code: key, Down: true}) == nil {
			t.Fatal("key allowed")
		}
	}
	if f.control.flush(f.at.Add(250*time.Millisecond)) == nil {
		t.Fatal("late motion")
	}
	f = activeControl(t)
	p.Button, p.Down = 1, true
	checkControl(t, f.Pointer(p))
	checkControl(t, f.control.flush(f.at))
	p.Down = false
	p.AUSeq++
	if f.Pointer(p) == nil || !f.control.closed {
		t.Fatal("lost release")
	}
	f.control.fence()
	b := f.sent[len(f.sent)-3:]
	if b[0][0] != inputwire.MsgInput || b[0][12] != 0 || b[1][0] != inputwire.MsgNotPresented || !bytes.Equal(b[2], []byte{5, 0, 0}) {
		t.Fatal("cleanup order")
	}
}

func TestControlSASAndMalformedRelease(t *testing.T) {
	f := activeControl(t)
	k := viewerwire.InputEvent2{PresentationID: f.receipt.PresentationID, Kind: "key", Code: hid.KeyLeftCtrl, Down: true}
	checkControl(t, f.Key(k))
	k.Code = hid.KeyRightAlt
	checkControl(t, f.Key(k))
	k.Code = hid.KeyDelete
	if f.Key(k) == nil {
		t.Fatal("SAS chord")
	}
	f.RejectInput()
	if !f.control.closed {
		t.Fatal("possible lost release")
	}
}

func TestControlForegroundRequiresFreshUI(t *testing.T) {
	f := testControl(t)
	r := f.challenge(t)
	wrong := r
	wrong.WindowGeneration++
	if f.SubmitForeground(wrong) == nil {
		t.Fatal("wrong window")
	}
	f.at = f.at.Add(100 * time.Millisecond)
	if f.SubmitForeground(r) == nil || f.control.active(f.at) {
		t.Fatal("stale UI")
	}
	f = testControl(t)
	r = f.challenge(t)
	checkControl(t, f.SubmitForeground(r))
	if f.SubmitForeground(r) == nil {
		t.Fatal("replay")
	}
}
