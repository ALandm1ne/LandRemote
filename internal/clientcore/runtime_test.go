package clientcore

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/netip"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"landremote/internal/media"
	"landremote/internal/rendezvous"
	"landremote/internal/viewerwire"
)

// No network, key files or platform services. Exercise the same signed
// messages and nonce checks as a real pair with two ephemeral identities.
type testLink struct {
	PeerRepository
	SignalTransport
	host, client                              *rendezvous.Identity
	incoming                                  chan rendezvous.RelayMessage
	units                                     chan media.AccessUnit
	checks, revokeAt                          int
	opens, releases, plis, byes               atomic.Int32
	legacy, badSignature, badPath, extraMedia bool
	waitBye, blockHello                       bool
}
type testSink struct {
	events                  chan ViewerEvent
	received                []media.AccessUnit
	configs                 []VideoConfig
	reject, stall, overload bool
	closeCount              int
	blocked                 chan struct{}
}

func newTestLink(t *testing.T) (*Runtime, *testLink, Request) {
	t.Helper()
	client, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	host, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	l := &testLink{host: host, client: client, incoming: make(chan rendezvous.RelayMessage, 4), units: make(chan media.AccessUnit, 4)}
	r := NewRuntime(Ports{Identity: client, Repository: l, Signal: l, Factory: l, Policy: l})
	return r, l, Request{PeerID: host.DeviceID, Hardware: budgetTestHardware(), Sink: &testSink{events: make(chan ViewerEvent, 4)}}
}

func (l *testLink) CheckAllowed(peer string) (rendezvous.PeerRecord, ed25519.PublicKey, error) {
	l.checks++
	revoked := l.revokeAt != 0 && l.checks >= l.revokeAt
	return rendezvous.PeerRecord{DeviceID: peer, PubKey: base64.StdEncoding.EncodeToString(l.host.Public),
		Role: rendezvous.RoleHost, PairedAt: 10, Revoked: &revoked}, l.host.Public, nil
}
func (l *testLink) Resolve(context.Context, string) (NetworkPolicySnapshot, error) {
	return NetworkPolicySnapshot{Mode: LegacyLAN, LocalEndpoint: netip.MustParseAddr("192.168.0.2")}, nil
}
func (l *testLink) Incoming() <-chan rendezvous.RelayMessage { return l.incoming }
func (l *testLink) Watch(string)                             {}
func (l *testLink) WaitConnected(context.Context) error      { return nil }
func (l *testLink) SendRelayContext(ctx context.Context, peer string, e rendezvous.Envelope) error {
	want := uint64(1)
	if e.Kind == rendezvous.KindBye {
		want++
	}
	if e.Epoch != want {
		return rendezvous.ErrStaleEpoch
	}
	if err := rendezvous.VerifyEnvelope(e, l.client.Public, l.client.DeviceID, peer, time.Now()); err != nil {
		return err
	}
	var reply any
	var kind string
	switch e.Kind {
	case rendezvous.KindHello:
		if l.blockHello {
			<-ctx.Done()
			return ctx.Err()
		}
		var hello rendezvous.VideoHello
		if json.Unmarshal(e.Payload, &hello) != nil || !hello.ReadOnly || !hello.Video || hello.VideoV2 == nil || len(hello.VideoV2.Formats) != 1 {
			return ErrNegotiation
		}
		f := hello.VideoV2.Formats[0]
		ready := rendezvous.VideoReady{}
		if !l.legacy {
			ready.VideoV2 = &rendezvous.VideoReadyV2{SelectionID: "test", Format: f, Digest: f.Digest()}
		}
		reply, kind = ready, rendezvous.KindReady
	case rendezvous.KindOffer:
		var offer rendezvous.SDPPayload
		if json.Unmarshal(e.Payload, &offer) != nil || offer.ControlMode != "" || len(offer.Caps) != 0 {
			return ErrNegotiation
		}
		offer.SDP = "m=video 9 UDP/TLS/RTP/SAVPF 96\r\na=sendonly\r\n"
		if l.extraMedia {
			offer.SDP += "m=application 0 UDP/DTLS/SCTP webrtc-datachannel\r\n"
		}
		reply, kind = offer, rendezvous.KindAnswer
	case rendezvous.KindVideoPath:
		local := "192.168.0.3:9999"
		if l.badPath {
			local = "192.168.0.3:9998"
		}
		reply, kind = rendezvous.PathPayload{Local: local, Remote: "192.168.0.2:9999"}, rendezvous.KindVideoPath
	case rendezvous.KindBye:
		l.byes.Add(1)
		if l.waitBye {
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	default:
		return ErrNegotiation
	}
	resp, err := rendezvous.SignEnvelope(l.host, e.From, kind, e.SessionID, e.Epoch, e.Attempt, reply, time.Now())
	if err != nil {
		return err
	}
	if l.badSignature {
		resp.Sig = ""
	}
	select {
	case l.incoming <- rendezvous.RelayMessage{From: l.host.DeviceID, Envelope: resp}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (l *testLink) Open(ctx context.Context, c ApprovedConnectionContext) (Peer, func(), error) {
	l.opens.Add(1)
	if c.PeerID != l.host.DeviceID || c.SelectedFormat.MaxFPS > 60 || c.SelectedFormat.Codec != "h264" {
		return nil, nil, ErrNegotiation
	}
	return l, func() { l.releases.Add(1) }, nil
}
func (l *testLink) Offer(context.Context) (string, error) {
	return "m=video 9 UDP/TLS/RTP/SAVPF 96\r\na=recvonly\r\n", nil
}
func (l *testLink) ApplyAnswer(context.Context, string) (rendezvous.PathPayload, error) {
	return rendezvous.PathPayload{Local: "192.168.0.2:9999", Remote: "192.168.0.3:9999"}, nil
}
func (l *testLink) Units() <-chan media.AccessUnit   { return l.units }
func (l *testLink) RequestPLI(context.Context) error { l.plis.Add(1); return nil }

func (v *testSink) Capabilities(context.Context) (media.DecodeCaps, media.PresentAttestationCaps, error) {
	return media.DecodeCaps{Codecs: map[string]media.CodecCaps{"h264": {NV12: true}}, MaxWidth: 1920, MaxHeight: 1080, MaxFPS: 60, MaxDPB: 8}, media.PresentAttestationCaps{}, nil
}
func (v *testSink) Events() <-chan ViewerEvent { return v.events }
func (v *testSink) Reset(uint64)               {}
func (v *testSink) Configure(ctx context.Context, c VideoConfig, b DecodeBudget) error {
	v.configs = append(v.configs, c)
	if !v.stall {
		v.events <- ViewerEvent{Ack: &viewerwire.ConfigAck{OK: !v.reject, Epoch: c.Epoch, ConfigID: c.ConfigID}}
	}
	return nil
}
func (v *testSink) Submit(au media.AccessUnit) error {
	if v.blocked != nil {
		<-v.blocked
	}
	if v.overload {
		v.overload = false
		return ErrOverloaded
	}
	v.received = append(v.received, au)
	return nil
}
func (v *testSink) Close() error { v.closeCount++; return nil }

func testStart(t *testing.T, r *Runtime, req Request) *Session {
	t.Helper()
	s, err := r.Start(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Wait()
	return s
}

func testIDR(t *testing.T) []byte {
	t.Helper()
	data, err := hex.DecodeString("000000016764002aacb403c0113f2a0000000168ce3c800000000165b84a80")
	if err != nil {
		t.Fatal(err)
	}
	return data
}
func testReceipt(au media.AccessUnit) *viewerwire.PresentReceipt {
	return &viewerwire.PresentReceipt{Shown: true, Active: true, Tagged: au.Tagged, Width: 1920, Height: 1080,
		Epoch: au.ID.Epoch, ConfigID: au.ID.ConfigID, Seq: au.ID.Seq, ReceivedNS: au.ReceivedNS, CaptureNS: au.CaptureNS}
}

func TestRuntimeLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, l, req := newTestLink(t)
		v := req.Sink.(*testSink)
		s := testStart(t, r, req)
		if s.State() != AwaitIDR {
			t.Fatalf("state %v", s.State())
		}
		if _, err := r.Start(t.Context(), req); err != ErrBusy {
			t.Fatal(err)
		}
		tag := media.FrameTag{Epoch: 90, Serial: 814, Proof: [16]byte{9, 8, 7, 6}}
		clean := testIDR(t)
		tagged, err := media.AttachFrameTag(clean, tag)
		if err != nil {
			t.Fatal(err)
		}
		l.units <- media.AccessUnit{Data: tagged, RawRTP90k: 0xfffffff0}
		synctest.Wait()
		if s.State() != AwaitPresent || len(v.configs) != 1 || v.configs[0].VisibleH != 1080 || len(v.received) != 1 {
			t.Fatalf("state %v configs %+v units %d", s.State(), v.configs, len(v.received))
		}
		u := v.received[0]
		if u.Tag != (media.FrameTag{}) || !u.Tagged || !bytes.Equal(clean, u.Data) || !u.ID.Valid() {
			t.Fatal("proof crossed sink or incorrect packet identity")
		}
		v.events <- ViewerEvent{Present: testReceipt(u)}
		synctest.Wait()
		current, err := s.presentation.Current(time.Now())
		if s.State() != Streaming || err != nil || current.tag != tag {
			t.Fatal(s.State(), err)
		}
		l.units <- media.AccessUnit{Data: []byte{0, 0, 0, 1, 0x41, 0xe2, 0x80}, RawRTP90k: 8}
		synctest.Wait()
		if len(v.received) != 2 || v.received[1].ContinuousPTS != 1<<32+8 {
			t.Fatal("delta lost or PTS not unwrapped")
		}
		s.BeginClose()
		if _, err := s.presentation.Current(time.Now()); !errors.Is(err, ErrRetired) {
			t.Fatal("presentation survived local fence")
		}
		if s.Wait() != nil || l.releases.Load() != 1 || l.byes.Load() != 1 || v.closeCount != 1 {
			t.Fatal("unbalanced cleanup")
		}
		l.legacy = true
		req.Sink = &testSink{events: make(chan ViewerEvent, 4)}
		second := testStart(t, r, req)
		if second.epoch <= s.epoch || second.id == s.id || !errors.Is(second.Wait(), ErrDowngrade) {
			t.Fatal("unsafe renegotiation")
		}
	})
}

func TestRuntimeDenials(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*testLink, *testSink)
		want   error
	}{
		{"revoked before offer", func(l *testLink, _ *testSink) { l.revokeAt = 3 }, rendezvous.ErrPeerRevoked},
		{"revoked after path", func(l *testLink, _ *testSink) { l.revokeAt = 4 }, rendezvous.ErrPeerRevoked},
		{"signature", func(l *testLink, _ *testSink) { l.badSignature = true }, rendezvous.ErrBadSignature},
		{"path", func(l *testLink, _ *testSink) { l.badPath = true }, ErrNegotiation},
		{"application", func(l *testLink, _ *testSink) { l.extraMedia = true }, ErrNegotiation},
		{"config rejected", func(_ *testLink, v *testSink) { v.reject = true }, ErrNegotiation},
		{"config timeout", func(_ *testLink, v *testSink) { v.stall = true }, context.DeadlineExceeded},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, l, req := newTestLink(t)
				v := req.Sink.(*testSink)
				test.change(l, v)
				l.units <- media.AccessUnit{Data: testIDR(t)}
				s := testStart(t, r, req)
				if err := s.Wait(); !errors.Is(err, test.want) {
					t.Fatalf("got %v, want %v", err, test.want)
				}
				if l.opens.Load() != l.releases.Load() || v.closeCount != 1 || len(v.received) != 0 {
					t.Fatal("release/delivery mismatch")
				}
			})
		})
	}
}

func TestQueueAndDwell(t *testing.T) {
	now := time.Now()
	var q receiveQueue
	push := func(n int, key bool) {
		q.push(receivedAU{at: now, au: media.AccessUnit{Data: make([]byte, n), Keyframe: key}})
	}
	push(media.MaxAU, true)
	if _, ok, _ := q.pop(now.Add(time.Second)); !ok {
		t.Fatal("initial IDR dwell")
	}
	push(32, false)
	if _, ok, _ := q.pop(now.Add(maxDwell)); !ok {
		t.Fatal("50ms equality")
	}
	push(32, false)
	if _, ok, pli := q.pop(now.Add(maxDwell + 1)); ok || !pli {
		t.Fatal("over-age delta")
	}
	now = now.Add(maxDwell + 1)
	push(32, false)
	if _, ok, pli := q.pop(now.Add(pliInterval - 1)); ok || pli {
		t.Fatal("broken chain or repeated PLI")
	}
	if _, _, pli := q.pop(now.Add(pliInterval)); !pli {
		t.Fatal("PLI interval")
	}
	push(1, true)
	push(1, false)
	push(1, false)
	if _, ok, _ := q.pop(now); ok {
		t.Fatal("packet count limit")
	}
	push(media.MaxAU, true)
	push(1, false)
	if _, ok, _ := q.pop(now); ok {
		t.Fatal("byte limit")
	}
	push(1, true)
	if _, ok, _ := q.pop(now.Add(time.Second)); !ok {
		t.Fatal("recovery IDR dwell")
	}
	push(1, true)
	if _, ok, _ := q.pop(now.Add(time.Second)); ok {
		t.Fatal("ordinary IDR exemption")
	}
}

func TestOverloadWaitsForIDR(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, l, req := newTestLink(t)
		l.legacy = true
		v := req.Sink.(*testSink)
		v.overload = true
		s := testStart(t, r, req)
		defer r.Close()
		for _, data := range [][]byte{testIDR(t), {0, 0, 1, 0x41, 0xe2, 0x80}, testIDR(t)} {
			l.units <- media.AccessUnit{Data: data}
			synctest.Wait()
		}
		if l.plis.Load() != 1 || len(v.received) != 1 || v.received[0].ID.Seq != 3 {
			t.Fatal("dependency recovery failed")
		}
		// Same-epoch SPS changes are checked before another Configure or Submit.
		damaged := testIDR(t)
		damaged[7] = 53
		l.units <- media.AccessUnit{Data: damaged}
		if s.Wait() == nil || len(v.configs) != 1 || len(v.received) != 1 {
			t.Fatal("accepted invalid SPS")
		}
	})
}

func TestInBandConfigReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, l, req := newTestLink(t)
		v := req.Sink.(*testSink)
		s := testStart(t, r, req)
		defer r.Close()
		original := testIDR(t)
		// Change only entropy_coding_mode_flag in the PPS.
		changed := bytes.Replace(original, []byte{0x68, 0xce, 0x3c, 0x80}, []byte{0x68, 0xee, 0x3c, 0x80}, 1)
		for _, data := range [][]byte{original, original, changed} {
			l.units <- media.AccessUnit{Data: data}
			synctest.Wait()
		}
		if len(v.configs) != 2 || len(v.received) != 3 || v.received[1].ID.ConfigID != 1 || v.received[2].ID.ConfigID != 2 {
			t.Fatal("missing or redundant configuration change")
		}
		v.events <- ViewerEvent{Present: testReceipt(v.received[1])}
		synctest.Wait()
		if s.State() != AwaitPresent {
			t.Fatal("old receipt credited after reconfiguration")
		}
	})
}
