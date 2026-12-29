package main

import (
	"encoding/base64"
	"encoding/json"
	"net/netip"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"landremote/internal/input"
	"landremote/internal/peerstate"
	rv "landremote/internal/rendezvous"
	"landremote/internal/winmedia"
)

func TestMacInputLease(t *testing.T) {
	p := newQtViewerPipe(nil, qtViewerSession{})
	p.version = 2
	p.state.Phase = "connected"
	p.epoch = 1
	p.acked = true
	p.configID = 7
	p.history[1] = qtVideoMeta{seq: 1, received: 100, tagged: true}
	q := &qtPresentation{epoch: 1}
	var events []input.Event
	focused := false
	granted := false
	ctl := winmedia.SinkControl{
		KeyboardActive: func() bool { return focused && granted },
		Frame: func(_ []byte, shown bool, _ winmedia.FrameTag, tagged bool) error {
			granted = shown && tagged
			return nil
		},
		Event: func(v winmedia.ViewerEvent) error {
			if v.Event.Kind == 0 {
				focused = v.Focused
			} else {
				events = append(events, v.Event)
			}
			return nil
		},
	}
	deliver := func(k qtFrameType, j string) {
		t.Helper()
		if err := p.handle(qtFrame{kind: k, data: []byte(j)}, q, ctl, true); err != nil {
			t.Fatal(err)
		}
	}
	key := func() { deliver(qtKey, `{"usage":4,"down":true}`) }
	key()
	if len(events) > 0 {
		t.Fatal("keyboard before presentation")
	}
	deliver(qtPresent2, `{"shown":true,"tagged":true,"epoch":"1","configId":6,"seq":"1","captureNs":"0","receivedNs":"100","width":1920,"height":1080,"active":true}`)
	if focused || granted {
		t.Fatal("stale config accepted")
	}
	show := func() {
		deliver(qtPresent2, `{"shown":true,"tagged":true,"epoch":"1","configId":7,"seq":"1","captureNs":"0","receivedNs":"100","width":1920,"height":1080,"active":true}`)
	}
	show()
	key()
	deliver(qtKey, `{"usage":4,"down":false}`)
	deliver(qtPointer, `{"kind":"button","button":1,"down":true,"x":1,"y":0}`)
	deliver(qtPointer, `{"kind":"move","x":0.5,"y":1}`)
	deliver(qtPointer, `{"kind":"button","button":1,"down":false,"x":0.5,"y":1}`)
	deliver(qtPointer, `{"kind":"wheel","wheelY":120,"x":0.2,"y":0.3}`)
	if len(events) != 7 || !events[0].Down || events[1].Down || events[2].X != 1919 || events[3].Y != 1079 || events[6].Kind != input.Wheel || events[6].Y != 120 {
		t.Fatal(events)
	}
	deliver(qtClearInput, "{}")
	show()
	key()
	if focused || len(events) != 7 {
		t.Fatal("old receipt restored control after focus loss")
	}
}

func TestMacLANQuality(t *testing.T) {
	for _, watch := range []bool{true, false} {
		p := newQtViewerPipe(nil, qtViewerSession{ReadOnly: watch})
		p.version = 1
		p.mediaControls = true
		quality, err := setupLANQuality(p, 40)
		if err != nil {
			t.Fatal(err)
		}
		pref := newVideoPreference(0, nil)
		quality.bind(&viewerMediaControls{setMedia: pref.setMedia})
		var bps, fps, enc, audio atomic.Uint32
		var lastBitrate, lastMedia uint32
		for _, rate := range []uint32{40, 65, 20, 0, 40} {
			next, _ := lanMedia(rate)
			payload, _ := json.Marshal(projectMedia(next))
			if err := p.handleMedia(qtFrame{kind: qtMsgSetMediaPrefs, data: payload}); err != nil {
				t.Fatal(err)
			}
			packets := pref.packets(123)
			if !applyBitratePacket(packets[0], &lastBitrate, &bps) || !applyMediaPacket(packets[1], &lastMedia, &fps, &enc, &audio) || fps.Load() != 60 || bps.Load() != rate*winmedia.Mbps {
				t.Fatal(rate, fps.Load(), bps.Load())
			}
		}
		quality.bind(nil)
		if err := p.setMedia(peerMediaConfig{FPSCap: 60, BitrateMbps: 999}); err == nil {
			t.Fatal("invalid rate accepted")
		}
	}
}

func TestAdaptiveLANRate(t *testing.T) {
	var s lanPacer
	now := time.Unix(1, 0)
	var bytes, drops int64
	rate := uint32(40)
	step := func(n int, mbps, loss int64, rtt float64) {
		for range n {
			bytes += mbps * 62500
			drops += loss
			rate = s.next(now, bytes, drops, rtt, rate)
			now = now.Add(500 * time.Millisecond)
		}
	}
	step(1, 0, 0, 10)
	step(4, 1, 0, 90)
	if rate != 40 {
		t.Fatal("idle desktop changed quality")
	}
	step(4, 35, 0, 90)
	if rate != 30 {
		t.Fatal("excessive RTT not handled", rate)
	}
	step(8, 25, 2, 20)
	if rate != 20 {
		t.Fatal("loss or rate floor", rate)
	}
	step(20, 10, 0, 10)
	if rate != 20 {
		t.Fatal("premature increase")
	}
	step(4, 10, 0, 10)
	if rate != 25 {
		t.Fatal("failed to recover", rate)
	}
	step(96, 10, 0, 10)
	if rate != 40 {
		t.Fatal("rate ceiling", rate)
	}
}

func TestMacNegotiation(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		formats []string
	}{
		{"h264", []string{"h2644:2:0"}},
		{"hevc", []string{"hevc4:2:0", "h2644:2:0"}},
		{"hevc444", []string{"hevc4:4:4", "hevc4:2:0", "h2644:2:0"}},
	} {
		p := newQtViewerPipe(nil, qtViewerSession{})
		q, err := setupLANQuality(p, 40)
		if err != nil {
			t.Fatal(err)
		}
		caps := macVideoOffer(p, q, tc.mode)
		endpoint, err := caps.endpoint()
		if err != nil {
			t.Fatal(err)
		}
		pref := newVideoPreference(0, nil)
		q.bind(&viewerMediaControls{setMedia: pref.setMedia})
		if err := q.edit(peerMediaConfig{BitrateMbps: 20, FPSCap: 60}); err != nil {
			t.Fatal(err)
		}
		offer := pref.videoOffer(endpoint, p.media.videoCodec, false, true)
		if len(offer.Formats) != len(tc.formats) {
			t.Fatal(offer)
		}
		for i, f := range offer.Formats {
			if f.Codec+f.Chroma != tc.formats[i] || !f.FrameProof || f.MaxFPS != 60 {
				t.Fatal(offer)
			}
		}
	}
}

// Exercise the same generation rotation and flock across both helpers.
func TestMacSharedPeerStore(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	s := openPeerStore(dir)
	id, err := rv.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	r := rv.PeerRecord{DeviceID: id.DeviceID, Role: rv.RoleHost, PairedAt: 1, PubKey: base64.StdEncoding.EncodeToString(id.Public)}
	unlock, err := peerstate.LockControllerDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, e := s.List(); e == nil {
		t.Fatal("viewer ignored pairing lock")
	}
	if err := peerstate.UpsertLocked(rv.NewPeerStore(dir), r); err != nil {
		t.Fatal(err)
	}
	unlock()
	a, _, err := s.CheckAllowed(r.DeviceID)
	if err != nil || a.RevokedEpoch == 0 {
		t.Fatal(err)
	}
	if err = s.Upsert(r); err != nil {
		t.Fatal(err)
	}
	b, _, err := s.CheckAllowed(r.DeviceID)
	if err != nil || samePair(a, b) || b.RevokedEpoch != a.RevokedEpoch+1 {
		t.Fatal("generation not advanced", err)
	}
}
func TestMacLANResample(t *testing.T) {
	ctx := t.Context()
	dst := netip.MustParseAddrPort("192.168.10.10:51270")
	local := netip.MustParseAddr("192.168.10.20")
	var requests int
	s := lanSampler{hint: func() netip.AddrPort { return dst }, resolve: func(ip netip.Addr) (endpoint, error) {
		if !ip.IsValid() {
			return endpoint{}, errDirectDial
		}
		return endpoint{IP: local, Index: 3}, nil
	}, refresh: func() { requests++ }}
	if e, err := s.sample(ctx); err != nil || e.IP != local {
		t.Fatal(err)
	}
	dst = netip.AddrPort{} // expired LAN hint
	if e, err := s.sample(ctx); err == nil || e.IP.IsValid() || requests == 0 {
		t.Fatal("stale route")
	}
	dst = netip.MustParseAddrPort("192.168.11.10:51270")
	local = netip.MustParseAddr("192.168.11.20")
	if e, err := s.sample(ctx); err != nil || e.IP != local {
		t.Fatal("failed to rebind", err)
	}
	dst = netip.MustParseAddrPort("192.168.11.30:51270")
	if _, err := s.sample(ctx); err == nil {
		t.Fatal("did not invalidate changed peer address")
	}
	if e, err := s.sample(ctx); err != nil || e.IP != local {
		t.Fatal("failed to rediscover", err)
	}
}
func TestMacConnectDeadline(t *testing.T) {
	var budget connectBudget
	timeout := make(chan struct{}, 2)
	notify := func() { timeout <- struct{}{} }
	budget.arm(time.Hour, notify)
	if budget.clear() {
		t.Fatal("healthy session expired")
	}
	budget.arm(10*time.Millisecond, notify)
	budget.arm(time.Hour, notify)
	select {
	case <-timeout:
	case <-time.After(time.Second):
		t.Fatal("retry reset the deadline")
	}
	if !budget.clear() {
		t.Fatal("timeout not recorded")
	}
}
