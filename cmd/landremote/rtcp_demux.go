package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"landremote/internal/media"
)

type rtcpDirection uint8

const (
	rtcpToHost rtcpDirection = iota + 1
	rtcpToViewer
	rtcpAudioFeedback
	maxRTCPBytes   = 8192
	maxRTCPPackets = 32
)

type rtcpReader interface {
	Read([]byte) (int, interceptor.Attributes, error)
}

// One instance per verified stream, discarded at epoch teardown. Only the
// reader writes to the queues. A nil extension queue means no negotiation.
type rtcpDemux struct {
	ssrc                                 uint32
	epoch                                uint64
	direction                            rtcpDirection
	forceKey                             *atomic.Bool
	feedback                             chan rtcp.Packet
	resize, recovery, probe, revoke, bye chan rtcp.Packet
}

var errRTCPPacket = errors.New("invalid or unexpected RTCP datagram")

// read is the sole consumer of the Pion stream. Pion still runs its
// interceptors, but Read (unlike ReadRTCP) preserves packet boundaries,
// padding and length fields for validation. Closing the peer wakes Read.
func (d *rtcpDemux) read(ctx context.Context, r rtcpReader, workers *sync.WaitGroup, consume func(rtcp.Packet)) {
	if consume != nil {
		// The stream owns the mailbox. On EOF/cancel, abandon queued
		// updates. The reader can close immediately, but epoch teardown must
		// join an in-flight callback before resetting or reusing media state.
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		queue := make(chan rtcp.Packet, 32)
		d.feedback = queue
		workers.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case pkt := <-queue:
					if ctx.Err() != nil {
						return
					}
					consume(pkt)
				}
			}
		})
	}
	buf := make([]byte, maxRTCPBytes+1)
	for ctx.Err() == nil {
		n, _, err := r.Read(buf)
		if err != nil || n <= 0 || n > len(buf) {
			return
		}
		if ctx.Err() == nil {
			_ = d.Dispatch(buf[:n], d.epoch) // discard the entire bad datagram
		}
	}
}

// Dispatch validates the entire compound before making even its first
// packet visible. Each packet owns its bytes, independent of the read buffer.
func (d *rtcpDemux) Dispatch(raw []byte, epoch uint64) error {
	if epoch == 0 || epoch != d.epoch || d.ssrc == 0 || d.direction < rtcpToHost || d.direction > rtcpAudioFeedback ||
		len(raw) == 0 || len(raw) > maxRTCPBytes || len(raw)%4 != 0 {
		return errRTCPPacket
	}
	var pending [maxRTCPPackets]struct {
		packet rtcp.Packet
		out    chan rtcp.Packet
	}
	count := 0
	var reporter uint32
	statusBudget := 4096 // TWCC run-length chunks expand during decoding.
	for len(raw) > 0 {
		if count == len(pending) || raw[0]>>6 != 2 {
			return errRTCPPacket
		}
		n := (int(binary.BigEndian.Uint16(raw[2:])) + 1) * 4
		if n < 8 || n > len(raw) {
			return errRTCPPacket
		}
		wire := bytes.Clone(raw[:n])
		raw = raw[n:]
		format := wire[0] & 31
		twcc := rtcp.PacketType(wire[1]) == rtcp.TypeTransportSpecificFeedback && format == rtcp.FormatTCC
		if wire[0]&0x20 != 0 {
			pad := int(wire[n-1])
			if len(raw) != 0 || pad == 0 || pad > n-8 {
				return errRTCPPacket
			}
			if twcc {
				// Pion TWCC aligns its variable-length deltas with 1–3
				// bytes. Its decoder expects the original word count.
				if pad > 3 || n-pad < 20 {
					return errRTCPPacket
				}
			} else {
				// All other supported formats use whole words. Remove
				// padding before it can become phantom FIR/NACK entries.
				if pad%4 != 0 {
					return errRTCPPacket
				}
				wire = wire[:n-pad]
				wire[0] &^= 0x20
				binary.BigEndian.PutUint16(wire[2:], uint16(len(wire)/4-1))
			}
		}
		// Bound feedback parsing to the Pion formats used by this session.
		// In particular, never decode unknown feedback as opaque RawPacket.
		switch rtcp.PacketType(wire[1]) {
		case rtcp.TypeSenderReport, rtcp.TypeReceiverReport, rtcp.TypeSourceDescription,
			rtcp.TypeGoodbye, rtcp.TypeApplicationDefined:
		case rtcp.TypeTransportSpecificFeedback:
			if twcc {
				if len(wire) < 20 {
					return errRTCPPacket
				}
				statusBudget -= int(binary.BigEndian.Uint16(wire[14:]))
				if statusBudget < 0 {
					return errRTCPPacket
				}
			} else if format != rtcp.FormatTLN {
				return errRTCPPacket
			}
		case rtcp.TypePayloadSpecificFeedback:
			if format != rtcp.FormatPLI && format != rtcp.FormatFIR && format != rtcp.FormatREMB {
				return errRTCPPacket
			}
		default:
			return errRTCPPacket
		}
		packets, err := rtcp.Unmarshal(wire)
		if err != nil || len(packets) != 1 || packets[0].MarshalSize() != len(wire) {
			return errRTCPPacket
		}
		packet := packets[0]
		if cc, ok := packet.(*rtcp.TransportLayerCC); ok && cc.Header.Padding {
			used := 20 + len(cc.PacketChunks)*2
			for _, delta := range cc.RecvDeltas {
				used++
				if delta.Type == rtcp.TypeTCCPacketReceivedLargeDelta {
					used++
				}
			}
			if used+int(wire[n-1]) != n {
				return errRTCPPacket
			}
		}
		out, ok := d.route(packet, len(wire), reporter)
		if !ok {
			return errRTCPPacket
		}
		if rr, ok := packet.(*rtcp.ReceiverReport); ok && len(rr.Reports) != 0 {
			// SDES may describe the receiver reporting on our media SSRC.
			reporter = rr.SSRC
		}
		pending[count].packet, pending[count].out = packet, out
		count++
	}
	for _, item := range pending[:count] {
		switch item.packet.(type) {
		case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
			if d.forceKey != nil {
				d.forceKey.Store(true)
			}
		}
		if item.out != nil {
			offerRTCP(item.out, item.packet)
		}
	}
	return nil
}

// BYE and loss of presentation eligibility have independent queues. A
// waiting soft request can never delay either, nor synchronous PLI handling.
func offerRTCP(out chan rtcp.Packet, packet rtcp.Packet) {
	select {
	case out <- packet:
		return
	default:
	}
	select {
	case <-out:
	default:
	}
	select {
	case out <- packet:
	default:
	}
}

func (d *rtcpDemux) route(packet rtcp.Packet, size int, reporter uint32) (chan rtcp.Packet, bool) {
	switch p := packet.(type) {
	case *rtcp.ApplicationDefined:
		if p.SubType != 0 || p.SSRC != d.ssrc || d.direction == rtcpAudioFeedback {
			return nil, false
		}
		return d.app(p.Name, p.Data)
	case *rtcp.Goodbye:
		return d.bye, slices.Contains(p.Sources, d.ssrc)
	case *rtcp.SourceDescription:
		for _, chunk := range p.Chunks {
			if chunk.Source != d.ssrc && (reporter == 0 || chunk.Source != reporter) {
				return nil, false
			}
		}
		return nil, len(p.Chunks) > 0
	case *rtcp.PictureLossIndication:
		return d.feedback, d.direction == rtcpToHost && size == 12 && p.MediaSSRC == d.ssrc
	case *rtcp.FullIntraRequest:
		return d.feedback, d.direction == rtcpToHost && (p.MediaSSRC == 0 || p.MediaSSRC == d.ssrc) &&
			slices.Contains(p.DestinationSSRC(), d.ssrc)
	case *rtcp.TransportLayerNack:
		return d.feedback, d.direction != rtcpToViewer && p.MediaSSRC == d.ssrc && len(p.Nacks) != 0
	case *rtcp.TransportLayerCC:
		return d.feedback, d.direction != rtcpToViewer && p.MediaSSRC == d.ssrc
	case *rtcp.ReceiverEstimatedMaximumBitrate:
		return nil, d.direction == rtcpToHost && slices.Contains(p.SSRCs, d.ssrc)
	case *rtcp.ReceiverReport:
		return d.feedback, d.direction != rtcpToViewer && (len(p.Reports) == 0 || slices.Contains(p.DestinationSSRC(), d.ssrc))
	case *rtcp.SenderReport:
		return nil, d.direction == rtcpToViewer && p.SSRC == d.ssrc
	default:
		return nil, false
	}
}

func (d *rtcpDemux) app(name string, data []byte) (chan rtcp.Packet, bool) {
	toHost := d.direction == rtcpToHost
	switch name {
	case "LRBR", "LRMP":
		return d.feedback, toHost && len(data) == 8
	case "LRMS":
		return d.feedback, d.direction == rtcpToViewer && len(data) == 8
	case "LRRS", "LRRQ", "LRRA", "LRLQ", "LRLS":
		// Registered here, enabled only by the corresponding media owner.
	default:
		// Includes reserved LRA1 and forbidden LRPA/LRFE.
		return nil, false
	}
	be := binary.BigEndian
	if len(data) < 24 || data[0] != 1 || be.Uint64(data[8:]) != d.epoch {
		return nil, false
	}
	state, reason, seq := data[1], be.Uint16(data[2:]), be.Uint32(data[4:])
	source := be.Uint64(data[16:])
	switch name {
	case "LRRS":
		w, h := be.Uint32(data[16:]), be.Uint32(data[20:])
		fit := state == 0 && w >= 2 && w <= 16384 && h >= 2 && h <= 16384
		native := state == 1 && w == 0 && h == 0
		return d.resize, d.resize != nil && toHost && len(data) == 24 && reason == 0 && seq != 0 && (fit || native)
	case "LRRQ":
		return d.recovery, d.recovery != nil && toHost && len(data) == 24 && reason == 0 &&
			(state == 4 || state == 12 || state == 13 || state == 14) && source != 0
	case "LRRA":
		if d.resize == nil || d.direction != rtcpToViewer || len(data) != 40 || state > 5 || reason > 14 {
			return nil, false
		}
		if source == 0 {
			return d.resize, (state == 1 || state == 4) && be.Uint64(data[24:]) == 0 && be.Uint64(data[32:]) == 0
		}
		for i := 24; i < 40; i += 4 {
			if dim := be.Uint32(data[i:]); dim == 0 || dim > 16384 {
				return nil, false
			}
		}
		return d.resize, true
	case "LRLQ":
		q, err := media.DecodeSourceLease(data)
		return d.probe, d.probe != nil && toHost && err == nil && q.State == media.LeaseQuery
	case "LRLS":
		if _, err := media.DecodeSourceLease(data); d.direction != rtcpToViewer || err != nil {
			return nil, false
		}
		if state == 1 {
			return d.probe, d.probe != nil && seq != 0 && source != 0 && be.Uint64(data[24:]) != 0
		}
		return d.revoke, d.revoke != nil && state >= 2 && state <= 4
	}
	return nil, false
}
