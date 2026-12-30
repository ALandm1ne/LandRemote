package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/nack"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"landremote/internal/audio"
	av1stream "landremote/internal/av1"
	"landremote/internal/input"
	"landremote/internal/netadapt"
	"landremote/internal/rendezvous"
	"landremote/internal/wininput"
	"landremote/internal/winmedia"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type videoPath struct {
	Local, Remote netip.AddrPort
	LocalType     string `json:"-"`
	RemoteType    string `json:"-"`
	Transport     string `json:"-"`
	certificate   [32]byte
	wan           bool
}
type videoEndpoints struct {
	Local, Peer netip.Addr
	ControlMode string `json:",omitempty"`
}
type videoOptions struct {
	bitrate                 uint32
	captureKeyboard         bool
	viewer, visible, redact bool
	source                  string
	ControlMode             string
	policy                  pairPolicy
	liveDevice              func() input.Device
	test                    *videoFixture
	log                     winmedia.LogFunc
	frame                   winmedia.FrameFunc
	timeout                 time.Duration // connection only; never a playback deadline
}

var h264 = webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: "packetization-mode=1;profile-level-id=640034;level-asymmetry-allowed=1", RTCPFeedback: []webrtc.RTCPFeedback{{Type: "nack"}, {Type: "nack", Parameter: "pli"}}}

var hevc = webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH265, ClockRate: 90000, RTCPFeedback: []webrtc.RTCPFeedback{{Type: "nack"}, {Type: "nack", Parameter: "pli"}}}

var av1 = webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeAV1, ClockRate: 90000, RTCPFeedback: []webrtc.RTCPFeedback{{Type: "nack"}, {Type: "nack", Parameter: "pli"}}}

func videoRTPCodec(codec string) (webrtc.RTPCodecParameters, error) {
	switch codec {
	case "h264":
		return webrtc.RTPCodecParameters{RTPCodecCapability: h264, PayloadType: 96}, nil
	case "hevc":
		return webrtc.RTPCodecParameters{RTPCodecCapability: hevc, PayloadType: 98}, nil
	case "av1":
		return webrtc.RTPCodecParameters{RTPCodecCapability: av1, PayloadType: 100}, nil
	default:
		return webrtc.RTPCodecParameters{}, fmt.Errorf("unsupported RTP video codec %q", codec)
	}
}

// Pion matches H.264 profile and packetization mode independently of the level.
func negotiatedH264Level(remote *webrtc.SessionDescription) int {
	if remote == nil {
		return winmedia.FallbackH264Level
	}
	copySDP := *remote
	desc, err := copySDP.Unmarshal()
	if err != nil {
		return winmedia.FallbackH264Level
	}
	for _, m := range desc.MediaDescriptions {
		if m.MediaName.Media != "video" || m.MediaName.Port.Value == 0 {
			continue
		}
		for _, pt := range m.MediaName.Formats {
			var codec, fmtp string
			for _, a := range m.Attributes {
				id, v, ok := strings.Cut(a.Value, " ")
				if !ok || id != pt {
					continue
				}
				switch a.Key {
				case "rtpmap":
					codec = v
				case "fmtp":
					fmtp = v
				}
			}
			if !strings.EqualFold(strings.TrimSpace(codec), "H264/90000") {
				continue
			}
			var id []byte
			var mode string
			for _, part := range strings.Split(fmtp, ";") {
				k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
				switch strings.ToLower(k) {
				case "profile-level-id":
					id, _ = hex.DecodeString(v)
				case "packetization-mode":
					mode = v
				}
			}
			if mode == "1" && len(id) == 3 && id[0] == 100 && id[1] == 0 {
				if id[2] >= winmedia.MaxH264Level {
					return winmedia.MaxH264Level
				}
				return winmedia.FallbackH264Level
			}
		}
	}
	return winmedia.FallbackH264Level
}

var opus = webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: audio.OpusClockRate, Channels: 2, SDPFmtpLine: "minptime=10;useinbandfec=1;stereo=1;sprop-stereo=1"}

// Pion's Opus payloader always emits the entire frame. Give the encoder
// a byte budget including room for IPv4/UDP, RTP + TWCC, and SRTP.
const opusPayloadBudget = videoMTU - (28 + 12 + 8 + 16)

type audioTrack struct {
	*webrtc.TrackLocalStaticRTP
	binding audioBinding
	packets rtp.Packetizer
	stamp   uint32
}

func newAudioTrack() (*audioTrack, error) {
	track, err := webrtc.NewTrackLocalStaticRTP(opus, "audio", "landremote")
	if err != nil {
		return nil, err
	}
	return &audioTrack{TrackLocalStaticRTP: track, packets: rtp.NewPacketizer(videoMTU, 0, 0, &codecs.OpusPayloader{}, rtp.NewRandomSequencer(), audio.OpusClockRate)}, nil
}

func (t *audioTrack) write(payload []byte, samples uint32) error {
	if len(payload) == 0 || len(payload) > opusPayloadBudget || samples != audio.FrameSamples {
		return errors.New("audio: invalid Opus frame")
	}
	packets := t.packets.Packetize(payload, 0)
	if len(packets) != 1 {
		return errors.New("audio: invalid Opus packet count")
	}
	p := packets[0]
	p.Timestamp += t.stamp
	if err := t.WriteRTP(p); err != nil {
		return err
	}
	t.stamp += samples
	return nil
}
func (t *audioTrack) advanceSilence(samples uint32) { t.stamp += samples }

const videoRepairPackets = 4096

func newVideoAPIOptions() ([]func(*webrtc.API), error) {
	return newVideoAPIOptionsForCodec("h264")
}

// Register only the epoch's codec. A legacy SDP remains H.264-only.
func newVideoAPIOptionsForCodec(codec string) ([]func(*webrtc.API), error) {
	params, err := videoRTPCodec(codec)
	if err != nil {
		return nil, err
	}
	m := new(webrtc.MediaEngine)
	if err := m.RegisterCodec(params, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, err
	}
	if err := m.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: opus, PayloadType: 111}, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, err
	}
	ir := new(interceptor.Registry)
	// Tune the default NACK pair, retaining the RTCP report, stats and TWCC interceptors.
	err = webrtc.RegisterDefaultInterceptorsWithOptions(m, ir,
		webrtc.WithNackResponderOptions(nack.ResponderSize(videoRepairPackets)),
		webrtc.WithNackGeneratorOptions(nack.GeneratorSize(videoRepairPackets), nack.GeneratorInterval(10*time.Millisecond)))
	if err != nil {
		return nil, err
	}
	// Pion wraps the writer in registration order. Stamp before observing
	// and caching so same-SSRC NACK repairs replay the original SRTP packet.
	ir.Add(twccSendObserverFactory{})
	if err := webrtc.ConfigureTWCCHeaderExtensionSender(m, ir); err != nil {
		return nil, err
	}
	ir.Add(videoRecoveryFactory{})
	return []func(*webrtc.API){webrtc.WithMediaEngine(m), webrtc.WithInterceptorRegistry(ir)}, nil
}

type twccSendObserverFactory struct{}

type twccSendObserver struct {
	interceptor.NoOp
	peerID string
	onSent atomic.Pointer[func(uint16, int, time.Time)]
}

var twccSendObservers sync.Map // peer connection ID -> *twccSendObserver

func (twccSendObserverFactory) NewInterceptor(id string) (interceptor.Interceptor, error) {
	o := &twccSendObserver{peerID: id}
	twccSendObservers.Store(id, o)
	return o, nil
}

// Attach before or after negotiation. The callback runs on the RTP writer
// and must not block. Pass nil to detach before retiring the epoch.
func setTWCCSendObserver(peerID string, callback func(uint16, int, time.Time)) bool {
	value, ok := twccSendObservers.Load(peerID)
	if !ok {
		return false
	}
	o := value.(*twccSendObserver)
	if callback == nil {
		o.onSent.Store(nil)
	} else {
		o.onSent.Store(&callback)
	}
	return true
}

func (o *twccSendObserver) BindLocalStream(info *interceptor.StreamInfo, writer interceptor.RTPWriter) interceptor.RTPWriter {
	for _, ext := range info.RTPHeaderExtensions {
		if ext.URI != sdp.TransportCCURI || ext.ID < 1 || ext.ID > 255 {
			continue
		}
		id := uint8(ext.ID)
		return interceptor.RTPWriterFunc(func(h *rtp.Header, payload []byte, attrs interceptor.Attributes) (int, error) {
			n, err := writer.Write(h, payload, attrs)
			if callback := o.onSent.Load(); callback != nil && err == nil && n > 0 {
				if seq := h.GetExtension(id); len(seq) == 2 {
					(*callback)(binary.BigEndian.Uint16(seq), h.MarshalSize()+len(payload)+int(h.PaddingSize), time.Now())
				}
			}
			return n, err
		})
	}
	return writer // no negotiated TWCC extension
}

func (o *twccSendObserver) Close() error {
	twccSendObservers.CompareAndDelete(o.peerID, o)
	o.onSent.Store(nil)
	return nil
}

// The paired reader refreshes its RTP watchdog on every ReadRTP, even while
// rejecting all pictures. After one IDR repair budget, stop feeding that
// clock. The existing watchdog then gets its normal VideoRxTimeout and
// honors display-switch grace. There is one video receiver per connection.
type videoRecoveryFactory struct{}

type videoRecoveryStream struct {
	interceptor.NoOp
	peerID     string
	standalone atomic.Bool

	mu       sync.Mutex
	started  bool
	since    atomic.Pointer[time.Time]
	requests uint64
}

var videoRecoveryStreams sync.Map // peer connection ID -> *videoRecoveryStream

func (videoRecoveryFactory) NewInterceptor(id string) (interceptor.Interceptor, error) {
	return &videoRecoveryStream{peerID: id}, nil
}

func (v *videoRecoveryStream) BindRemoteStream(info *interceptor.StreamInfo, reader interceptor.RTPReader) interceptor.RTPReader {
	if !strings.EqualFold(info.MimeType, webrtc.MimeTypeH264) &&
		!strings.EqualFold(info.MimeType, webrtc.MimeTypeH265) &&
		!strings.EqualFold(info.MimeType, webrtc.MimeTypeAV1) {
		return reader
	}
	videoRecoveryStreams.Store(v.peerID, v)
	var lastPacket, resumeUntil time.Time
	var resumed *time.Time
	return interceptor.RTPReaderFunc(func(b []byte, attrs interceptor.Attributes) (int, interceptor.Attributes, error) {
		for {
			n, attr, err := reader.Read(b, attrs)
			if err != nil {
				return n, attr, err
			}
			since := v.since.Load()
			if since == nil {
				return n, attr, nil
			}
			now := time.Now()
			if lastPacket.Before(*since) {
				lastPacket = *since
			}
			// A live paired epoch can survive an entire silent watchdog
			// interval during an intentional display change. Allow the
			// returning IDR through once without moving the recovery start.
			if !v.standalone.Load() && resumed != since && now.Sub(lastPacket) >= defaultVideoRxTimeout {
				resumed, resumeUntil = since, now.Add(2*time.Second)
			}
			lastPacket = now
			if now.Sub(*since) < defaultVideoRxTimeout || (resumed == since && now.Before(resumeUntil)) {
				return n, attr, nil
			}
			if v.standalone.Load() {
				return 0, nil, errors.New("video: IDR recovery timed out")
			}
		}
	})
}

func (v *videoRecoveryStream) Close() error {
	videoRecoveryStreams.CompareAndDelete(v.peerID, v)
	return nil
}

// The standalone reader has no epoch watchdog covering its initial wait.
func (v *videoRecoveryStream) startStandalone(now time.Time) {
	v.standalone.Store(true)
	v.since.Store(&now)
}

// BindRemoteStream registers the video receiver before OnTrack. Use the
// connection identity even when ReadRTP returns a copy of a peeked packet.
func recoveryForPeer(id string) *videoRecoveryStream {
	value, _ := videoRecoveryStreams.Load(id)
	stream, _ := value.(*videoRecoveryStream)
	return stream
}

func (v *videoRecoveryStream) request(now time.Time) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.requests++
	// The paired startup watchdog already covers a missing first IDR.
	if v.started && v.since.Load() == nil {
		start := now
		v.since.Store(&start)
	}
}

// Both readers call Pop again immediately after the handoff. A full
// channel always requests a keyframe before that call, even when the
// wire PLI is rate limited. Account separately for a loss report attached
// to the same sample, which precedes the handoff.
func (v *videoRecoveryStream) offerIDR(dropped uint16) uint64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	if dropped != 0 {
		return v.requests + 1
	}
	return v.requests
}

func (v *videoRecoveryStream) finishIDR(expectedRequests uint64) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.requests == expectedRequests {
		v.started = true
		v.since.Store(nil)
	}
}

// One packetizer (including its random clock origin and sequence) per sending epoch.
// WriteRTP substitutes the SSRC and payload type negotiated by each binding.
type videoTrack struct {
	codec     string
	fps       atomic.Int32
	targetBps atomic.Uint32
	*webrtc.TrackLocalStaticRTP
	packets rtp.Packetizer
	now     func() time.Time
	pace    func(time.Duration)
}

const sendQueueDepth = 3

type queuedVideo struct {
	track  *videoTrack
	sample winmedia.Sample
}

type asyncVideoSender struct {
	active                  *atomic.Pointer[videoTrack]
	forceKey                *atomic.Bool
	mu                      sync.Mutex
	track                   *videoTrack
	waitIDR                 bool // a gap after the last queued sample
	queue                   []queuedVideo
	queuedBytes             int
	wake                    chan struct{}
	queueDrops, writeErrors atomic.Uint64
}

func usableKeyFrame(codec string, data []byte) bool {
	_, usable := winmedia.InspectKeyFrame(codec, data)
	return usable
}

// Caller holds mu. A write in progress has left the queue.
func (s *asyncVideoSender) deleteQueued(start, end int) {
	for _, item := range s.queue[start:end] {
		s.queuedBytes -= len(item.sample.Data)
	}
	s.queue = slices.Delete(s.queue, start, end)
}

// A dropped reference invalidates everything up to the next independent
// picture. Preserve both the intact prefix and any already queued restart.
// Caller holds mu. A prior gap at the tail still needs its own IDR.
func (s *asyncVideoSender) breakChain(start int) {
	s.forceKey.Store(true)
	end := start
	for end < len(s.queue) && !usableKeyFrame(s.track.codec, s.queue[end].sample.Data) {
		end++
	}
	if end == len(s.queue) {
		s.waitIDR = true
	}
	s.queueDrops.Add(uint64(end - start))
	s.deleteQueued(start, end)
}

func (s *asyncVideoSender) enqueue(sample winmedia.Sample) error {
	track := s.active.Load()
	if track == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active.Load() != track {
		return nil
	}
	if s.track != track {
		clear(s.queue)
		s.queue = s.queue[:0]
		s.queuedBytes = 0
		s.track, s.waitIDR = track, false
	}
	// Check the delta budget first to avoid parsing every AU on the capture
	// thread. An independent restart is allowed to exceed the byte budget.
	if bps := track.targetBps.Load(); bps != 0 && !netadapt.AdmitAU(len(sample.Data), false, s.queuedBytes, bps, int(track.fps.Load())) {
		if len(sample.Data) > winmedia.MaxAU || !usableKeyFrame(track.codec, sample.Data) {
			if !s.waitIDR {
				s.breakChain(len(s.queue)) // only the incoming reference was lost
			}
			s.queueDrops.Add(1)
			return nil
		}
	}
	if len(s.queue) == sendQueueDepth {
		index := 0
		for index < len(s.queue) && usableKeyFrame(track.codec, s.queue[index].sample.Data) {
			index++
		}
		s.breakChain(index)
	}
	if s.waitIDR {
		if !usableKeyFrame(track.codec, sample.Data) {
			s.queueDrops.Add(1)
			return nil
		}
		s.waitIDR = false
		if len(s.queue) == sendQueueDepth {
			// Every queued picture is independent. Prefer the newest IDR.
			s.queueDrops.Add(1)
			s.deleteQueued(0, 1)
		}
	}
	sample.Data = bytes.Clone(sample.Data)
	s.queue = append(s.queue, queuedVideo{track, sample})
	s.queuedBytes += len(sample.Data)
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return nil
}

func (s *asyncVideoSender) run(ctx context.Context, write func(*videoTrack, winmedia.Sample) error, log winmedia.LogFunc) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	var lastDrops, lastErrors uint64
	var lastLog time.Time
	report := func() {
		drops, errs := s.queueDrops.Load(), s.writeErrors.Load()
		if drops != lastDrops || errs != lastErrors {
			log(fmt.Sprintf("video sender: queueDrops=%d writeErrors=%d", drops, errs))
			lastDrops, lastErrors = drops, errs
			lastLog = time.Now()
		}
	}
	defer func() {
		if time.Since(lastLog) >= 5*time.Second {
			report()
		}
	}()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			report()
		case <-s.wake:
			s.mu.Lock()
			if len(s.queue) == 0 {
				s.mu.Unlock()
				continue
			}
			item := s.queue[0]
			s.deleteQueued(0, 1)
			if len(s.queue) > 0 {
				select {
				case s.wake <- struct{}{}:
				default:
				}
			}
			s.mu.Unlock()
			if ctx.Err() == nil && item.track == s.active.Load() {
				if err := write(item.track, item.sample); err != nil {
					s.writeErrors.Add(1)
					s.mu.Lock()
					if s.track == item.track && s.active.Load() == item.track {
						s.breakChain(0)
					}
					s.mu.Unlock()
				}
			}
		}
	}
}

const videoMTU = 1200
const byeRenderError = "render_error"
const maxSamplePackets = winmedia.MaxAU/(videoMTU-12-3) + 512 // budget for the larger HEVC FU header and small NALs

// A 150 ms NACK repair can release the repaired AU plus 36 more at 240 fps.
// Leave headroom through the Qt pipe and RemoteVideoDecoder::submit.
const videoHandoffDepth = 48
const videoPLICooldown = 150 * time.Millisecond

func newVideoTrack() (*videoTrack, error) {
	return newVideoTrackForCodec("h264")
}

func newVideoTrackForCodec(codec string) (*videoTrack, error) {
	params, err := videoRTPCodec(codec)
	if err != nil {
		return nil, err
	}
	var payloader rtp.Payloader = &codecs.H264Payloader{}
	switch codec {
	case "hevc":
		// Pion splits 3/4-byte Annex B prefixes. Bypass its parameter-set
		// cache so the exact NAL order and AU boundary survive packetization.
		payloader = &codecs.H265Payloader{SkipAggregation: true}
	case "av1":
		payloader = &codecs.AV1Payloader{}
	}
	track, err := webrtc.NewTrackLocalStaticRTP(params.RTPCodecCapability, "screen", "landremote")
	if err != nil {
		return nil, err
	}
	return &videoTrack{codec: codec, TrackLocalStaticRTP: track, now: time.Now, pace: time.Sleep, packets: rtp.NewPacketizer(videoMTU, 0, 0, payloader, rtp.NewRandomSequencer(), params.ClockRate)}, nil
}
func (t *videoTrack) setFPS(fps int)              { t.fps.Store(int32(fps)) }
func (t *videoTrack) setTargetBitrate(bps uint32) { t.targetBps.Store(bps) }
func (t *videoTrack) write(s winmedia.Sample) error {
	return t.writePackets(s, t.WriteRTP)
}
func (t *videoTrack) writePackets(s winmedia.Sample, write func(*rtp.Packet) error) error {
	if len(s.Data) > winmedia.MaxAU {
		return errors.New("video: access unit too large")
	}
	pkts := t.packets.Packetize(s.Data, 0)
	if len(pkts) == 0 || len(pkts) > maxSamplePackets {
		return errors.New("video: invalid access unit packet count")
	}
	window := netadapt.PacingWindow(len(pkts), len(s.Data), int(t.fps.Load()), t.targetBps.Load())
	burst := 8
	if window > 12*time.Millisecond {
		burst = 4
	}
	gaps := (len(pkts) - 1) / burst
	var start time.Time
	if gaps > 0 {
		start = t.now()
	}
	for i, p := range pkts {
		if i > 0 && i%burst == 0 {
			// Absolute deadlines: socket writes and scheduler oversleep consume the budget too.
			due := start.Add(window * time.Duration(i/burst) / time.Duration(gaps))
			if delay := due.Sub(t.now()); delay > 0 {
				t.pace(delay)
			}
		}
		p.Timestamp += s.Stamp // packetizer's random base is unchanged by Packetize(..., 0)
		if err := write(p); err != nil {
			return err
		}
	}
	return nil
}

// Unlike SampleBuilder we need the original RTP timestamp, not a duration
// computed from the next frame. A contiguous marker closes the AU immediately.
// The reorder window is smaller than half the uint16 sequence space.
type videoFrameAssembler struct {
	codec             string
	packets           map[uint16]*rtp.Packet
	first, last, scan uint16 // buffered range (inclusive) and first unchecked packet
	anchored          bool
	next              uint16 // expected after the last consumed AU
	discardedStamp    *uint32
	dropped           uint16
	recovery          *videoRecoveryStream
	pendingIDR        bool
	expectedRequests  uint64
}

func (a *videoFrameAssembler) Push(p *rtp.Packet) {
	seq := p.SequenceNumber
	if a.anchored && int16(seq-a.next) < 0 {
		return // late repair of an already consumed AU
	}
	if a.packets == nil {
		a.packets = make(map[uint16]*rtp.Packet)
	}
	switch {
	case len(a.packets) == 0:
		a.first, a.last, a.scan = seq, seq, seq
	case int16(seq-a.first) < 0:
		if a.last-seq >= maxSamplePackets {
			return
		}
		a.first, a.scan = seq, seq
	case int16(seq-a.last) > 0:
		a.last = seq
	}
	if a.packets[seq] == nil {
		a.packets[seq] = p
	}
	for len(a.packets) != 0 && a.last-a.first >= maxSamplePackets {
		a.discardTimestamp()
	}
}

// Drop the entire damaged timestamp, including sequence holes. Never
// reinterpret a later NAL of the same AU as an independent frame.
func (a *videoFrameAssembler) discardTimestamp() {
	stamp := a.packets[a.first].Timestamp
	end := a.first + 1
	for end != a.last+1 {
		if p := a.packets[end]; p != nil && p.Timestamp != stamp {
			break
		}
		end++
	}
	a.dropped += end - a.first
	a.consume(end)
	a.discardedStamp = &stamp
}

func (a *videoFrameAssembler) consume(end uint16) {
	a.discardedStamp = nil
	a.anchored, a.next = true, end
	for a.first != end {
		delete(a.packets, a.first)
		a.first++
	}
	for len(a.packets) != 0 && a.packets[a.first] == nil {
		a.first++
	}
	a.scan = a.first
}

func (a *videoFrameAssembler) partitionHead(payload []byte) bool {
	switch a.codec {
	case "av1":
		return len(payload) >= 2 && (&codecs.AV1Depacketizer{}).IsPartitionHead(payload)
	case "hevc":
		return (&codecs.H265Depacketizer{}).IsPartitionHead(payload)
	}
	return (&codecs.H264Packet{}).IsPartitionHead(payload)
}

// RFC 7798, single layer, no DONL. Write directly into the bounded AU:
// Pion otherwise retains FU partials until E and can silently drop an
// orphaned end. Never let a changed FU header manufacture a keyframe.
func (a *videoFrameAssembler) depacketizeHEVC() []byte {
	var data []byte
	var fragment [2]byte
	valid := func(p []byte) bool {
		return len(p) >= 3 && p[0]&0x81 == 0 && p[1] > 0 && p[1] <= 7
	}
	add := func(n []byte) bool {
		if !valid(n) || n[0]>>1 >= 48 || len(n) > winmedia.MaxAU-len(data)-4 {
			return false
		}
		data = append(data, 0, 0, 0, 1)
		data = append(data, n...)
		return true
	}
	for seq := a.first; seq != a.scan+1; seq++ {
		p := a.packets[seq].Payload
		if !valid(p) {
			return nil
		}
		kind := p[0] >> 1
		inFU := fragment[1] != 0
		if inFU && kind != 49 {
			return nil
		}
		switch kind {
		case 48: // AP, at least two length-prefixed NAL units
			count := 0
			for rest := p[2:]; len(rest) > 0; count++ {
				if len(rest) < 2 {
					return nil
				}
				size := int(binary.BigEndian.Uint16(rest))
				rest = rest[2:]
				if size > len(rest) || !add(rest[:size]) {
					return nil
				}
				rest = rest[size:]
			}
			if count < 2 {
				return nil
			}
		case 49:
			start, end := p[2]&0x80 != 0, p[2]&0x40 != 0
			header := [2]byte{(p[2] & 63) << 1, p[1]}
			if len(p) < 4 || header[0]>>1 >= 48 || start == inFU || start && end || inFU && header != fragment {
				return nil
			}
			if start {
				if len(data) > winmedia.MaxAU-6 {
					return nil
				}
				fragment = header
				data = append(data, 0, 0, 0, 1, header[0], header[1])
			}
			if len(p)-3 > winmedia.MaxAU-len(data) {
				return nil
			}
			data = append(data, p[3:]...)
			if end {
				fragment = [2]byte{}
			}
		default:
			if !add(p) {
				return nil
			}
		}
	}
	if fragment[1] != 0 {
		return nil
	}
	return data
}

// RTP normally omits the OBU size. Restore it only once the whole OBU
// (including any split extension header) has arrived. An in-band size must
// agree with the RTP boundary, or a damaged OBU could swallow the next one.
func sizeAV1OBU(data []byte, start int) []byte {
	header := 1 + int(data[start]>>2&1)
	body := start + header
	if body > len(data) {
		return nil
	}
	if data[start]&2 != 0 {
		size, n := binary.Uvarint(data[body:])
		if n <= 0 || n > 8 || size != uint64(len(data)-body-n) {
			return nil
		}
		return data
	}
	var size [binary.MaxVarintLen32]byte
	n := binary.PutUvarint(size[:], uint64(len(data)-body))
	if n > winmedia.MaxAU-len(data) {
		return nil
	}
	data[start] |= 2
	return slices.Insert(data, body, size[:n]...)
}

// Pion tolerates missing fragments by dropping partial OBUs. A frame receipt
// must cover the complete picture, so reject the entire TU on any gap instead.
func (a *videoFrameAssembler) depacketizeAV1() []byte {
	var data []byte
	var fragmented bool
	start := 0
	for seq := a.first; seq != a.scan+1; seq++ {
		packet := a.packets[seq]
		if packet == nil || len(packet.Payload) < 2 {
			return nil
		}
		p := packet.Payload
		// Z must match the preceding Y. N can only start a new sequence.
		if p[0]&7 != 0 || (p[0]&0x80 != 0) != fragmented || (p[0]&8 != 0 && seq != a.first) {
			return nil
		}
		w := int(p[0] >> 4 & 3)
		rest := p[1:]
		for i := 1; len(rest) != 0; i++ {
			// W=0 prefixes every element. Otherwise the Wth consumes the rest.
			size := len(rest)
			if i != w {
				length, n := binary.Uvarint(rest)
				if n <= 0 || n > 8 || length == 0 || length > uint64(len(rest)-n) {
					return nil
				}
				rest = rest[n:]
				size = int(length)
			}
			if size > winmedia.MaxAU-len(data) {
				return nil
			}
			data = append(data, rest[:size]...)
			rest = rest[size:]
			if len(rest) == 0 {
				if w != 0 && i != w {
					return nil
				}
				fragmented = p[0]&0x40 != 0
				if fragmented {
					break
				}
			}
			data = sizeAV1OBU(data, start)
			if data == nil {
				return nil
			}
			start = len(data)
		}
	}
	if fragmented {
		return nil
	}
	// N announces a new coded sequence. A delta cannot start one.
	_, usable, err := av1stream.InspectTemporalUnit(data)
	if err != nil || (a.packets[a.first].Payload[0]&8 != 0 && !usable) {
		return nil
	}
	return data
}

func (a *videoFrameAssembler) depacketize() []byte {
	switch a.codec {
	case "av1":
		return a.depacketizeAV1()
	case "hevc":
		return a.depacketizeHEVC()
	}
	// Pion retains FU-A bytes until the end bit. Keep that state local
	// to one AU and reject orphaned or unterminated fragments.
	dep := &codecs.H264Packet{}
	var data []byte
	var fragmented bool
	var fragmentHeader byte
	var fuBytes int
	for seq := a.first; seq != a.scan+1; seq++ {
		payload := a.packets[seq].Payload
		if len(payload) < 2 || dep.IsPartitionHead(payload) == fragmented {
			return nil
		}
		if payload[0]&31 == 28 {
			// Pion reconstructs the NAL header from the last fragment.
			// A mismatched end must never turn a delta into a false IDR.
			header := payload[0]&0xe0 | payload[1]&0x1f
			if payload[1]&0xc0 == 0xc0 || (fragmented && header != fragmentHeader) {
				return nil
			}
			if !fragmented {
				fuBytes = 5
			}
			fuBytes += len(payload) - 2
			if fuBytes > winmedia.MaxAU-len(data) {
				return nil
			}
			fragmentHeader = header
			fragmented = payload[1]&0x40 == 0
		}
		nal, err := dep.Unmarshal(payload)
		if err != nil || len(nal) > winmedia.MaxAU-len(data) || (!fragmented && len(nal) == 0) {
			return nil
		}
		if len(data) == 0 {
			data = nal
		} else {
			data = append(data, nal...)
		}
	}
	if fragmented || len(data) == 0 {
		return nil
	}
	return data
}

// Pop can also report loss alone so the receiver requests a keyframe even
// when the next AU is still incomplete.
func (a *videoFrameAssembler) Pop() *media.Sample {
	const maxAge = 90000 * 150 / 1000 // 150 ms in 90 kHz RTP ticks
	if a.pendingIDR {
		a.recovery.finishIDR(a.expectedRequests)
		a.pendingIDR = false
	}
	for len(a.packets) != 0 {
		first := a.packets[a.first]
		expired := int32(a.packets[a.last].Timestamp-first.Timestamp) > maxAge
		if a.anchored && a.next != a.first {
			if !expired && a.last-a.next < maxSamplePackets {
				break // missing head or whole AU, allow a NACK repair
			}
			a.dropped += a.first - a.next
			a.next = a.first
		}
		if a.discardedStamp != nil && first.Timestamp == *a.discardedStamp {
			a.discardTimestamp()
			continue
		}
		if !a.anchored && !expired && !a.partitionHead(first.Payload) {
			break // startup can see a trailing FU before its start
		}

		// Resume at the first hole, avoiding a full rescan per IDR packet.
		p := a.packets[a.scan]
		for p != nil && p.Timestamp == first.Timestamp && !p.Marker {
			a.scan++
			p = a.packets[a.scan]
		}
		if p == nil && !expired {
			break
		}
		if p == nil || p.Timestamp != first.Timestamp {
			a.discardTimestamp()
			continue
		}
		data := a.depacketize()
		// Before there is a sequence anchor, a missing parameter set
		// leaves an apparently contiguous IDR. Both readers need a fresh
		// configuration on startup and after any decoder reset.
		idr, usable := winmedia.InspectKeyFrame(a.codec, data)
		if data == nil || (idr && !usable) {
			a.discardTimestamp()
			continue
		}
		a.consume(a.scan + 1)
		dropped := a.dropped
		a.dropped = 0
		if usable && a.recovery != nil {
			a.pendingIDR = true
			a.expectedRequests = a.recovery.offerIDR(dropped)
		}
		return &media.Sample{Data: data, PacketTimestamp: first.Timestamp, PrevDroppedPackets: dropped}
	}
	if a.dropped != 0 {
		dropped := a.dropped
		a.dropped = 0
		return &media.Sample{PrevDroppedPackets: dropped}
	}
	return nil
}

// Preserve the original error for diagnostics; only closing the HWND is a clean sink exit.
func viewerExit(err error) (reason string, cause error) {
	if errors.Is(err, winmedia.ErrWindowClosed) {
		return rendezvous.ByeLocalClose, nil
	}
	if err == nil {
		err = errors.New("viewer sink stopped unexpectedly")
	}
	return byeRenderError, fmt.Errorf("viewer sink: %w", err)
}

func verifyVideoPath(ctx context.Context, s Signaling, viewer bool, transport *webrtc.DTLSTransport, ep endpoint, peer netip.Addr) (videoPath, error) {
	o, e := observeTransport(transport, ep, peer)
	if e != nil {
		return videoPath{}, e
	}
	p := o.video()
	msg := signal{Kind: "video-path", Path: &p}
	if viewer {
		if e = s.Send(msg); e != nil {
			return p, e
		}
	}
	m, e := expect(ctx, s, "video-path")
	if e != nil {
		return p, e
	}
	if m.Path == nil || m.Path.Local != p.Remote || m.Path.Remote != p.Local {
		return p, errors.New("media: peers disagree on selected RTP path")
	}
	if !viewer {
		e = s.Send(msg)
	}
	return p, e
}

type videoCounters struct {
	bytes, skippedAUs, discardedRTPPackets    atomic.Int64
	decoded, presented, notPresented, firstNS atomic.Int64
	mu                                        sync.Mutex
	lastReport                                time.Time
	lastPresented, lastBytes                  int64
}

func (c *videoCounters) report(start time.Time) string {
	return c.reportAt(start, time.Now())
}
func (c *videoCounters) reportAt(start, now time.Time) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	prev := c.lastReport
	if prev.IsZero() {
		prev = start
	}
	rate := func(count int64, period time.Duration) float64 {
		if period <= 0 {
			return 0
		}
		return float64(count) / period.Seconds()
	}
	elapsed, interval := now.Sub(start), now.Sub(prev)
	presented, bytes := c.presented.Load(), c.bytes.Load()
	fps := rate(presented-c.lastPresented, interval)
	mbps := rate(bytes-c.lastBytes, interval) * 8 / 1e6
	if interval > 0 {
		c.lastReport, c.lastPresented, c.lastBytes = now, presented, bytes
	}
	first := "pending"
	if n := c.firstNS.Load(); n != 0 {
		first = (time.Duration(n).Round(time.Millisecond)).String()
	}
	return fmt.Sprintf("viewer elapsed=%.1fs decoded=%d presented=%d fps=%.1f (avg=%.1f) RTP-payload=%.2f Mbit/s (avg=%.2f) skipped-AUs=%d discarded-RTP-packets=%d not-presented=%d first-present=%s", max(0, elapsed.Seconds()), c.decoded.Load(), presented, fps, rate(presented, elapsed), mbps, rate(bytes, elapsed)*8/1e6, c.skippedAUs.Load(), c.discardedRTPPackets.Load(), c.notPresented.Load(), first)
}

// Both display sources feed the same verified desktop-input backend. Only the
// capture pipeline sees the picker/direct distinction; fixtures must stay synthetic.
func streamHostInput(opt videoOptions) (*hostInput, error) {
	if opt.test == nil && opt.source == "picker" {
		opt.source = "desktop"
		if opt.ControlMode == "desktop" && opt.liveDevice == nil {
			opt.liveDevice = func() input.Device { return wininput.NewSendInput() }
		}
	}
	return newHostInput(opt)
}

// Plain video never offers SCTP. Control additionally binds one input channel to
// the reciprocal RTP path before opening the picker or the viewer.
func runVideo(parent context.Context, s Signaling, ep endpoint, peer netip.Addr, opt videoOptions) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	if opt.timeout <= 0 {
		opt.timeout = sessionTimeout
	}
	if opt.log == nil {
		opt.log = func(string) {}
	}
	if !validControlMode(opt.ControlMode) {
		return errControlMode
	}
	var host *hostInput
	if !opt.viewer && opt.ControlMode != "" {
		var err error
		host, err = streamHostInput(opt)
		if err != nil {
			return err
		}
		defer host.close()
	}
	opts, e := newVideoAPIOptions()
	if e != nil {
		return e
	}
	pc, closePC, e := lanPeer(ep, opts...)
	if e != nil {
		return e
	}
	var workers sync.WaitGroup
	var start time.Time
	var stats videoCounters
	defer func() {
		cancel()
		if host != nil {
			host.host.Disconnect()
		}
		closePC() // Unblocks ReadRTP / ReadRTCP before joining the media workers.
		workers.Wait()
		if opt.viewer && !start.IsZero() {
			opt.log(stats.report(start))
		}
	}()
	spawn := func(f func()) { workers.Add(1); go func() { defer workers.Done(); f() }() }
	connected := make(chan struct{})
	var once sync.Once
	failure := make(chan error, 1)
	fail := func(e error) {
		select {
		case failure <- e:
		default:
		}
	}
	var pathVerified atomic.Bool
	pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		switch st {
		case webrtc.PeerConnectionStateConnected:
			once.Do(func() { close(connected) })
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateDisconnected:
			if host != nil {
				host.host.Disconnect()
			}
			fail(connectionFailure(st, pc.ICEConnectionState(), pathVerified.Load()))
		}
	})
	var control *inputChannel
	if opt.ControlMode != "" {
		control, e = prepareInput(ctx, pc, host, opt, fail)
		if e != nil {
			return e
		}
	}
	if opt.test != nil && opt.test.peer != nil {
		opt.test.peer(pc)
	}
	var tx *webrtc.RTPSender
	var rx *webrtc.RTPReceiver
	var track *videoTrack
	incoming := make(chan *webrtc.TrackRemote, 1)
	if opt.viewer {
		tr, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
		if err != nil {
			return err
		}
		rx = tr.Receiver()
		pc.OnTrack(func(t *webrtc.TrackRemote, r *webrtc.RTPReceiver) {
			if r != rx || !strings.EqualFold(t.Codec().MimeType, webrtc.MimeTypeH264) {
				fail(errors.New("unexpected media track"))
				return
			}
			select {
			case incoming <- t:
			default:
				fail(errors.New("duplicate video track"))
			}
		})
	} else {
		track, e = newVideoTrack()
		if e != nil {
			return e
		}
		tr, err := pc.AddTransceiverFromTrack(track, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
		if err != nil {
			return err
		}
		tx = tr.Sender()
	}
	setup, stopSetup := context.WithTimeout(ctx, opt.timeout)
	defer stopSetup()
	negotiation := s
	if control == nil {
		negotiation = readOnlyVideo{s}
	}
	if e = negotiate(setup, negotiation, pc, opt.viewer, ep.IP, peer); e != nil {
		return fmt.Errorf("video negotiation: %w", e)
	}
	select {
	case <-setup.Done():
		return fmt.Errorf("direct video connection: %w", setup.Err())
	case e := <-failure:
		return e
	case <-connected:
	}
	var transport *webrtc.DTLSTransport
	if opt.viewer {
		transport = rx.Transport()
	} else {
		transport = tx.Transport()
	}
	p, e := verifyVideoPath(setup, s, opt.viewer, transport, ep, peer)
	if e != nil {
		return e
	}
	var view *viewerInput
	if control != nil {
		d, err := control.verify(setup, s, opt.viewer, ep, peer, p)
		if err != nil {
			return err
		}
		opt.log("input path verified: same UDP4 host/host as RTP")
		if opt.viewer {
			view = newViewerInput(d, control.bound.Load)
			if opt.test != nil && opt.test.viewer != nil {
				opt.test.viewer(view)
			}
			spawn(func() {
				if err := input.RunHeartbeats(ctx, view.heartbeat); err != nil && ctx.Err() == nil {
					fail(err)
				}
			})
		} else {
			spawn(func() { publishCursors(ctx, host.host, d, control.bound.Load, opt.ControlMode, opt.test, fail) })
			spawn(func() {
				if err := host.watchPolicy(ctx); err != nil {
					fail(err)
				}
			})
		}
	}
	stopSetup()
	pathVerified.Store(true)
	start = time.Now()
	path := "video path verified: UDP4 host/host"
	if !opt.redact {
		path += fmt.Sprintf(" %s -> %s", p.Local, p.Remote)
	}
	opt.log(path)
	// Nothing other than explicit session termination is valid after setup.
	remote := make(chan error, 1)
	spawn(func() {
		err := readVideoEnd(ctx, s)
		if ctx.Err() == nil {
			remote <- err
		}
	})
	mediaEnd := make(chan error, 1)
	var target atomic.Uint32
	var key atomic.Bool
	key.Store(true)
	if opt.viewer {
		pref := newVideoPreference(opt.bitrate, nil)
		if opt.visible {
			pref.report = printBitrate
		}
		spawn(func() { pref.feedback(ctx, pc, rx) })
		q := make(chan winmedia.Sample, videoHandoffDepth)
		var decoderNeedsKey atomic.Bool
		spawn(func() {
			select {
			case t := <-incoming:
				if err := readVideo(ctx, pc, t, q, &stats, &decoderNeedsKey); err != nil {
					fail(err)
				}
			case <-ctx.Done():
			}
		})
		spawn(func() {
			ctl := winmedia.SinkControl{
				Mode:       viewerMode(opt.ControlMode),
				RequestKey: func() { decoderNeedsKey.Store(true) },
			}
			ctl.BitrateStep = pref.step
			if view != nil && opt.captureKeyboard {
				ctl.KeyboardActive = view.active
			}
			if view != nil {
				ctl.Cursor = view.cursorView
				ctl.Event = view.event
				ctl.Visibility = view.visibility
			}
			ctl.Frame = func(b []byte, shown bool, tag winmedia.FrameTag, tagged bool) error {
				synthetic := opt.test != nil && opt.test.shown != nil && !opt.visible
				if synthetic {
					shown = opt.test.shown(b, shown, tag, tagged)
				}
				if view != nil && (opt.visible || synthetic) {
					if err := view.presented(shown, tag, tagged); err != nil {
						return err
					}
				}
				stats.decoded.Add(1)
				if shown {
					if stats.presented.Add(1) == 1 {
						stats.firstNS.Store(time.Since(start).Nanoseconds())
					}
				} else if opt.visible {
					stats.notPresented.Add(1)
				}
				if opt.frame != nil {
					opt.frame(b, shown)
				}
				return nil
			}
			err := winmedia.SinkWithControl(ctx, opt.visible, q, ctl, opt.log)
			if view != nil && ctx.Err() == nil {
				_ = view.presented(false, winmedia.FrameTag{}, false)
			}
			mediaEnd <- err
		})
	} else {
		spawn(func() {
			var seq uint32
			for {
				packets, _, err := tx.ReadRTCP()
				if err != nil {
					return
				}
				for _, p := range packets {
					applyBitratePacket(p, &seq, &target)
					switch p.(type) {
					case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
						key.Store(true)
					}
				}
			}
		})
		spawn(func() {
			var ctl winmedia.SourceControl
			if host != nil {
				ctl = winmedia.SourceControl{Mode: viewerMode(opt.ControlMode), Selected: host.selected, Suspended: host.suspend, NeedsSelection: host.needsSelection, Issue: host.issue, Revoke: host.localRevoke, Revoked: host.isRevoked}
				if opt.test != nil {
					if err := host.selected(*opt.test.testRect, input.CursorSeparate); err != nil {
						mediaEnd <- err
						return
					}
					if opt.test.host != nil {
						opt.test.host(host)
					}
				}
			}
			ctl.MaxH264Level = negotiatedH264Level(pc.RemoteDescription())
			ctl.OnMediaStatus = func(s winmedia.ActiveMediaStatus) { track.setFPS(s.EffectiveFPS) }
			ctl.Bitrate = target.Load
			mediaEnd <- winmedia.SourceWithControl(ctx, opt.source, &key, func(s winmedia.Sample) error {
				return track.write(s)
			}, opt.log, ctl)
		})
	}
	// Release WGC independently of any final write to a stalled signaling link.
	finish := func(reason error) error {
		if host != nil {
			host.host.Disconnect()
		}
		cancel()
		if parent.Err() != nil {
			reason = parent.Err()
		}
		sent := make(chan error, 1)
		go func() { sent <- s.Send(signal{Kind: string(reasonFor(reason))}) }()
		select {
		case err := <-sent:
			if reason == nil {
				return err
			}
		case <-time.After(time.Second):
			if reason == nil {
				return errors.New("signaling close timed out")
			}
		}
		return reason
	}
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return finish(ctx.Err())
		case err := <-failure:
			if host != nil {
				host.host.Disconnect()
			}
			// Clean viewer-first close can shut down SCTP over LAN UDP slightly
			// before the signaling "close" record arrives. Input has already been
			// released fail-closed above; honor an explicit peer close if it lands.
			if errors.Is(err, errInputChannelClosed) || errors.Is(err, errLinkLost) {
				select {
				case remErr := <-remote:
					if remErr == nil {
						return nil
					}
				case <-time.After(250 * time.Millisecond):
				}
			}
			return finish(err)
		case err := <-remote:
			if err != nil {
				return fmt.Errorf("video signaling ended: %w", err)
			}
			return nil
		case err := <-mediaEnd:
			if opt.viewer {
				_, err = viewerExit(err)
			} else if errors.Is(err, winmedia.ErrWindowClosed) {
				err = nil
			}
			return finish(err)
		case <-t.C:
			if opt.viewer {
				opt.log(stats.report(start))
			}
		}
	}
}

func newVideoPLI(pc *webrtc.PeerConnection, track *webrtc.TrackRemote) func(time.Duration) {
	var mu sync.Mutex
	var lastPLI time.Time
	return func(cooldown time.Duration) {
		mu.Lock()
		now := time.Now()
		if v := recoveryForPeer(pc.ID()); v != nil {
			v.request(now)
		}
		if now.Sub(lastPLI) < cooldown {
			mu.Unlock()
			return
		}
		lastPLI = now
		mu.Unlock()
		_ = pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: uint32(track.SSRC())}})
	}
}

func readVideo(ctx context.Context, pc *webrtc.PeerConnection, track *webrtc.TrackRemote, q chan<- winmedia.Sample, stats *videoCounters, decoderNeedsKey *atomic.Bool) error {
	sb := videoFrameAssembler{recovery: recoveryForPeer(pc.ID())}
	if sb.recovery != nil {
		sb.recovery.startStandalone(time.Now())
	}
	waitIDR := true
	pli := newVideoPLI(pc, track)
	for ctx.Err() == nil {
		p, _, err := track.ReadRTP()
		if err != nil {
			return err
		}
		if decoderNeedsKey.Swap(false) {
			waitIDR = true
			// A new decoder resync can invalidate the frame an earlier PLI requested.
			pli(0)
		}
		stats.bytes.Add(int64(len(p.Payload)))
		sb.Push(p)
		for s := sb.Pop(); s != nil; s = sb.Pop() {
			if s.PrevDroppedPackets != 0 {
				stats.discardedRTPPackets.Add(int64(s.PrevDroppedPackets))
				waitIDR = true
				pli(videoPLICooldown)
			}
			if len(s.Data) == 0 {
				continue
			}
			if len(s.Data) > winmedia.MaxAU {
				return errors.New("H.264 access unit too large")
			}
			if waitIDR && !winmedia.Keyframe(s.Data) {
				stats.skippedAUs.Add(1)
				pli(videoPLICooldown)
				continue
			}
			select {
			case q <- winmedia.Sample{Data: s.Data, Stamp: s.PacketTimestamp}:
				waitIDR = false
			default:
				stats.skippedAUs.Add(1)
				waitIDR = true
				pli(videoPLICooldown)
			}
		}
	}
	return ctx.Err()
}
