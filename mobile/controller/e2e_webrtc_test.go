package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"

	"landremote/internal/clientcore"
	"landremote/internal/media"
	"landremote/internal/rendezvous"
	"landremote/internal/viewerwire"
)

func loopbackCheck(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func loopbackWait(t *testing.T, ctx context.Context, what string, ready func() bool) {
	t.Helper()
	for !ready() {
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", what, ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// Limit the leak check to the network and session workers. The test runner
// and OS may independently start long-lived goroutines during the test.
func checkLoopbackDrain(t *testing.T) {
	t.Helper()
	stacks := make([]byte, 1<<20)
	deadline := time.Now().Add(3 * time.Second)
	for {
		n := runtime.Stack(stacks, true)
		if n == len(stacks) {
			t.Fatal("incomplete goroutine snapshot")
		}
		var live []string
		for _, s := range strings.Split(string(stacks[:n]), "\n\n")[1:] {
			if strings.Contains(s, "github.com/pion/") || strings.Contains(s, "landremote/internal/rendezvous.") ||
				strings.Contains(s, "landremote/internal/clientcore.") || strings.Contains(s, "landremote/mobile/controller.") {
				live = append(live, s)
			}
		}
		if len(live) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("workers still running after close:\n%s", strings.Join(live, "\n"))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func pairLoopback(t *testing.T, ctx context.Context, c *Client, cfg rendezvous.ClientConfig, srv *rendezvous.Server) (controller, host rendezvous.PeerRecord) {
	t.Helper()
	code, err := rendezvous.GeneratePairCode()
	loopbackCheck(t, err)
	type result struct {
		rendezvous.PairResult
		err error
	}
	done := make(chan result, 1)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	hint := cfg.Identity.DeviceID
	if srv != nil {
		go func() {
			r, err := rendezvous.RunPairHost(ctx, cfg, code, "Test host", 30*time.Second)
			done <- result{r, err}
		}()
		loopbackWait(t, ctx, "pairing host to authenticate", func() bool { return srv.OnlineCount() == 1 })
	} else {
		listening := make(chan string, 1)
		go func() {
			r, err := rendezvous.RunDirectPairHost(ctx, rendezvous.DirectPairHostConfig{
				Identity: cfg.Identity, Code: code, Label: "Test host", ListenAddr: "127.0.0.1:0",
				OnListening: func(addr net.Addr, _ string) { listening <- addr.String() },
			})
			done <- result{r, err}
		}()
		select {
		case hint = <-listening:
		case r := <-done:
			t.Fatal("direct pairing listener", r.err)
		}
	}
	var paired struct {
		OK     bool
		PeerID string `json:"peer_id"`
		SAS    string
	}
	request := fmt.Sprintf(`{"command":"pair","code":%q,"host_hint":%q}`, code, hint)
	response := c.Request(request)
	// OnlineCount becomes visible just before the host's PAIR_OPEN can
	// arrive. A join that wins that race leaves the single-use slot intact.
	// Retry only while RunPairHost is still waiting for the controller.
	for retries := 0; srv != nil && response == `{"ok":false,"error":"pair_failed"}` && retries < 2; retries++ {
		select {
		case r := <-done:
			t.Fatal("pairing host returned before a successful join", r.err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		default:
			response = c.Request(request)
		}
	}
	loopbackCheck(t, json.Unmarshal([]byte(response), &paired))
	if !paired.OK || paired.PeerID != cfg.Identity.DeviceID || len(paired.SAS) != 6 {
		t.Fatal("pairing did not return the expected host and SAS")
	}
	resultHost := <-done
	loopbackCheck(t, resultHost.err)
	var listing struct {
		OK       bool
		DeviceID string `json:"device_id"`
		Peers    []rendezvous.PeerRecord
	}
	loopbackCheck(t, json.Unmarshal([]byte(c.Request(`{"command":"list_peers"}`)), &listing))
	if !listing.OK || len(listing.Peers) != 1 || listing.Peers[0].DeviceID != paired.PeerID ||
		listing.DeviceID != resultHost.Peer.DeviceID || resultHost.Peer.Role != rendezvous.RoleController || paired.SAS != resultHost.SAS {
		t.Fatal("paired identities or short authentication strings disagree")
	}
	return resultHost.Peer, listing.Peers[0]
}

func connectLoopback(t *testing.T, c *Client, dir, hostID string, profile rendezvous.SignalProfile) *clientcore.Session {
	t.Helper()
	profile.ID, profile.Name = "loopback", "Loopback"
	profile.AllowedCIDRs = []string{"127.0.0.0/8"}
	loopbackCheck(t, rendezvous.NewProfileStore(dir).Save(rendezvous.ProfileConfig{DefaultProfileID: profile.ID, Profiles: []rendezvous.SignalProfile{profile}}))
	if c.Request(`{"command":"set_profile","profile":"loopback"}`) != success || !strings.Contains(c.Request(budgetRequest), `"ok":true`) {
		t.Fatal("profile or verified budget rejected")
	}
	loopbackCheck(t, c.SetForeground(true))
	if reply := c.Request(fmt.Sprintf(`{"command":"connect","peer":%q}`, hostID)); reply != success {
		t.Fatal(reply)
	}
	session := c.runtime.Current()
	if session == nil {
		t.Fatal("connect did not start a session")
	}
	t.Cleanup(func() {
		if t.Failed() && session.State() == clientcore.Closed {
			t.Log("session ended with", session.Wait())
		}
	})
	return session
}

func answerLoopback(t *testing.T, ctx context.Context, offer string) (*webrtc.PeerConnection, *webrtc.TrackLocalStaticRTP, *webrtc.RTPSender) {
	t.Helper()
	var settings webrtc.SettingEngine
	settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	settings.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	settings.SetIncludeLoopbackCandidate(true)
	settings.SetIPFilter(net.IP.IsLoopback)
	settings.SetRemoteIPFilter(net.IP.IsLoopback)
	codec := webrtc.RTPCodecCapability{
		MimeType: webrtc.MimeTypeH264, ClockRate: 90000,
		SDPFmtpLine:  "packetization-mode=1;profile-level-id=640034;level-asymmetry-allowed=1",
		RTCPFeedback: []webrtc.RTCPFeedback{{Type: "nack"}, {Type: "nack", Parameter: "pli"}},
	}
	var m webrtc.MediaEngine
	loopbackCheck(t, m.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: codec, PayloadType: 96}, webrtc.RTPCodecTypeVideo))
	pc, err := webrtc.NewAPI(webrtc.WithMediaEngine(&m), webrtc.WithSettingEngine(settings)).NewPeerConnection(webrtc.Configuration{})
	loopbackCheck(t, err)
	t.Cleanup(func() { loopbackCheck(t, pc.GracefulClose()) })
	track, err := webrtc.NewTrackLocalStaticRTP(codec, "screen", "host")
	loopbackCheck(t, err)
	_, err = pc.AddTransceiverFromTrack(track, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
	loopbackCheck(t, err)
	loopbackCheck(t, pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}))
	answer, err := pc.CreateAnswer(nil)
	loopbackCheck(t, err)
	gathered := webrtc.GatheringCompletePromise(pc)
	loopbackCheck(t, pc.SetLocalDescription(answer))
	select {
	case <-gathered:
	case <-ctx.Done():
		t.Fatal("ICE gathering timed out")
	}
	if len(pc.GetTransceivers()) != 1 || len(pc.GetSenders()) != 1 || !strings.Contains(answer.SDP, "a=sendonly") {
		t.Fatal("expected exactly one send-only host track")
	}
	return pc, track, pc.GetSenders()[0]
}

type loopbackEvent struct {
	config, budget string
	au             []byte
}

func TestMobileControllerEndToEndWebRTCH264Loopback(t *testing.T) {
	t.Cleanup(func() { checkLoopbackDrain(t) })
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	const token = "mobile-loopback-enrollment"
	srv := rendezvous.NewServer(rendezvous.ServerConfig{EnrollmentToken: token})
	tls := httptest.NewTLSServer(srv.Handler())
	defer tls.Close()
	defer srv.CloseAll()
	hostID, err := rendezvous.NewEphemeralIdentity()
	loopbackCheck(t, err)
	cfg := rendezvous.ClientConfig{URL: "wss://" + tls.Listener.Addr().String() + "/v1/ws",
		Token: token, CertPin: rendezvous.CertFingerprint(tls.Certificate()), Identity: hostID}

	video := make(chan loopbackEvent, 8)
	submits := 0
	events := &callbacks{
		config: func(config, budget string) { video <- loopbackEvent{config: config, budget: budget} },
		au: func(b []byte) int32 {
			submits++
			video <- loopbackEvent{au: bytes.Clone(b)}
			if submits == 3 {
				return 1 // simulate decoder overload on the second delta
			}
			return 0
		},
	}
	dir := t.TempDir()
	c, err := NewClientWithSecrets(dir, newMemorySecrets(), events)
	loopbackCheck(t, err)
	defer c.Close()
	if c.Request(fmt.Sprintf(`{"command":"configure_signal","url":%q,"cert_pin":%q,"token":%q}`, cfg.URL, cfg.CertPin, token)) != success {
		t.Fatal("configure_signal failed")
	}
	controller, _ := pairLoopback(t, ctx, c, cfg, srv)
	t.Log("Pinned WSS and Ed25519 pairing verified on both peers")
	pub, err := controller.PublicKey()
	loopbackCheck(t, err)
	host, err := rendezvous.StartClient(ctx, cfg)
	loopbackCheck(t, err)
	defer host.Close()
	loopbackCheck(t, host.WaitConnected(ctx))
	session := connectLoopback(t, c, dir, hostID.DeviceID, rendezvous.SignalProfile{Mode: rendezvous.ModeSignalServer,
		URL: cfg.URL, TLSPolicy: rendezvous.TLSPinnedCert, CertPinSHA256: cfg.CertPin, TokenRequired: true})
	var id string
	var epoch uint64
	read := func(kind string, dst any) rendezvous.Envelope {
		t.Helper()
		select {
		case msg := <-host.Incoming():
			e := msg.Envelope
			loopbackCheck(t, rendezvous.VerifyEnvelope(e, pub, controller.DeviceID, hostID.DeviceID, time.Now()))
			if id == "" {
				id, epoch = e.SessionID, e.Epoch
			}
			want := epoch
			if kind == rendezvous.KindBye {
				want++
			}
			if msg.From != controller.DeviceID || e.Kind != kind || e.SessionID != id || e.Epoch != want {
				t.Fatalf("unexpected %s envelope while waiting for %s", e.Kind, kind)
			}
			loopbackCheck(t, json.Unmarshal(e.Payload, dst))
			return e
		case <-ctx.Done():
			t.Fatalf("awaiting %s, session %s", kind, session.State())
			return rendezvous.Envelope{}
		}
	}
	reply := func(e rendezvous.Envelope, kind string, payload any) {
		t.Helper()
		signed, err := rendezvous.SignEnvelope(hostID, controller.DeviceID, kind, id, epoch, e.Attempt, payload, time.Now())
		loopbackCheck(t, err)
		loopbackCheck(t, host.SendRelay(controller.DeviceID, signed))
	}
	var hello rendezvous.VideoHello
	e := read(rendezvous.KindHello, &hello)
	if !hello.Video || !hello.ReadOnly || hello.Audio || hello.VideoV2 == nil || len(hello.VideoV2.Formats) != 1 {
		t.Fatal("expected a single read-only video format")
	}
	f := hello.VideoV2.Formats[0]
	if f.Codec != "h264" || f.MaxWidth != 1920 || f.MaxHeight != 1080 || f.MaxFPS != 60 || !f.FrameProof {
		t.Fatal("negotiation lost budget or frame proof")
	}
	selection := &rendezvous.VideoReadyV2{SelectionID: "loopback", Format: f, Digest: f.Digest()}
	reply(e, rendezvous.KindReady, rendezvous.VideoReadyPayload{VideoV2: selection})
	var offer rendezvous.SDPPayload
	e = read(rendezvous.KindOffer, &offer)
	loopbackCheck(t, rendezvous.VerifyVideoSDPAgreement(selection, offer.VideoV2))
	loopbackCheck(t, clientcore.ValidateVideoOnlySDP(offer.SDP))
	if !strings.Contains(offer.SDP, "a=recvonly") || !strings.Contains(offer.SDP, "H264/90000") ||
		strings.Count(offer.SDP, "a=rtpmap:") != 1 || offer.ControlMode != "" || len(offer.Caps) != 0 {
		t.Fatal("offer exceeded H.264 receive-only permissions")
	}
	pc, track, sender := answerLoopback(t, ctx, offer.SDP)
	reply(e, rendezvous.KindAnswer, rendezvous.SDPPayload{SDP: pc.LocalDescription().SDP, VideoV2: offer.VideoV2})
	var path rendezvous.PathPayload
	e = read(rendezvous.KindVideoPath, &path)
	loopbackWait(t, ctx, "host DTLS", func() bool { return pc.ConnectionState() == webrtc.PeerConnectionStateConnected })
	// Sign the endpoints actually observed by the host, independently of the controller.
	pair, err := sender.Transport().ICETransport().GetSelectedCandidatePair()
	loopbackCheck(t, err)
	if pair == nil || pair.Local.Address != "127.0.0.1" || pair.Remote.Address != "127.0.0.1" {
		t.Fatal("ICE escaped the loopback profile")
	}
	addr := func(p *webrtc.ICECandidate) string { return fmt.Sprintf("%s:%d", p.Address, p.Port) }
	if path.Local != addr(pair.Remote) || path.Remote != addr(pair.Local) {
		t.Fatal("signed ICE path disagrees with host")
	}
	reply(e, rendezvous.KindVideoPath, rendezvous.PathPayload{Local: addr(pair.Local), Remote: addr(pair.Remote)})
	loopbackWait(t, ctx, "verified path", func() bool { return session.State() == clientcore.AwaitIDR })
	t.Log("Authenticated ICE/DTLS path verified for one recvonly H.264 track")

	present, idr := streamLoopback(t, ctx, c, session, track, video, epoch, f)
	checkLoopbackPLI(t, sender)
	c.mu.Lock()
	sink, owner, ports := c.sink, c.runtime, c.ports
	c.mu.Unlock()
	loopbackCheck(t, c.SetForeground(false))
	if sink == nil || sink.Submit(idr) != clientcore.ErrClosed || c.SendViewerFrame(present) == nil || session.State() == clientcore.Streaming {
		t.Fatal("background did not synchronously revoke delivery")
	}
	var bye rendezvous.ByePayload
	read(rendezvous.KindBye, &bye)
	loopbackCheck(t, c.Close())
	assertDrained(t, c)
	loopbackCheck(t, session.Wait())
	if len(video) != 0 || session.State() != clientcore.Closed || owner.Current() != nil || ports.current.Load() != nil {
		t.Fatal("delivery or session survived background and close")
	}
	host.Close()
	loopbackWait(t, ctx, "all WSS clients closed", func() bool { return srv.OnlineCount() == 0 })
	t.Log("Overload PLI, background fence, signed BYE and closed session verified")
}

func streamLoopback(t *testing.T, ctx context.Context, c *Client, session *clientcore.Session, track *webrtc.TrackLocalStaticRTP,
	video <-chan loopbackEvent, epoch uint64, f rendezvous.VideoFormat) ([]byte, media.AccessUnit) {
	next := func() loopbackEvent {
		t.Helper()
		select {
		case event := <-video:
			return event
		case <-time.After(3 * time.Second):
			t.Fatalf("missing video event, session %s", session.State())
			return loopbackEvent{}
		}
	}
	// High 5.2, 16x16 4:2:0, one reference and one I_PCM macroblock.
	// A low packet payload limit forces FU-A fragmentation of the IDR.
	idr := media.AppendNAL(nil, []byte{0x67, 0x64, 0, 0x34, 0xac, 0xb4, 0xf4, 0x03, 0xc5, 0x8b, 0xa8})
	idr = media.AppendNAL(idr, []byte{0x68, 0xce, 0x3c, 0x80})
	idr = media.AppendNAL(idr, []byte{0x65, 0xb8, 0x4a, 0x0d, 0})
	idr = append(idr, bytes.Repeat([]byte{128}, 384)...)
	idr = append(idr, 0x80)
	delta := media.AppendNAL(nil, []byte{0x41, 0xe2, 0x29, 0x40}) // one skipped P macroblock
	delta2 := media.AppendNAL(nil, []byte{0x41, 0xe4, 0x29, 0x40})
	var packetSeq uint16
	var payloader codecs.H264Payloader
	var config viewerwire.VideoConfig
	var present []byte
	var first media.AccessUnit
	for i, clean := range [][]byte{idr, delta, delta2} {
		seq := uint64(i + 1)
		tag := media.FrameTag{Epoch: epoch, Serial: seq, Proof: [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}}
		wire, err := media.AttachFrameTag(clean, tag)
		loopbackCheck(t, err)
		payloads := payloader.Payload(128, wire)
		if i == 0 && (len(payloads) < 4 || payloads[0][0]&31 != 24 || payloads[1][0]&31 != 6 || payloads[2][0]&31 != 28) {
			t.Fatal("test must exercise STAP-A, single SEI and FU-A")
		}
		ts := uint32(0xfffffff0) + uint32(i)*1500
		for j, data := range payloads {
			packetSeq++
			loopbackCheck(t, track.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2, SequenceNumber: packetSeq, Timestamp: ts, Marker: j == len(payloads)-1}, Payload: data}))
		}
		if i == 0 {
			ev := next()
			config, err = viewerwire.DecodeVideoConfig([]byte(ev.config))
			loopbackCheck(t, err)
			var budget clientcore.DecodeBudget
			loopbackCheck(t, json.Unmarshal([]byte(ev.budget), &budget))
			if config.Epoch != epoch || config.ConfigID != 1 || config.Codec != "h264" || config.Framing != "annexb" ||
				config.VisibleW != 16 || config.VisibleH != 16 || budget.MaxWidth != f.MaxWidth || budget.MaxAU != f.MaxAU || len(video) != 0 {
				t.Fatal("invalid config, budget or AU delivered before ACK")
			}
			ack, err := json.Marshal(viewerwire.ConfigAck{ConfigID: config.ConfigID, Epoch: epoch, OK: true, Reason: "copied"})
			loopbackCheck(t, err)
			loopbackCheck(t, c.SendViewerFrame(frame(viewerwire.KindConfigAck, string(ack))))
		}
		packet := next().au
		au, err := viewerwire.DecodeAU2(packet)
		loopbackCheck(t, err)
		want := media.AUIdentity{Epoch: epoch, ConfigID: 1, Seq: seq}
		if au.ID != want || au.RawRTP90k != ts || au.Keyframe != (i == 0) || !au.Tagged || au.Tag != (media.FrameTag{}) ||
			bytes.Contains(packet, tag.Proof[:]) || !bytes.Equal(au.Data, clean) {
			t.Fatalf("incorrect identity, timing, frame bytes or exposed proof at sequence %d", seq)
		}
		if i == 0 {
			first = au
			body, err := json.Marshal(viewerwire.PresentReceipt{Shown: true, Active: true, Tagged: true, Width: config.VisibleW, Height: config.VisibleH,
				Seq: seq, Epoch: epoch, ConfigID: config.ConfigID, ReceivedNS: au.ReceivedNS, CaptureNS: au.CaptureNS})
			loopbackCheck(t, err)
			present = frame(viewerwire.KindPresent2, string(body))
			loopbackCheck(t, c.SendViewerFrame(present))
			loopbackWait(t, ctx, "Present2 accepted", func() bool { return session.State() == clientcore.Streaming })
		}
	}
	t.Logf("ConfigAck 32 → AU 31 → Present2 33, epoch %d config 1 sequences 1–3, STAP-A/FU-A and stripped SEI verified", epoch)
	return present, first
}

func checkLoopbackPLI(t *testing.T, sender *webrtc.RTPSender) {
	t.Helper()
	loopbackCheck(t, sender.SetReadDeadline(time.Now().Add(2*time.Second)))
	ssrc := uint32(sender.GetParameters().Encodings[0].SSRC)
	for {
		packets, _, err := sender.ReadRTCP()
		loopbackCheck(t, err)
		for _, packet := range packets {
			if p, ok := packet.(*rtcp.PictureLossIndication); ok && p.MediaSSRC == ssrc {
				return
			}
		}
	}
}

func TestMobileControllerDirectRevocationDuringHello(t *testing.T) {
	t.Cleanup(func() { checkLoopbackDrain(t) })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	id, err := rendezvous.NewEphemeralIdentity()
	loopbackCheck(t, err)
	dir := t.TempDir()
	c, err := NewClientWithSecrets(dir, newMemorySecrets(), &callbacks{})
	loopbackCheck(t, err)
	defer c.Close()
	controller, pinned := pairLoopback(t, ctx, c, rendezvous.ClientConfig{Identity: id}, nil)

	// The one-shot pairing listener is gone. Move the same identity to a
	// fresh endpoint and hold the signed HELLO open while revoking it.
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	loopbackCheck(t, err)
	defer ln.Close()
	deadline, _ := ctx.Deadline()
	loopbackCheck(t, ln.SetDeadline(deadline))
	listener, err := rendezvous.NewDirectListener(ln, rendezvous.DirectConfig{
		Identity: id, IOTimeout: 3 * time.Second,
		AuthorizePeer: func(peer string) bool { return peer == controller.DeviceID },
	})
	loopbackCheck(t, err)
	addr := ln.Addr().(*net.TCPAddr)
	if c.Request(fmt.Sprintf(`{"command":"configure_signal","url":"tcp://%s"}`, addr)) != success {
		t.Fatal("direct signal configuration rejected")
	}
	profile := rendezvous.SignalProfile{Mode: rendezvous.ModeDirectEndpoint, Endpoints: []rendezvous.DirectEndpointSpec{
		{Host: addr.IP.String(), Port: addr.Port, Transport: rendezvous.TransportTCP},
	}}
	session := connectLoopback(t, c, dir, id.DeviceID, profile)
	conn, err := listener.Accept()
	loopbackCheck(t, err)
	defer conn.Close()
	e, err := conn.ReadEnvelope()
	loopbackCheck(t, err)
	if e.Kind != rendezvous.KindHello || e.From != controller.DeviceID || session.State() != clientcore.Negotiating {
		t.Fatal("expected authenticated direct HELLO")
	}
	if c.Request(fmt.Sprintf(`{"command":"revoke_peer","peer_id":%q}`, id.DeviceID)) != success {
		t.Fatal("revocation failed")
	}
	if state := session.State(); state != clientcore.Closing && state != clientcore.Closed {
		t.Fatalf("revocation left session in %s", state)
	}
	old, err := json.Marshal(pinned)
	loopbackCheck(t, err)
	for _, request := range []string{
		fmt.Sprintf(`{"command":"connect","peer":%q}`, id.DeviceID),
		fmt.Sprintf(`{"command":"upsert_peer","peer":%s}`, old),
	} {
		if response := c.Request(request); response != `{"ok":false,"error":"peer_revoked"}` {
			t.Fatalf("revoked credential returned %s", response)
		}
	}
	loopbackCheck(t, session.Wait())
	loopbackCheck(t, c.Close())
	assertDrained(t, c)
	t.Log("Direct pairing, signed HELLO, immediate revocation and stale credential rejection verified")
}
