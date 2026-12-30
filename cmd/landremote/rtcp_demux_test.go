package main

import (
	"bytes"
	"encoding/binary"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/twcc"
	"github.com/pion/rtcp"
)

type rtcpTestReader struct {
	packets         [][]byte
	active, overlap atomic.Bool
	reads           int
	firstConsumed   <-chan struct{}
}

func (r *rtcpTestReader) Read(buf []byte) (int, interceptor.Attributes, error) {
	if r.active.Swap(true) {
		r.overlap.Store(true)
	}
	defer r.active.Store(false)
	r.reads++
	if r.reads == 2 && r.firstConsumed != nil {
		<-r.firstConsumed
	}
	if len(r.packets) == 0 {
		return 0, nil, io.EOF
	}
	n := copy(buf, r.packets[0])
	r.packets = r.packets[1:]
	return n, nil, nil
}

func TestRTCPDemuxTWCC(t *testing.T) {
	const ssrc, epoch = 4589, 5
	// Exercise Pion status vectors and a long run at the compound status budget.
	feedback := func(last uint16) []byte {
		t.Helper()
		r := twcc.NewRecorder(123)
		r.Record(ssrc, 1, 64_000)
		r.Record(ssrc, last, 65_000)
		raw, err := rtcp.Marshal(r.BuildFeedbackPacket())
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	atLimit := feedback(4096)
	valid := feedback(3)
	for _, direction := range []rtcpDirection{rtcpToHost, rtcpAudioFeedback} {
		d := rtcpDemux{ssrc: ssrc, epoch: epoch, direction: direction, feedback: make(chan rtcp.Packet, 1)}
		if err := d.Dispatch(valid, epoch); err != nil || len(d.feedback) != 1 {
			t.Fatalf("direction %d: missing TWCC feedback, err=%v", direction, err)
		}
		cc, ok := (<-d.feedback).(*rtcp.TransportLayerCC)
		if !ok || cc.MediaSSRC != ssrc || cc.BaseSequenceNumber != 1 || cc.PacketStatusCount != 3 ||
			len(cc.RecvDeltas) != 2 || cc.RecvDeltas[1].Delta != 1000 {
			t.Fatalf("unexpected TWCC feedback: %+v", cc)
		}
		if err := d.Dispatch(atLimit, epoch); err != nil || len(d.feedback) != 1 {
			t.Fatalf("direction %d: dropped feedback at status budget, err=%v", direction, err)
		}
		// This must also be a legal non-final packet in the compound below.
		if cc := (<-d.feedback).(*rtcp.TransportLayerCC); cc.PacketStatusCount != 4096 || cc.Header.Padding {
			t.Fatal("expected 4096 statuses without RTCP padding")
		}
	}

	wrongSSRC := bytes.Clone(valid)
	binary.BigEndian.PutUint32(wrongSSRC[8:], ssrc+1)
	badPad := bytes.Clone(valid)
	badPad[0] |= 0x20 // the two received deltas fill the last word
	badPad[len(badPad)-1] = 1
	for _, tc := range []struct {
		name      string
		direction rtcpDirection
		raw       []byte
	}{
		{"wrong SSRC", rtcpToHost, wrongSSRC},
		{"wrong direction", rtcpToViewer, valid},
		{"padding overlaps delta", rtcpToHost, badPad},
		{"compound over budget", rtcpToHost, append(atLimit, valid...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := rtcpDemux{ssrc: ssrc, epoch: epoch, direction: tc.direction, feedback: make(chan rtcp.Packet, 2)}
			if err := d.Dispatch(tc.raw, epoch); err == nil || len(d.feedback) != 0 {
				t.Fatalf("invalid TWCC: err=%v, forwarded=%d", err, len(d.feedback))
			}
		})
	}
}

func TestRTCPDemuxSingleReader(t *testing.T) {
	const epoch = 9007199254740999
	const ssrc = 4589
	var key atomic.Bool
	wire := func(packets ...rtcp.Packet) []byte {
		t.Helper()
		data, err := rtcp.Marshal(packets)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	app := func(name string, size int) *rtcp.ApplicationDefined {
		data := make([]byte, size)
		data[0] = 1
		binary.BigEndian.PutUint32(data[4:], 7)
		binary.BigEndian.PutUint64(data[8:], epoch)
		return &rtcp.ApplicationDefined{Name: name, SSRC: ssrc, Data: data}
	}
	demand := app("LRRS", 24)
	binary.BigEndian.PutUint32(demand.Data[16:], 1920)
	binary.BigEndian.PutUint32(demand.Data[20:], 1080)
	pli := &rtcp.PictureLossIndication{MediaSSRC: ssrc}
	bye := &rtcp.Goodbye{Sources: []uint32{ssrc}}
	legacy := &rtcp.ApplicationDefined{Name: "LRMP", SSRC: ssrc, Data: []byte{0, 0, 0, 1, 60, 1, 0, 128}}
	d := rtcpDemux{ssrc: ssrc, epoch: epoch, direction: rtcpToHost, forceKey: &key,
		resize: make(chan rtcp.Packet, 1), recovery: make(chan rtcp.Packet, 1), probe: make(chan rtcp.Packet, 1), bye: make(chan rtcp.Packet, 1)}
	old := wire(bitratePacket(ssrc, 1<<32), legacy)
	r := &rtcpTestReader{packets: [][]byte{old, {0, 0, 0, 0}, wire(pli, demand, bye)}}
	d.feedback = make(chan rtcp.Packet, 3)
	d.read(t.Context(), r, nil, nil)
	if r.reads != 4 || r.overlap.Load() || len(d.feedback) != 3 || !key.Load() || len(d.bye) != 1 || len(d.resize) != 1 {
		t.Fatalf("reads=%d overlap=%v feedback=%d key=%v", r.reads, r.overlap.Load(), len(d.feedback), key.Load())
	}
	if b := (<-d.feedback).(*rtcp.ApplicationDefined); b.Name != "LRBR" || binary.BigEndian.Uint64(b.Data) != 1<<32 {
		t.Fatal("read buffer reused in LRBR")
	}
	if p := (<-d.feedback).(*rtcp.ApplicationDefined); p.Name != "LRMP" || !bytes.Equal(p.Data, legacy.Data) {
		t.Fatal("read buffer reused in LRMP")
	}
	t.Run("stalled callback cannot block PLI or close", func(t *testing.T) {
		var force atomic.Bool
		blocked := rtcpDemux{ssrc: ssrc, epoch: epoch, direction: rtcpToHost, forceKey: &force}
		started, release, closed := make(chan struct{}), make(chan struct{}), make(chan struct{})
		defer close(release)
		reader := &rtcpTestReader{packets: [][]byte{old, wire(pli)}, firstConsumed: started}
		go func() {
			blocked.read(t.Context(), reader, new(sync.WaitGroup), func(p rtcp.Packet) {
				close(started)
				<-release
			})
			close(closed)
		}()
		select {
		case <-closed:
			if !force.Load() {
				t.Fatal("lost PLI")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("consumer blocked shutdown")
		}
	})
	t.Run("epoch joins feedback before resetting media", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var workers sync.WaitGroup
			started, release, joined := make(chan struct{}), make(chan struct{}), make(chan struct{})
			reader := &rtcpTestReader{packets: [][]byte{wire(pli)}, firstConsumed: started}
			stream := rtcpDemux{ssrc: ssrc, epoch: epoch, direction: rtcpToHost}
			stream.read(t.Context(), reader, &workers, func(rtcp.Packet) {
				close(started)
				<-release
			})
			go func() {
				workers.Wait()
				close(joined)
			}()
			synctest.Wait()
			select {
			case <-joined:
				t.Fatal("epoch finished with feedback still running")
			default:
			}
			close(release)
			<-joined
		})
	})
	key.Store(false)
	// Do not drain any soft queue. The newest request must replace the old
	// one without stalling a PLI or BYE, even under sustained pressure.
	d.feedback = make(chan rtcp.Packet, 1)
	done := make(chan error, 1)
	go func() {
		for seq := uint32(8); seq <= 100; seq++ {
			binary.BigEndian.PutUint32(demand.Data[4:], seq)
			raw, err := rtcp.Marshal([]rtcp.Packet{demand, pli, bye})
			if err == nil {
				err = d.Dispatch(raw, epoch)
			}
			if err != nil {
				done <- err
				return
			}
			clear(raw)
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked on full consumer")
	}
	if !key.Load() || len(d.bye) != 1 || binary.BigEndian.Uint32((<-d.resize).(*rtcp.ApplicationDefined).Data[4:]) != 100 {
		t.Fatal("lost urgent feedback or newest demand")
	}
	recovery := app("LRRQ", 24)
	recovery.Data[1] = 13
	binary.BigEndian.PutUint64(recovery.Data[16:], 2)
	if err := d.Dispatch(wire(app("LRLQ", 32), recovery), epoch); err != nil || len(d.probe) != 1 || len(d.recovery) != 1 {
		t.Fatal("request registration", err)
	}
	v := rtcpDemux{ssrc: ssrc, epoch: epoch, direction: rtcpToViewer, feedback: make(chan rtcp.Packet, 1),
		resize: make(chan rtcp.Packet, 1), probe: make(chan rtcp.Packet, 1), revoke: make(chan rtcp.Packet, 1)}
	reply := app("LRRA", 40)
	reply.Data[1] = 1
	state := app("LRLS", 32)
	state.Data[1] = 1
	binary.BigEndian.PutUint64(state.Data[16:], 5)
	binary.BigEndian.PutUint64(state.Data[24:], 4)
	status := &rtcp.ApplicationDefined{Name: "LRMS", SSRC: ssrc, Data: make([]byte, 8)}
	if err := v.Dispatch(wire(status, reply, state), epoch); err != nil || len(v.feedback) != 1 || len(v.resize) != 1 || len(v.probe) != 1 {
		t.Fatal("viewer registration", err)
	}
	state.Data[1] = 3
	binary.BigEndian.PutUint32(state.Data[4:], 0)
	if err := v.Dispatch(wire(state), epoch); err != nil || len(v.revoke) != 1 {
		t.Fatal("revoke blocked by full probe queue", err)
	}
	key.Store(false)
	fir := &rtcp.FullIntraRequest{FIR: []rtcp.FIREntry{{SSRC: ssrc}}}
	rr := &rtcp.ReceiverReport{SSRC: 555, Reports: []rtcp.ReceptionReport{{SSRC: ssrc}}}
	if d.Dispatch(wire(rr, rtcp.NewCNAMESourceDescription(rr.SSRC, "peer"), fir), epoch) != nil || !key.Swap(false) {
		t.Fatal("valid compound RR/SDES/FIR")
	}
	native := app("LRRS", 24)
	native.Data[1] = 1
	if d.Dispatch(wire(native), epoch) != nil || len(d.resize) != 1 {
		t.Fatal("native clears both viewport bounds")
	}
	<-d.resize
	native.Data[23] = 1
	padded := append(wire(pli), 0, 0, 0, 4)
	padded[0] |= 0x20
	padded[3]++
	if d.Dispatch(padded, epoch) != nil || !key.Swap(false) {
		t.Fatal("valid final padding")
	}
	twcc := wire(&rtcp.TransportLayerCC{
		Header:    rtcp.Header{Type: rtcp.TypeTransportSpecificFeedback, Count: rtcp.FormatTCC, Padding: true, Length: 5},
		MediaSSRC: ssrc, PacketStatusCount: 1,
		PacketChunks: []rtcp.PacketStatusChunk{&rtcp.RunLengthChunk{RunLength: 1}},
	})
	if err := d.Dispatch(append(wire(pli), twcc...), epoch); err != nil || !key.Swap(false) {
		t.Fatal("valid Pion TWCC padding", err)
	}
	if len(d.feedback) != 1 {
		t.Fatal("missing padded TWCC feedback")
	}
	if cc, ok := (<-d.feedback).(*rtcp.TransportLayerCC); !ok || !cc.Header.Padding {
		t.Fatal("expected padded TWCC to replace PLI in the full mailbox")
	}
	twccBadPad := bytes.Clone(twcc)
	twccBadPad[len(twccBadPad)-1]++
	twccOversized := bytes.Clone(twcc)
	binary.BigEndian.PutUint16(twccOversized[14:], 65535)
	badPad := bytes.Clone(padded)
	badPad[len(badPad)-1] = 0
	badEpoch := wire(demand)
	badEpoch[20]++
	badVersion := wire(demand)
	badVersion[0] = 0x40
	unknown := wire(pli)
	unknown[1] = 234
	badFormat := wire(pli)
	badFormat[0] = 0x9e
	malformed := [][]byte{nil, wire(demand)[:12], wire(pli)[:11], badVersion, badEpoch, badPad,
		unknown, badFormat, twccBadPad, twccOversized, wire(native), wire(rtcp.NewCNAMESourceDescription(7, "unbound")),
		wire(rr, rtcp.NewCNAMESourceDescription(7, "unbound")), wire(app("LRRS", 24)),
		append(padded, wire(pli)...), bytes.Repeat(wire(pli), maxRTCPPackets+1), make([]byte, maxRTCPBytes+4),
		wire(&rtcp.PictureLossIndication{MediaSSRC: ssrc + 1}), wire(status), wire(reply), wire(state),
		wire(app("LRRS", 28)), wire(app("LRA1", 24)), wire(app("LRPA", 24)), wire(app("LRFE", 24)), wire(app("????", 24))}
	wrong := *demand
	wrong.SSRC++
	malformed = append(malformed, wire(&wrong))
	wrong.SSRC = ssrc
	wrong.SubType = 1
	malformed = append(malformed, wire(&wrong))
	for i, data := range malformed {
		if d.Dispatch(data, epoch) == nil {
			t.Errorf("accepted malformed packet %d", i)
		}
	}
	if d.Dispatch(wire(pli, demand, reply), epoch) == nil || d.Dispatch(wire(pli), epoch+1) == nil || key.Load() || len(d.resize) != 0 {
		t.Fatal("invalid compound partially delivered")
	}
	audio := rtcpDemux{ssrc: ssrc, epoch: epoch, direction: rtcpAudioFeedback}
	if audio.Dispatch(wire(legacy), epoch) == nil || v.Dispatch(wire(pli), epoch) == nil || v.Dispatch(wire(demand), epoch) == nil {
		t.Fatal("wrong direction")
	}
	d.resize = nil
	if d.Dispatch(wire(demand), epoch) == nil {
		t.Fatal("unnegotiated demand")
	}
}
