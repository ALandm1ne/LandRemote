package main

import (
	"encoding/binary"
	"github.com/pion/rtcp"
	"landremote/internal/winmedia"
	"sync/atomic"
	"testing"
)

func TestBitrateEndpointIsQuiet(t *testing.T) {
	for _, tc := range []struct {
		start uint32
		dir   int
		want  string
	}{{8 * winmedia.Mbps, -1, "bitrate: auto"}, {300 * winmedia.Mbps, 1, "bitrate: 500 Mbps"}} {
		var lines []string
		p := newVideoPreference(tc.start, func(s string) { lines = append(lines, s) })
		p.step(tc.dir)
		if len(lines) != 1 || lines[0] != tc.want || len(p.changed) != 1 {
			t.Fatalf("first step: %v", lines)
		}
		<-p.changed
		value := p.value.Load()
		p.step(tc.dir)
		if len(lines) != 1 || len(p.changed) != 0 || p.value.Load() != value {
			t.Fatalf("endpoint reannounced: %v", lines)
		}
	}
}

func TestBitrateFeedback(t *testing.T) {
	p := newVideoPreference(20*winmedia.Mbps, nil)
	p.step(1)
	packet := bitratePacket(0, p.value.Load())
	raw, err := packet.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	list, err := rtcp.Unmarshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	var last uint32
	var target atomic.Uint32
	if !applyBitratePacket(list[0], &last, &target) || target.Load() != 30*winmedia.Mbps || last != 2 {
		t.Fatal("initial update")
	}
	if applyBitratePacket(packet, &last, &target) {
		t.Fatal("duplicate")
	}
	p.step(0)
	if !applyBitratePacket(bitratePacket(0, p.value.Load()), &last, &target) || target.Load() != 0 || applyBitratePacket(packet, &last, &target) {
		t.Fatal("reset, delayed packet")
	}
	for _, bad := range []*rtcp.ApplicationDefined{bitratePacket(0, 4<<32|501*winmedia.Mbps), bitratePacket(0, 4<<32|1), {Name: "LRBR"}, {Name: "NOPE", Data: packet.Data}, {Name: "LRBR", SubType: 1, Data: packet.Data}} {
		if applyBitratePacket(bad, &last, &target) {
			t.Fatal("bad configuration accepted")
		}
	}
}

func TestMediaFeedback(t *testing.T) {
	p := newVideoPreference(0, nil)
	p.set(23 * winmedia.Mbps)
	if p.current() != 23*winmedia.Mbps || len(p.changed) != 1 {
		t.Fatal(p.current())
	}
	<-p.changed
	p.set(p.current())
	if len(p.changed) != 0 {
		t.Fatal("duplicate")
	}
	c := defaultPeerMediaConfig()
	c.BitrateMbps = 23
	c.FPSCap = 15
	c.EncoderMode = "software"
	c.AudioBitrateKbps = 96
	p.setMedia(c)
	data, err := rtcp.Marshal(p.packets(42))
	if err != nil {
		t.Fatal(err)
	}
	list, err := rtcp.Unmarshal(data)
	if err != nil || len(list) != 2 {
		t.Fatal(list, err)
	}
	var target, fps, mode, rate atomic.Uint32
	var brSeq, last uint32
	apply := func(packet rtcp.Packet) bool { return applyMediaPacket(packet, &last, &fps, &mode, &rate) }
	if !applyBitratePacket(list[0], &brSeq, &target) || !apply(list[1]) || brSeq != last || target.Load() != p.current() || fps.Load() != 15 || mode.Load() != 1 || rate.Load() != 96000 {
		t.Fatal("compound feedback", list)
	}
	if apply(list[1]) || apply(list[0]) {
		t.Fatal("duplicate or wrong type")
	}
	for _, mutate := range []func(*rtcp.ApplicationDefined){
		func(p *rtcp.ApplicationDefined) { p.Name = "LRBR" }, func(p *rtcp.ApplicationDefined) { p.SubType = 1 },
		func(p *rtcp.ApplicationDefined) { p.Data = p.Data[:7] }, func(p *rtcp.ApplicationDefined) { p.Data[4] = 14 },
		func(p *rtcp.ApplicationDefined) { p.Data[5] = 2 }, func(p *rtcp.ApplicationDefined) { p.Data[7] = 95 },
	} {
		bad := *list[1].(*rtcp.ApplicationDefined)
		bad.Data = append([]byte(nil), bad.Data...)
		binary.BigEndian.PutUint32(bad.Data, last+1)
		mutate(&bad)
		if apply(&bad) || last != brSeq || rate.Load() != 96000 {
			t.Fatal("invalid packet applied", bad)
		}
	}
	p.setMedia(defaultPeerMediaConfig())
	if !apply(p.packets(42)[1]) || apply(list[1]) {
		t.Fatal("sequence rollback")
	}
	c.AudioBitrateKbps = 510
	p.setMedia(c)
	if !apply(p.packets(42)[1]) || rate.Load() != 510000 {
		t.Fatal("510 kbps Opus rate", rate.Load())
	}
	c.AudioBitrateKbps = 0
	p.setMedia(c)
	if !apply(p.packets(42)[1]) || rate.Load() != 128000 {
		t.Fatal("default Opus rate")
	}
}

func TestMediaHEVCFeedback(t *testing.T) {
	caps := hevcTestCaps(true)
	pref := newVideoPreference(0, nil)
	c := defaultPeerMediaConfig()
	c.VideoCodec, c.Chroma444 = "hevc", true
	pref.setMedia(c)
	offer := pref.videoOffer(caps, "", false, true)
	format := offer.Formats[0]
	if format.Profile != "main_444" {
		t.Fatal(format)
	}
	c.EncoderMode = "software"
	pref.setMedia(c)
	if got := pref.videoOffer(caps, "", false, true); len(got.Formats) != 1 || got.Formats[0].Codec != "h264" {
		t.Fatal(got)
	}
	var last uint32
	for i, level := range []int{0, 120} {
		packet := appliedPacket(42, uint32(i+1), winmedia.ActiveMediaStatus{EffectiveFPS: 120, MaxFPSForRes: 240, H264Level: level})
		if _, ok := readApplied(packet, 42, &last); ok {
			t.Fatal("H.264 accepted invalid level")
		}
		if _, ok := readAppliedForFormat(packet, 43, &last, format); ok {
			t.Fatal("wrong SSRC")
		}
		got, ok := readAppliedForFormat(packet, 42, &last, format)
		if !ok || got.Codec != "hevc" || got.Chroma != format.Chroma || got.H264Level != 0 || got.EffectiveFPS != 120 {
			t.Fatal(got)
		}
		if _, ok := readAppliedForFormat(packet, 42, &last, format); ok {
			t.Fatal("replay")
		}
	}
}
