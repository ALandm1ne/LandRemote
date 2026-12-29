package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"

	"landremote/internal/clientcore"
	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"landremote/internal/inputwire"
	"landremote/internal/media"
	"landremote/internal/rendezvous"
	displaywire "landremote/internal/rendezvous/displaywire"
	"landremote/internal/viewerwire"
)

const certify = `{"command":"set_render_caps","reliableRenderReceipt":true,"supportsReorderID":true}`

type controlLoop struct {
	t               *testing.T
	ctx             context.Context
	client          *Client
	session         *clientcore.Session
	host            *rendezvous.Identity
	viewer          rendezvous.PeerRecord
	receive         func() rendezvous.Envelope
	send            func(rendezvous.Envelope) error
	sid             string
	pc              *webrtc.PeerConnection
	track           *webrtc.TrackLocalStaticRTP
	sender          *webrtc.RTPSender
	dc              *webrtc.DataChannel
	displayOpened   chan *webrtc.DataChannel
	displayMessages chan displaywire.Message
	wire            chan []byte
	events          chan string
	video           chan loopbackEvent
	device          inputtest.Memory
	execution       *input.Host
	verified        bool
	geometry        media.SourceGeometry
	seq             uint16
	id              viewerwire.PresentationID
	tag             input.Frame
}

func newControlLoop(t *testing.T, direct bool) *controlLoop {
	return newControlLoopWithDisplay(t, direct, false)
}

func newControlLoopWithDisplay(t *testing.T, direct, display bool) *controlLoop {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	t.Cleanup(cancel)
	h := &controlLoop{t: t, ctx: ctx, wire: make(chan []byte, 32), events: make(chan string, 128), video: make(chan loopbackEvent, 4),
		geometry: media.SourceGeometry{SourceRevision: 31, DisplayRevision: 23, CaptureW: 640, CaptureH: 480, EncodedW: 16, EncodedH: 16, VideoW: 16, VideoH: 16}}
	id, err := rendezvous.NewEphemeralIdentity()
	loopbackCheck(t, err)
	h.host = id
	dir := t.TempDir()
	c, err := NewClientWithSecrets(dir, newMemorySecrets(), &callbacks{
		state: func(v string) {
			if strings.Contains(v, `"event"`) {
				h.events <- v
			}
		},
		config: func(v, b string) { h.video <- loopbackEvent{config: v, budget: b} },
		au:     func(b []byte) int32 { h.video <- loopbackEvent{au: bytes.Clone(b)}; return 0 },
	})
	loopbackCheck(t, err)
	h.client = c
	t.Cleanup(func() { c.Close() })
	var profile rendezvous.SignalProfile
	var listener *rendezvous.DirectListener
	if direct {
		h.viewer, _ = pairLoopback(t, ctx, c, rendezvous.ClientConfig{Identity: id}, nil)
		listener, profile = directLoopback(t, ctx, id, h.viewer.DeviceID)
		t.Cleanup(func() { listener.Close() })
	} else {
		token, err := rendezvous.RandomHex(16)
		loopbackCheck(t, err)
		srv := rendezvous.NewServer(rendezvous.ServerConfig{EnrollmentToken: token})
		tls := httptest.NewTLSServer(srv.Handler())
		t.Cleanup(tls.Close)
		t.Cleanup(srv.CloseAll)
		cfg := rendezvous.ClientConfig{URL: "wss://" + tls.Listener.Addr().String() + "/v1/ws", Token: token, CertPin: rendezvous.CertFingerprint(tls.Certificate()), Identity: id}
		h.must(fmt.Sprintf(`{"command":"configure_signal","url":%q,"cert_pin":%q,"token":%q}`, cfg.URL, cfg.CertPin, token))
		profile = rendezvous.SignalProfile{Mode: rendezvous.ModeSignalServer, URL: cfg.URL, TLSPolicy: rendezvous.TLSPinnedCert, CertPinSHA256: cfg.CertPin, TokenRequired: true}
		saveLoopbackProfile(t, dir, profile)
		h.viewer, _ = pairLoopback(t, ctx, c, cfg, srv)
		relay, err := rendezvous.StartClient(ctx, cfg)
		loopbackCheck(t, err)
		t.Cleanup(func() { relay.Close() })
		loopbackCheck(t, relay.WaitConnected(ctx))
		h.receive = func() rendezvous.Envelope {
			select {
			case m := <-relay.Incoming():
				return m.Envelope
			case <-ctx.Done():
				t.Fatal(ctx.Err())
				return rendezvous.Envelope{}
			}
		}
		h.send = func(e rendezvous.Envelope) error { return relay.SendRelay(h.viewer.DeviceID, e) }
	}
	saveLoopbackProfile(t, dir, profile)
	h.must(`{"command":"set_profile","profile":"loopback"}`)
	budget := budgetRequest
	if display {
		budget = strings.NewReplacer(`"max_width":1920`, `"max_width":3840`, `"max_height":1080`, `"max_height":2160`).Replace(budget)
	}
	if !strings.Contains(c.Request(budget), `"ok":true`) {
		t.Fatal("budget")
	}
	h.must(certify)
	loopbackCheck(t, c.SetForeground(true))
	if display {
		h.displayOpened = make(chan *webrtc.DataChannel, 1)
		h.displayMessages = make(chan displaywire.Message, 4)
		h.must(`{"command":"set_display_enabled","enabled":true}`)
	}
	h.must(fmt.Sprintf(`{"command":"connect","peer":%q,"read_only":false,"control_mode":"desktop"}`, id.DeviceID))
	h.session = c.runtime.Current()
	if direct {
		conn, err := listener.Accept()
		loopbackCheck(t, err)
		t.Cleanup(func() { conn.Close() })
		h.send = conn.WriteEnvelope
		h.receive = func() rendezvous.Envelope { e, err := conn.ReadEnvelope(); loopbackCheck(t, err); return e }
	}
	t.Cleanup(func() { c.Close() })
	return h
}

func (h *controlLoop) must(cmd string) {
	h.t.Helper()
	if r := h.client.Request(cmd); r != success {
		h.t.Fatalf("command rejected: %s", r)
	}
}

func (h *controlLoop) read(kind string, dst any) rendezvous.Envelope {
	h.t.Helper()
	e := h.receive()
	pub, err := h.viewer.PublicKey()
	loopbackCheck(h.t, err)
	loopbackCheck(h.t, rendezvous.VerifyEnvelope(e, pub, h.viewer.DeviceID, h.host.DeviceID, time.Now()))
	if h.sid == "" {
		h.sid = e.SessionID
	}
	epoch := uint64(1)
	if kind == rendezvous.KindBye {
		epoch++
	}
	if e.SessionID != h.sid || e.Kind != kind || e.Epoch != epoch {
		h.t.Fatalf("expected %s got %s", kind, e.Kind)
	}
	if kind == rendezvous.KindHello || kind == rendezvous.KindOffer {
		loopbackCheck(h.t, rendezvous.DecodeVideoLeg(e.Payload, dst))
	} else {
		loopbackCheck(h.t, json.Unmarshal(e.Payload, dst))
	}
	return e
}
func (h *controlLoop) reply(kind string, attempt uint32, payload any) {
	h.t.Helper()
	e, err := rendezvous.SignEnvelope(h.host, h.viewer.DeviceID, kind, h.sid, 1, attempt, payload, time.Now())
	loopbackCheck(h.t, err)
	loopbackCheck(h.t, h.send(e))
}

func (h *controlLoop) negotiate(fault string) {
	t := h.t
	var hello rendezvous.VideoHello
	h.read(rendezvous.KindHello, &hello)
	if hello.Display != (h.displayOpened != nil) || hello.Clipboard || hello.FileTransfer || hello.ClipboardLazyFiles {
		t.Fatal("unexpected control extensions")
	}
	if hello.ReadOnly || !hello.Video || hello.VideoV2 == nil || len(hello.VideoV2.Formats) != 1 || !hello.TextInputV1 || !hello.TextTargetV1 {
		t.Fatal("control hello")
	}
	f := hello.VideoV2.Formats[0]
	ready := rendezvous.VideoReady{DesktopScope: "ordinary_only", MobileForegroundV1: true, TextInputV1: true, TextTargetV1: true}
	ready.ControlMode, ready.FrameGeometryV1, ready.SourceLeaseV1 = "desktop", true, true
	ready.Display = hello.Display
	ready.VideoV2 = &rendezvous.VideoReadyV2{SelectionID: "mobile", Format: f, Digest: f.Digest()}
	scope, err := rendezvous.MobileReadyScope(hello, ready)
	loopbackCheck(t, err)
	if !scope.OrdinaryOnly || !scope.Text {
		t.Fatal("scope")
	}
	switch fault {
	case "legacy":
		ready = rendezvous.VideoReady{VideoReadyPayload: rendezvous.VideoReadyPayload{ControlMode: "desktop"}}
	case "geometry":
		ready.FrameGeometryV1 = false
	case "lease":
		ready.SourceLeaseV1 = false
	case "foreground":
		ready.MobileForegroundV1 = false
	case "scope":
		ready.DesktopScope = ""
	case "proof":
		ready.VideoV2.Format.FrameProof = false
		ready.VideoV2.Digest = ready.VideoV2.Format.Digest()
	case "s2":
		ready.TextInputV1, ready.TextTargetV1, scope.Text = false, false, false
	case "half_text":
		ready.TextTargetV1 = false
	}
	h.reply(rendezvous.KindReady, 0, ready)
	if fault != "" && fault != "s2" && fault != "path" && !strings.HasPrefix(fault, "answer/") {
		h.rejected()
		return
	}
	var offer rendezvous.SDPPayload
	e := h.read(rendezvous.KindOffer, &offer)
	loopbackCheck(t, clientcore.ValidateControlSDP(offer.SDP))
	got, err := rendezvous.IntersectMobileScope(hello, ready, offer, offer)
	if err != nil || got != scope || len(offer.Caps) != len(scope.Caps()) {
		t.Fatal("offer agreement")
	}
	h.pc, h.track, h.sender = answerLoopback(t, h.ctx, offer.SDP)
	opened := make(chan *webrtc.DataChannel, 2)
	h.pc.OnDataChannel(func(d *webrtc.DataChannel) {
		if d.Label() == displaywire.ChannelLabel {
			if h.displayOpened == nil {
				t.Error("unexpected display channel")
				return
			}
			d.OnMessage(func(m webrtc.DataChannelMessage) {
				var msg displaywire.Message
				if m.IsString || json.Unmarshal(m.Data, &msg) != nil {
					t.Error("bad display message")
					return
				}
				h.displayMessages <- msg
			})
			d.OnOpen(func() { h.displayOpened <- d })
			return
		}
		d.OnMessage(func(m webrtc.DataChannelMessage) {
			if m.IsString {
				t.Error("string input")
			}
			h.wire <- bytes.Clone(m.Data)
		})
		d.OnOpen(func() { opened <- d })
	})
	answer := rendezvous.SDPPayload{SDP: h.pc.LocalDescription().SDP, VideoV2: offer.VideoV2, Caps: scope.Caps(), ControlMode: "desktop"}
	if name, ok := strings.CutPrefix(fault, "answer/"); ok {
		delete(answer.Caps, name)
	}
	h.reply(rendezvous.KindAnswer, e.Attempt, answer)
	if strings.HasPrefix(fault, "answer/") && fault != "answer/display" {
		h.rejected()
		return
	}
	var path rendezvous.PathPayload
	h.read(rendezvous.KindVideoPath, &path)
	pair, err := h.sender.Transport().ICETransport().GetSelectedCandidatePair()
	loopbackCheck(t, err)
	addr := func(c *webrtc.ICECandidate) string { return fmt.Sprintf("%s:%d", c.Address, c.Port) }
	if pair == nil || path.Local != addr(pair.Remote) || path.Remote != addr(pair.Local) {
		t.Fatal("ICE path")
	}
	remote := rendezvous.PathPayload{Local: path.Remote, Remote: path.Local}
	h.reply(rendezvous.KindVideoPath, 0, remote)
	select {
	case h.dc = <-opened:
	case <-h.ctx.Done():
		t.Fatal("input channel timeout")
	}
	d := h.dc
	if d.Label() != inputwire.Label || !d.Ordered() || d.MaxPacketLifeTime() != nil || d.MaxRetransmits() != nil || d.Transport() != h.pc.SCTP() || d.Transport().Transport() != h.sender.Transport() {
		t.Fatal("input channel binding")
	}
	// Deliberately withhold all RTP until the reciprocal input path.
	var ip rendezvous.PathPayload
	h.read(rendezvous.KindInputPath, &ip)
	if ip != path {
		t.Fatal("path changed")
	}
	if fault == "path" {
		remote.Remote = "127.0.0.1:1"
	}
	select {
	case <-h.displayOpened:
		t.Fatal("display opened before input proof")
	default:
	}
	h.reply(rendezvous.KindInputPath, 0, remote)
	if fault == "path" {
		h.rejected()
		return
	}
	h.installExecution()
	h.await("control_state", "waiting_visible_frame")
}

func (h *controlLoop) installExecution() {
	t := h.t
	h.execution = input.NewHostAt(&h.device, nil, h.tag.Epoch)
	slot := new(input.MobileSlot)
	mobile := slot.Open(&h.device, func(epoch uint64) bool { return h.verified && epoch == h.tag.Epoch }, func() bool { return true }, func() media.SourceGeometry { return h.geometry })
	loopbackCheck(t, h.execution.EnableMobile(mobile))
	h.execution.Grant()
	h.execution.CaptureChanged(input.Rect{Width: int32(h.geometry.EncodedW), Height: int32(h.geometry.EncodedH)})
	t.Cleanup(h.execution.Disconnect)
}

func (h *controlLoop) rejected() {
	h.read(rendezvous.KindBye, &rendezvous.ByePayload{})
	if err := h.session.Wait(); !errors.Is(err, rendezvous.ErrMobileScope) && !errors.Is(err, clientcore.ErrNegotiation) {
		h.t.Fatalf("unexpected error %v", err)
	}
	h.await("control_state", "revoked")
}

func (h *controlLoop) await(event, phase string) map[string]any {
	h.t.Helper()
	for {
		select {
		case raw := <-h.events:
			var m map[string]any
			loopbackCheck(h.t, json.Unmarshal([]byte(raw), &m))
			if strings.Contains(raw, "targetRef") || strings.Contains(raw, "proof") || strings.Contains(raw, "HWND") || strings.Contains(raw, "你好") {
				h.t.Fatal("private state exposed")
			}
			if m["event"] == event && (phase == "" || m["phase"] == phase) {
				return m
			}
		case <-time.After(2 * time.Second):
			h.t.Fatalf("missing %s %s, state %s", event, phase, h.session.State())
		}
	}
}

func (h *controlLoop) next(kind byte) []byte {
	h.t.Helper()
	select {
	case b := <-h.wire:
		if len(b) == 0 || b[0] != kind {
			h.t.Fatalf("expected input kind %d, length %d", kind, len(b))
		}
		return b
	case <-time.After(2 * time.Second):
		h.t.Fatalf("missing input kind %d state %s", kind, h.session.State())
	}
	return nil
}
func (h *controlLoop) dispatch(kind byte) {
	h.t.Helper()
	loopbackCheck(h.t, inputwire.Dispatch(h.execution, true, false, false, h.next(kind)))
}
func (h *controlLoop) guard(m inputwire.MobileGuard) {
	b, err := inputwire.EncodeMobileGuard(m, inputwire.HostToController)
	loopbackCheck(h.t, err)
	loopbackCheck(h.t, h.dc.Send(b))
}
func (h *controlLoop) readGuard(op byte) inputwire.MobileGuard {
	h.t.Helper()
	m, err := inputwire.DecodeMobileGuard(false, h.next(inputwire.MsgMobileGuard), inputwire.ControllerToHost)
	loopbackCheck(h.t, err)
	if m.Op != op || m.InputEpoch != h.tag.Epoch {
		h.t.Fatal("unexpected guard")
	}
	return m
}

func (h *controlLoop) lease(revoke bool) {
	t := h.t
	l := media.SourceLease{State: media.LeaseRevoked, MediaEpoch: 1, SourceRevision: h.geometry.SourceRevision, DisplayRevision: h.geometry.DisplayRevision}
	ssrc := uint32(h.sender.GetParameters().Encodings[0].SSRC)
	if !revoke {
		loopbackCheck(t, h.sender.SetReadDeadline(time.Now().Add(2*time.Second)))
		for l.ProbeSeq == 0 {
			packets, _, err := h.sender.ReadRTCP()
			loopbackCheck(t, err)
			for _, p := range packets {
				if app, ok := p.(*rtcp.ApplicationDefined); ok && app.Name == "LRLQ" {
					q, err := media.DecodeSourceLease(app.Data)
					if err != nil || app.SSRC != ssrc || q.State != media.LeaseQuery || q.MediaEpoch != 1 {
						t.Fatal("bad query")
					}
					l.State, l.ProbeSeq = media.LeaseRunning, q.ProbeSeq
				}
			}
		}
	}
	b, err := media.EncodeSourceLease(l)
	loopbackCheck(t, err)
	loopbackCheck(t, h.pc.WriteRTCP([]rtcp.Packet{&rtcp.ApplicationDefined{Name: "LRLS", SSRC: ssrc, Data: b}}))
}
func (h *controlLoop) present(tagged bool) {
	h.presentFrame(tagged, h.id.AUSeq == 0)
}

func (h *controlLoop) presentFrame(tagged, newConfig bool) {
	t := h.t
	idr := media.AppendNAL(nil, []byte{0x67, 0x64, 0, 0x34, 0xac, 0xb4, 0xf4, 0x03, 0xc5, 0x8b, 0xa8})
	if h.geometry.EncodedH == 2800 {
		// Level 5.1, 1264×2800 cropped to 1260×2800, 60 fps, two-picture DPB.
		idr = media.AppendNAL(nil, []byte{0x67, 0x64, 0, 0x33, 0xac, 0xb4, 0x02, 0x78, 0x0a, 0xff, 0x7c, 0xd4, 0x04, 0x04, 0x05, 0, 0, 3, 0, 1, 0, 0, 3, 0, 0x78, 0x8f, 0xee})
	}
	idr = media.AppendNAL(idr, []byte{0x68, 0xce, 0x3c, 0x80})
	idr = media.AppendNAL(idr, []byte{0x65, 0xb8, 0x4a, 0x0d, 0})
	idr = append(idr, bytes.Repeat([]byte{128}, 384)...)
	idr = append(idr, 0x80)
	wire := idr
	if tagged {
		var ok bool
		h.tag, ok = h.execution.IssueFrame()
		if !ok {
			t.Fatal("host not focused")
		}
		var err error
		wire, err = media.AttachSourceGeometry(wire, h.geometry)
		loopbackCheck(t, err)
		wire, err = media.AttachFrameTag(wire, media.FrameTag(h.tag))
		loopbackCheck(t, err)
	}
	payloads := new(codecs.H264Payloader).Payload(128, wire)
	seq := h.id.AUSeq + 1
	for i, b := range payloads {
		h.seq++
		loopbackCheck(t, h.track.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2, SequenceNumber: h.seq, Timestamp: uint32(seq) * 1500, Marker: i == len(payloads)-1}, Payload: b}))
	}
	if newConfig {
		select {
		case v := <-h.video:
			cfg, err := viewerwire.DecodeVideoConfig([]byte(v.config))
			loopbackCheck(t, err)
			if cfg.VisibleW != h.geometry.EncodedW || cfg.VisibleH != h.geometry.EncodedH {
				t.Fatalf("unexpected decoder config %+v", cfg)
			}
			ack, err := json.Marshal(viewerwire.ConfigAck{Epoch: cfg.Epoch, ConfigID: cfg.ConfigID, OK: true, Reason: "copied"})
			loopbackCheck(t, err)
			loopbackCheck(t, h.client.SendViewerFrame(frame(viewerwire.KindConfigAck, string(ack))))
		case <-time.After(2 * time.Second):
			t.Fatal("missing config")
		}
	}
	g := h.await("frame_geometry", "")
	if g["provisional"] == tagged || g["auSeq"] != decimal(seq) {
		t.Fatal("geometry mismatch")
	}
	var au media.AccessUnit
	select {
	case v := <-h.video:
		var err error
		au, err = viewerwire.DecodeAU2(v.au)
		loopbackCheck(t, err)
		if !bytes.Equal(au.Data, idr) || au.Tagged != tagged || au.Tag != (media.FrameTag{}) || au.ID.Seq != seq {
			t.Fatal("private SEI or wrong AU")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("missing AU")
	}
	h.id = viewerwire.PresentationID{AUSeq: seq, PresentID: seq, GeometryRevision: au.ID.Epoch, SourceRevision: au.ID.Epoch, DisplayRevision: au.ID.Epoch, WindowGeneration: 1, VisibilityEpoch: 1, FocusGeneration: 1}
	if tagged {
		h.id.SourceRevision, h.id.DisplayRevision = h.geometry.SourceRevision, h.geometry.DisplayRevision
	}
	if g["sourceRevision"] != decimal(h.id.SourceRevision) || g["displayRevision"] != decimal(h.id.DisplayRevision) || g["geometryRevision"] != decimal(h.id.GeometryRevision) {
		t.Fatal("incorrect geometry event")
	}
	body, err := viewerwire.EncodePresent3(viewerwire.Present3{PresentationID: h.id, PresentReceipt: viewerwire.PresentReceipt{Shown: true, Active: true, Tagged: tagged, Width: h.geometry.EncodedW, Height: h.geometry.EncodedH, Epoch: au.ID.Epoch, Seq: seq, ConfigID: au.ID.ConfigID, ReceivedNS: au.ReceivedNS, CaptureNS: au.CaptureNS}})
	loopbackCheck(t, err)
	loopbackCheck(t, h.client.SendViewerFrame(frame(viewerwire.KindPresent3, string(body))))
	if seq == 1 {
		h.dispatch(inputwire.MsgView)
	}
	if tagged {
		h.dispatch(inputwire.MsgPresented)
	}
}

func (h *controlLoop) pointer(down bool) error {
	b, err := viewerwire.EncodeMappedPointer(viewerwire.MappedPointer{PresentationID: h.id, X: 15, Y: 15, Button: 1, Down: down})
	loopbackCheck(h.t, err)
	return h.client.SendViewerFrame(frame(viewerwire.KindMappedPointer, string(b)))
}

func (h *controlLoop) activate() {
	t := h.t
	h.present(false)
	if h.pointer(true) == nil {
		t.Fatal("untagged control")
	}
	h.lease(false)
	h.await("source_state", "running")
	h.present(true)
	if h.pointer(true) == nil {
		t.Fatal("no foreground")
	}
	h.verifyForeground(1)
}

func (h *controlLoop) verifyForeground(request uint64) {
	t := h.t
	ref := inputwire.FrameRef{FrameSerial: h.tag.Serial, SourceRevision: h.geometry.SourceRevision, DisplayRevision: h.geometry.DisplayRevision}
	h.guard(inputwire.MobileGuard{Op: inputwire.OpForegroundChallenge, RequestSeq: request, InputEpoch: h.tag.Epoch, FrameRef: ref})
	m := h.await("foreground_challenge", "")
	h.must(fmt.Sprintf(`{"command":"submit_foreground","challengeId":%q,"presentId":%q,"auSeq":%q,"visibilityEpoch":"1","windowGeneration":"1","focusGeneration":"1"}`, m["challengeId"], m["presentId"], m["auSeq"]))
	r := h.readGuard(inputwire.OpForegroundReply)
	if r.FrameRef != ref || r.RequestSeq != request || r.PresentID != h.id.PresentID || !h.execution.ActivePresentation(r.InputEpoch) {
		t.Fatal("foreground binding")
	}
	h.verified = true
	h.await("foreground_verified", "")
	h.await("control_state", "active")
}

func activeLoop(t *testing.T, direct bool) *controlLoop {
	h := newControlLoop(t, direct)
	h.negotiate("")
	h.activate()
	return h
}

func exerciseInput(t *testing.T, direct bool) {
	h := activeLoop(t, direct)
	for _, down := range []bool{true, false} {
		loopbackCheck(t, h.pointer(down))
		h.dispatch(inputwire.MsgInput)
		k, err := viewerwire.EncodeInputEvent2(viewerwire.InputEvent2{PresentationID: h.id, Kind: "key", Code: 4, Down: down})
		loopbackCheck(t, err)
		loopbackCheck(t, h.client.SendViewerFrame(frame(viewerwire.KindInputEvent2, string(k))))
		h.dispatch(inputwire.MsgInput)
	}
	s := h.device.State()
	if !s.Neutral() || s.Applied != 5 || s.X != 65535 || s.Y != 65535 {
		t.Fatal("mapped device state")
	}
	loopbackCheck(t, h.client.SendViewerFrame(frame(viewerwire.KindClearInput, "{}")))
	if h.pointer(true) == nil {
		t.Fatal("input survived clear")
	}
	h.read(rendezvous.KindBye, &rendezvous.ByePayload{})
}
func TestControlE2EWSSFourLegs(t *testing.T)    { exerciseInput(t, false) }
func TestControlE2EDirectFourLegs(t *testing.T) { exerciseInput(t, true) }
func TestControlE2EUntaggedBootstrapThenTagged(t *testing.T) {
	h := activeLoop(t, true)
	h.dispatch(inputwire.MsgHeartbeat)
	h.lease(false)
	h.present(true)
	loopbackCheck(t, h.pointer(true))
	h.dispatch(inputwire.MsgInput)
}
func TestControlE2EUntaggedForeverNeverAuthorizes(t *testing.T) {
	h := newControlLoop(t, true)
	h.negotiate("")
	for range 4 {
		h.present(false)
		if h.pointer(true) == nil {
			t.Fatal("unauthorized")
		}
	}
	select {
	case <-h.wire:
		t.Fatal("unexpected proof or input")
	case <-time.After(40 * time.Millisecond):
	}
}
func TestControlE2ELegacyHostFallsBackReadOnly(t *testing.T) {
	h := newControlLoop(t, false)
	h.negotiate("legacy")
	old := h.sid
	loopbackWait(t, h.ctx, "idle", func() bool { return strings.Contains(h.client.status(), `"state":"idle"`) })
	h.must(fmt.Sprintf(`{"command":"connect","peer":%q}`, h.host.DeviceID))
	h.sid = ""
	var hello rendezvous.VideoHello
	h.read(rendezvous.KindHello, &hello)
	if old == h.sid || !hello.ReadOnly || hello.HasMobileFields() {
		t.Fatal("unsafe fallback")
	}
	h.reply(rendezvous.KindReady, 0, rendezvous.VideoReady{})
	var offer rendezvous.SDPPayload
	h.read(rendezvous.KindOffer, &offer)
	loopbackCheck(t, clientcore.ValidateVideoOnlySDP(offer.SDP))
}
func TestControlE2EMissingCapabilityEachLeg(t *testing.T) {
	for _, fault := range []string{"scope", "geometry", "lease", "foreground", "proof", "half_text"} {
		t.Run(fault, func(t *testing.T) { newControlLoop(t, true).negotiate(fault) })
	}
	for k := range (rendezvous.MobileScope{OrdinaryOnly: true, Text: true}).Caps() {
		t.Run(k, func(t *testing.T) { newControlLoop(t, true).negotiate("answer/" + k) })
	}
}
func TestControlE2EDesktopWithoutText(t *testing.T) {
	h := newControlLoop(t, true)
	h.negotiate("s2")
	h.activate()
	if h.client.Request(`{"command":"bind_text_target","editorGeneration":"1","presentId":"2"}`) == success {
		t.Fatal("text without paired caps")
	}
	loopbackCheck(t, h.pointer(true))
	h.dispatch(inputwire.MsgInput)
}
func TestControlE2EInputPathMismatch(t *testing.T) { newControlLoop(t, true).negotiate("path") }
func TestControlE2EForegroundKillWhileDragging(t *testing.T) {
	h := activeLoop(t, true)
	loopbackCheck(t, h.pointer(true))
	h.dispatch(inputwire.MsgInput)
	if h.device.State().Neutral() {
		t.Fatal("not dragging")
	}
	loopbackCheck(t, h.client.SetForeground(false))
	if h.pointer(false) == nil {
		t.Fatal("background release accepted")
	}
	h.read(rendezvous.KindBye, &rendezvous.ByePayload{})
	h.execution.Disconnect()
	loopbackWait(t, h.ctx, "cleanup", func() bool { return h.device.State().Neutral() })
}
func TestControlE2EOrdinaryDesktopRevocation(t *testing.T) {
	h := activeLoop(t, true)
	h.lease(true)
	h.await("control_state", "revoked")
	if h.pointer(true) == nil {
		t.Fatal("regrant")
	}
}

const commitJSON = `{"command":"submit_text_commit","editorGeneration":"1","editRevision":"1","actionID":"5","presentId":"2","text":"你好🤝"}`

func (h *controlLoop) prepare() (*input.TextGuard, inputwire.MobileGuard) {
	t := h.t
	guard := input.NewTextGuard(new(input.TextLimit), inputwire.ValidateInteractiveTextInput)
	h.must(`{"command":"bind_text_target","editorGeneration":"1","presentId":"2"}`)
	bind := h.readGuard(inputwire.OpBindTarget)
	ref, status := guard.BindTarget(time.Now(), 42)
	h.guard(inputwire.MobileGuard{Op: inputwire.OpTargetBound, RequestSeq: bind.RequestSeq, InputEpoch: bind.InputEpoch, Status: status, TargetRef: ref, RemainingMS: 30000})
	h.await("text_state", "bound")
	h.must(commitJSON)
	p := h.readGuard(inputwire.OpPrepareText)
	if p.RequestSeq <= bind.RequestSeq || p.FrameRef != bind.FrameRef || p.TargetRef != ref || p.ByteCount != 10 || p.UnitCount != 4 {
		t.Fatal("prepare mismatch")
	}
	return guard, p
}
func (h *controlLoop) ready(guard *input.TextGuard, p inputwire.MobileGuard, target uint64) inputwire.MobileGuard {
	ms, status := guard.PrepareText(time.Now(), target, p.TargetRef, input.TextPreparation{Request: p.RequestSeq, Serial: p.Serial, Bytes: p.ByteCount, Units: p.UnitCount})
	m := inputwire.MobileGuard{Op: inputwire.OpTextReady, RequestSeq: p.RequestSeq, Serial: p.Serial, InputEpoch: p.InputEpoch, RemainingMS: ms, Status: status}
	h.guard(m)
	return m
}

func TestControlE2EUnicodeCommitExactlyOnce(t *testing.T) {
	h := activeLoop(t, false)
	g, p := h.prepare()
	ready := h.ready(g, p, 42)
	h.guard(ready)
	c, err := inputwire.DecodeTextCommit(false, h.next(inputwire.MsgTextCommit))
	loopbackCheck(t, err)
	req, status := g.Consume(time.Now(), 42, c.CommitSerial, c.UTF8)
	if req != p.RequestSeq || status != 0 || string(c.UTF8) != "你好🤝" || c.InputEpoch != h.tag.Epoch {
		t.Fatal("commit mismatch")
	}
	h.guard(inputwire.MobileGuard{Op: inputwire.OpTextResult, InputEpoch: c.InputEpoch, RequestSeq: req, Serial: c.CommitSerial, Status: status})
	h.await("text_state", "ok")
	if h.client.Request(commitJSON) == success {
		t.Fatal("replay")
	}
	h.must(`{"command":"cancel_text_target","editorGeneration":"1"}`)
	if !g.CancelTarget(h.readGuard(inputwire.OpCancelTarget).TargetRef) {
		t.Fatal("cancel")
	}
}
func TestControlE2ETextFocusChangedBeforeCommit(t *testing.T) {
	h := activeLoop(t, true)
	g, p := h.prepare()
	h.ready(g, p, 43)
	h.await("text_state", "target_changed")
	select {
	case <-h.wire:
		t.Fatal("commit after focus change")
	case <-time.After(30 * time.Millisecond):
	}
}
func TestControlE2EDisconnectWithPendingText(t *testing.T) {
	h := activeLoop(t, true)
	h.prepare()
	h.must(`{"command":"disconnect"}`)
	h.await("text_state", "cancelled")
	h.read(rendezvous.KindBye, &rendezvous.ByePayload{})
	loopbackCheck(t, h.session.Wait())
	if h.client.Request(commitJSON) == success {
		t.Fatal("pending commit survived")
	}
	for len(h.wire) > 0 {
		if (<-h.wire)[0] == inputwire.MsgTextCommit {
			t.Fatal("unprepared commit")
		}
	}
}
