package controller

import (
	"bytes"
	"context"
	"errors"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"

	"landremote/internal/clientcore"
	"landremote/internal/media"
	"landremote/internal/rendezvous"
	"landremote/internal/viewerwire"
)

func testAU(cfg viewerwire.VideoConfig) media.AccessUnit {
	return media.AccessUnit{
		ID:   media.AUIdentity{Epoch: cfg.Epoch, ConfigID: cfg.ConfigID, Seq: 9007199254741001},
		Data: []byte{0, 0, 0, 1, 0x65, 0x88, 0x84}, Keyframe: true, Tagged: true, RawRTP90k: 1234, ReceivedNS: 77, CaptureNS: 66,
		Tag: media.FrameTag{Epoch: 1, Serial: 2, Proof: [16]byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10}},
	}
}

func TestCopyBeforeReturn(t *testing.T) {
	var copied []byte
	c, s, cfg := testSink(t, &callbacks{au: func(b []byte) int32 {
		// Native must own the packet before returning acceptance. Poison
		// the borrowed buffer immediately to expose any retained alias.
		copied = bytes.Clone(b)
		clear(b)
		return 0
	}})
	au := testAU(cfg)
	before := bytes.Clone(au.Data)
	if err := s.Submit(au); err == nil || copied != nil {
		t.Fatal("delivered before config ACK")
	}
	acknowledge(t, c, s)
	if err := s.Submit(au); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(au.Data, before) || bytes.Contains(copied, au.Tag.Proof[:]) {
		t.Fatal("borrowed AU storage or leaked proof")
	}
	clear(au.Data)
	got, err := viewerwire.DecodeAU2(copied)
	if err != nil || got.ID != au.ID || !bytes.Equal(got.Data, before) || !got.Tagged || !got.Keyframe || got.RawRTP90k != au.RawRTP90k || got.Tag != (media.FrameTag{}) {
		t.Fatalf("invalid native copy: %+v %v", got, err)
	}
}

func TestSinkReturnCodes(t *testing.T) {
	for _, stop := range []int32{2, -1, 99} {
		var calls int
		c, s, cfg := testSink(t, &callbacks{au: func([]byte) int32 {
			calls++
			switch calls {
			case 1:
				return 1
			case 2:
				return 0
			default:
				return stop
			}
		}})
		acknowledge(t, c, s)
		au := testAU(cfg)
		for _, want := range []error{clientcore.ErrOverloaded, nil, clientcore.ErrClosed, clientcore.ErrClosed} {
			if err := s.Submit(au); !errors.Is(err, want) {
				t.Fatalf("return %d: got %v want %v", stop, err, want)
			}
			au.ID.Seq++
		}
		if calls != 3 || c.SendViewerFrame(frame(viewerwire.KindPresent2, presentBody)) == nil {
			t.Fatal("terminal result did not fence sink")
		}
	}
}

func awaitSignal(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("callback or close deadlocked")
	}
}

func assertDrained(t *testing.T, c *Client) {
	t.Helper()
	awaitSignal(t, c.done)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closing || c.callbacks != 0 || c.events != nil || c.sink != nil ||
		c.runtime != nil || c.store != nil || c.ports != nil || c.activePeer != "" || c.managing {
		t.Fatal("client retained native proxies or session state after shutdown")
	}
}

func TestConcurrentCloseOwnership(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var calls atomic.Int32
	e := &callbacks{au: func([]byte) int32 {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
		return 0
	}}
	c, s, cfg := testSink(t, e)
	acknowledge(t, c, s)
	au := testAU(cfg)
	submitted := make(chan struct{})
	go func() {
		defer close(submitted)
		if err := s.Submit(au); err != nil {
			t.Error(err)
		}
	}()
	awaitSignal(t, entered)
	// Every closer must be able to run while native code still owns a ticket.
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			if err := c.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	closedAll := make(chan struct{})
	go func() { wg.Wait(); close(closedAll) }()
	awaitSignal(t, closedAll)
	c.mu.Lock()
	owned := c.closing && c.events == e && c.callbacks == 1
	c.mu.Unlock()
	if !owned {
		t.Fatal("dropped callback owner before drain")
	}
	if !strings.Contains(c.status(), `"state":"closing"`) {
		t.Fatal("close reported completion with an outstanding callback")
	}
	select {
	case <-c.done:
		t.Fatal("drain finished while callback active")
	default:
	}
	if err := s.Submit(au); !errors.Is(err, clientcore.ErrClosed) || calls.Load() != 1 {
		t.Fatal("callback entered after close fence")
	}
	if c.SetForeground(true) == nil || c.Request(connectRequest) != closed || c.SendViewerFrame(frame(viewerwire.KindPresent2, presentBody)) == nil {
		t.Fatal("accepted work after close fence")
	}
	unblock()
	awaitSignal(t, submitted)
	assertDrained(t, c)
	if !strings.Contains(c.status(), `"state":"closed"`) {
		t.Fatal("missing final close acknowledgement")
	}
}

func TestReentrantClose(t *testing.T) {
	e := &callbacks{}
	c := testClient(t, e)
	e.state = func(string) {
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	}
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		if err := c.SetForeground(true); err != nil {
			t.Error(err)
		}
	}()
	awaitSignal(t, returned)
	assertDrained(t, c)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
}

type closingSecrets struct {
	*memorySecrets
	client *Client
}

func (s *closingSecrets) Get(key string) ([]byte, error) {
	if s.client != nil {
		_ = s.client.Close()
	}
	return s.memorySecrets.Get(key)
}

func TestReentrantSecretStoreClose(t *testing.T) {
	secrets := &closingSecrets{memorySecrets: newMemorySecrets()}
	c := openStoredClient(t, t.TempDir(), secrets)
	secrets.client = c
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		if c.Request(`{"command":"list_peers"}`) != closed {
			t.Error("request continued past native close")
		}
	}()
	awaitSignal(t, returned)
	assertDrained(t, c)
}

func TestRetiredSinkCannotCloseSuccessor(t *testing.T) {
	c, old, cfg := testSink(t, &callbacks{})
	acknowledge(t, c, old)
	current := newSink(c, c.hardware)
	c.sink = current
	if err := old.Submit(testAU(cfg)); !errors.Is(err, clientcore.ErrClosed) {
		t.Fatal("retired callback escaped", err)
	}
	if err := old.Close(); err != nil || c.sink != current {
		t.Fatal("retired sink displaced current owner")
	}
}

func videoPacket(seq uint16, ts uint32, marker bool, payload ...byte) *rtp.Packet {
	return &rtp.Packet{Header: rtp.Header{SequenceNumber: seq, Timestamp: ts, Marker: marker}, Payload: payload}
}

func TestRTPAssemblerOwnsCompleteAnnexB(t *testing.T) {
	want := []byte{0, 0, 0, 1, 0x67, 0xaa, 0, 0, 0, 1, 0x68, 0xbb, 0, 0, 0, 1, 0x65, 1, 2, 3}
	a := h264Assembler{limit: len(want)}
	packets := []*rtp.Packet{
		videoPacket(65534, 900, false, 0x78, 0, 2, 0x67, 0xaa, 0, 2, 0x68, 0xbb),
		videoPacket(65535, 900, false, 0x7c, 0x85, 1),
		videoPacket(0, 900, false, 0x7c, 5, 2),
		videoPacket(1, 900, true, 0x7c, 0x45, 3),
	}
	for _, p := range packets {
		au, ok := a.push(p)
		clear(p.Payload)
		if ok != p.Marker || ok && (au.RawRTP90k != 900 || !bytes.Equal(au.Data, want)) {
			t.Fatalf("unexpected reassembly at seq %d", p.SequenceNumber)
		}
	}
	if _, ok := a.push(packets[3]); ok {
		t.Fatal("replayed end fragment")
	}
	au, ok := a.push(videoPacket(2, 1100, true, 0x41, 0xdd))
	if !ok || !bytes.Equal(au.Data, []byte{0, 0, 0, 1, 0x41, 0xdd}) {
		t.Fatal("single NAL failed")
	}
}

func TestRTPAssemblerDropsDamagedPictures(t *testing.T) {
	start := videoPacket(1, 1, false, 0x7c, 0x85, 1)
	for name, packets := range map[string][]*rtp.Packet{
		"gap":             {start, videoPacket(3, 1, true, 0x7c, 0x45, 2)},
		"timestamp":       {start, videoPacket(2, 2, true, 0x7c, 0x45, 2)},
		"changed header":  {start, videoPacket(2, 1, true, 0x7c, 0x41, 2)},
		"oversized":       {start, videoPacket(2, 1, true, 0x7c, 0x45, 2, 3, 4)},
		"interleaved NAL": {start, videoPacket(2, 1, true, 0x41, 3)},
		"orphan":          {videoPacket(1, 1, true, 0x7c, 0x45, 1)},
		"truncated":       {videoPacket(1, 1, true, 0x7c, 0x85, 1)},
		"both flags":      {videoPacket(1, 1, true, 0x7c, 0xc5, 1)},
		"short STAP":      {videoPacket(1, 1, true, 0x78, 0, 4, 0x67, 1)},
		"nested STAP":     {videoPacket(1, 1, true, 0x78, 0, 2, 0x78, 1)},
		"empty STAP":      {videoPacket(1, 1, true, 0x78, 0, 0)},
		"oversized STAP":  {videoPacket(1, 1, true, 0x78, 0, 2, 0x67, 1, 0, 2, 0x68, 2)},
		"forbidden bit":   {videoPacket(1, 1, true, 0xe5, 1)},
	} {
		t.Run(name, func(t *testing.T) {
			a := h264Assembler{limit: 8}
			for i, p := range packets {
				au, ok := a.push(p)
				if ok != (i == len(packets)-1) || au.Data != nil {
					t.Fatalf("expected only a loss signal at packet %d", len(packets))
				}
			}
			last := packets[len(packets)-1]
			if _, ok := a.push(videoPacket(last.SequenceNumber+1, last.Timestamp, true, 0x41, 1)); ok {
				t.Fatal("accepted trailing slice of a damaged picture")
			}
			if au, ok := a.push(videoPacket(last.SequenceNumber+2, last.Timestamp+1, true, 0x65, 1)); !ok || au.Data == nil {
				t.Fatal("reassembly did not recover")
			}
		})
	}
}

func TestVideoPeerRejectsUnapprovedAnswers(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	policy := networkPolicy{profile: rendezvous.SignalProfile{ID: "local", AllowedCIDRs: []string{"127.0.0.0/8"}}}
	if _, err := policy.Resolve(ctx, "unknown"); err == nil {
		t.Fatal("profile mismatch fell back to LAN")
	}
	snapshot, err := policy.Resolve(ctx, "local")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.CandidateFilter(netip.MustParseAddrPort("192.168.0.2:1234")) ||
		snapshot.CandidateFilter(netip.AddrPortFrom(snapshot.LocalEndpoint, 0)) {
		t.Fatal("unexpected approved endpoint")
	}
	peer, release, err := (peerFactory{}).Open(ctx, clientcore.ApprovedConnectionContext{
		Policy: snapshot, LocalEndpoint: snapshot.LocalEndpoint, SelectedFormat: rendezvous.BaselineH264VideoFormat(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	offer, err := peer.Offer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p := peer.(*videoPeer)
	answer := strings.Replace(offer, "a=recvonly", "a=sendonly", 1)
	check := func(s string) error {
		_, _, err := p.checkSDP(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: s}, "sendonly")
		return err
	}
	if err := check(answer); err != nil {
		t.Fatal("test answer failed media validation", err)
	}
	for _, s := range []string{
		offer, answer + "m=audio 9 UDP/TLS/RTP/SAVPF 111\r\n", answer + "a=sctp-port:5000\r\n",
		answer + "a=sendrecv\r\n", answer + "a=ssrc:42 cname:x\r\na=ssrc:43 cname:y\r\n",
		strings.Replace(answer, "packetization-mode=1", "packetization-mode=0", 1),
		strings.Replace(answer, "profile-level-id=", "profile-level-id=640034;profile-level-id=", 1),
		strings.Replace(answer, "H264/90000", "VP8/90000", 1),
		strings.Replace(answer, "sha-256", "sha-1", 1),
		answer + "a=candidate:9 1 udp 2130706431 192.168.0.2 4567 typ host\r\n",
		answer + "a=candidate:9 1 udp 2130706431 127.0.0.1 4567 typ relay\r\n",
	} {
		if check(s) == nil {
			t.Fatal("accepted unapproved SDP")
		}
	}
	// Release must also unblock a reader waiting for its first track.
	release()
	if _, ok := <-peer.Units(); ok {
		t.Fatal("reader remained active")
	}
}
