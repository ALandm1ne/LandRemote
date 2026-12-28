package prefs

import (
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"
)

func TestResolveExplicitZerosAndInheritance(t *testing.T) {
	g := Defaults()
	g.Media = MediaPrefs{"high", 150, 120, "hevc", "hardware", true, true}
	g.Viewport.EdgePanEnabled = true
	g.Viewport.SavedWindowRect = &WindowRect{-1700, -5, 1500, 900}
	g.Audio.Muted, g.Audio.OutputDeviceID = true, "speakers"
	g.Display.SuperScreenOnConnect, g.Display.RefreshHz = true, 144
	g.Display.DPIByResolution = map[string]int{"1920x1080": 125}
	g.Transfer.ConflictPolicy = "overwrite"
	var o PeerOverride
	err := json.Unmarshal([]byte(`{
		"media":{"bitrateMbps":0,"fpsCap":0,"chroma444":false,"hdr":false},
		"viewport":{"defaultWindowed":false,"edgePanEnabled":0,"rememberWindowBounds":false},
		"audio":{"volume":0,"muted":false,"opusBitrateKbps":0,"outputDeviceId":""},
		"display":{"superScreenOnConnect":false,"refreshHz":0,"restoreOnDisconnect":false,"dpiByResolution":{}},
		"transfer":{"clipboardSync":false,"fileDropEnabled":false}
	}`), &o)
	if err != nil {
		t.Fatal(err)
	}
	p := ResolveForPeer(g, o)
	want := Prefs{
		ViewerShortcuts: DefaultViewerShortcuts(),
		Media:           MediaPrefs{QualityPreset: "high", Codec: "hevc", EncoderMode: "hardware"},
		Viewport:        ViewportPrefs{ScaleMode: ScaleFit},
		Audio:           AudioPrefs{JitterMode: "balanced"},
		Display:         DisplayPrefs{ResolutionMode: "keep", DPIMode: "keep", DPIByResolution: map[string]int{}},
		Transfer:        TransferPrefs{ConflictPolicy: "overwrite"},
	}
	if !reflect.DeepEqual(p, want) {
		t.Fatalf("got %+v, want %+v", p, want)
	}
	g.Media.Codec = "av1"
	if again := ResolveForPeer(g, o); again.Media.Codec != "av1" || again.Media.HDR {
		t.Fatal("lost sparse inheritance")
	}
	for _, peer := range []PeerOverride{{}, {
		Viewport: ViewportOverride{SavedWindowRect: g.Viewport.SavedWindowRect},
		Display:  DisplayOverride{DPIByResolution: g.Display.DPIByResolution},
	}} {
		resolved := ResolveForPeer(g, peer)
		if !reflect.DeepEqual(resolved, g) {
			t.Fatalf("unexpected merge: %+v", resolved)
		}
		resolved.Viewport.SavedWindowRect.X = 0
		resolved.Display.DPIByResolution["1920x1080"] = 200
		if g.Viewport.SavedWindowRect.X != -1700 || g.Display.DPIByResolution["1920x1080"] != 125 {
			t.Fatal("mutating the result changed an input")
		}
	}
}

func TestViewportFallback(t *testing.T) {
	want := ViewportPrefs{ScaleMode: ScaleFit, DefaultWindowed: true, RememberWindowBounds: true}
	if Defaults().Viewport != want {
		t.Fatal("renderer defaults changed")
	}
	g := Defaults()
	g.Viewport = ViewportPrefs{ScaleMode: ScaleFill, EdgePanEnabled: true}
	for _, raw := range []string{
		`{"scaleMode":"future","defaultWindowed":false}`,
		`{"edgePanEnabled":2,"scaleMode":"actual_1to1"}`,
		`{"rememberWindowBounds":-1}`,
		`{"defaultWindowed":"true"}`,
	} {
		var o PeerOverride
		if err := json.Unmarshal([]byte(raw), &o.Viewport); err != nil {
			t.Fatal(err)
		}
		if p := ResolveForPeer(g, o); p.Viewport != want {
			t.Fatalf("%s resolved as %+v", raw, p.Viewport)
		}
	}
	var o PeerOverride
	if err := json.Unmarshal([]byte(`{"scaleMode":"actual_1to1","rememberWindowBounds":1,"savedWindowRect":{"x":-1600,"y":-80,"width":1,"height":1}}`), &o.Viewport); err != nil {
		t.Fatal(err)
	}
	v := ResolveForPeer(g, o).Viewport
	if v.ScaleMode != ScaleActual1To1 || v.DefaultWindowed || !v.EdgePanEnabled || !v.RememberWindowBounds ||
		v.SavedWindowRect == nil || *v.SavedWindowRect != (WindowRect{-1600, -80, 1, 1}) {
		t.Fatalf("invalid physical bounds or flags: %+v", v)
	}
	g.Viewport = v
	o.Viewport.SavedWindowRect = &WindowRect{}
	if ResolveForPeer(g, o).Viewport.SavedWindowRect != nil {
		t.Fatal("empty override did not clear bounds")
	}
	g.Viewport.ScaleMode = "future"
	if ResolveForPeer(g, o).Viewport != want {
		t.Fatal("valid peer masked invalid global mode")
	}
}

func TestNormalizeLimits(t *testing.T) {
	for _, tc := range []struct{ rate, fps, volume, wantRate, wantFPS, wantVolume int }{
		{math.MinInt, -1, -1, 0, 0, 0}, {0, 0, 0, 0, 0, 0}, {1, 1, 1, 1, 15, 1},
		{100, 14, 75, 100, 15, 75}, {300, 15, 100, 300, 15, 100},
		{301, 240, 101, 300, 240, 100}, {math.MaxInt, math.MaxInt, math.MaxInt, 300, 240, 100},
	} {
		p := Defaults()
		p.Media.BitrateMbps, p.Media.FPSCap, p.Audio.Volume = tc.rate, tc.fps, tc.volume
		p.Normalize()
		if p.Media.BitrateMbps != tc.wantRate || p.Media.FPSCap != tc.wantFPS || p.Audio.Volume != tc.wantVolume || p.Validate() != nil {
			t.Fatalf("case %+v gave %+v", tc, p)
		}
	}
	for _, rate := range []int{0, 64, 96, 128, 192, 256, 320, 510} {
		p := Defaults()
		p.Audio.OpusBitrateKbps = rate
		if err := p.Validate(); err != nil {
			t.Fatalf("valid opus rate %d rejected: %v", rate, err)
		}
	}
	for _, bad := range []func(*Prefs){
		func(p *Prefs) { p.Media.QualityPreset, p.Media.Codec, p.Media.EncoderMode = "bad", "bad", "bad" },
		func(p *Prefs) { p.Viewport.SavedWindowRect = &WindowRect{Width: 100, Height: -1} },
		func(p *Prefs) {
			p.Audio.JitterMode, p.Audio.OpusBitrateKbps, p.Audio.OutputDeviceID = "bad", 96+1, "bad\x00id"
		},
		func(p *Prefs) { p.Audio.OpusBitrateKbps = 511 },
		func(p *Prefs) {
			p.Display.ResolutionMode, p.Display.DPIMode, p.Display.CustomDPIPercent, p.Display.RefreshHz = "custom", "custom", 110, 23
		},
		func(p *Prefs) { p.Display.ResolutionMode, p.Display.DPIMode = "bad", "bad" },
		func(p *Prefs) { p.Transfer.ConflictPolicy = "replace" },
	} {
		p := Defaults()
		bad(&p)
		if p.Validate() == nil {
			t.Fatalf("invalid settings validated: %+v", p)
		}
		p.Normalize()
		if !reflect.DeepEqual(p, Defaults()) {
			t.Fatalf("wrong fallback: %+v", p)
		}
	}
}

func TestCustomDisplay(t *testing.T) {
	o := PeerOverride{
		Display: DisplayOverride{ResolutionMode: new("custom"), CustomWidth: new(640), CustomHeight: new(480), RefreshHz: new(1000),
			DPIMode: new("custom"), DPIByResolution: map[string]int{
				"640x480": 100, "16384x16384": 500, "0630x480": 100, "0640x480": 100,
				"1920X1080": 125, "1920x1080": 101, "16385x480": 200,
			}},
	}
	d := ResolveForPeer(Defaults(), o).Display
	if d.ResolutionMode != "custom" || d.DPIMode != "custom" || d.RefreshHz != 1000 ||
		!reflect.DeepEqual(d.DPIByResolution, map[string]int{"640x480": 100, "16384x16384": 500}) {
		t.Fatalf("wrong display resolution: %+v", d)
	}
}

func TestOutputIDByteLimit(t *testing.T) {
	p := Defaults()
	p.Audio.OutputDeviceID = strings.Repeat("音", 170) + "ab"
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	p.Audio.OutputDeviceID += "c"
	if p.Validate() == nil {
		t.Fatal("accepted 513 bytes")
	}
	p.Normalize()
	if p.Audio.OutputDeviceID != "" {
		t.Fatal("oversized ID survived")
	}
}

func TestDisplayValidationBoundaries(t *testing.T) {
	for _, tc := range []struct {
		w, h, hz int
		ok       bool
	}{
		{640, 480, 0, true}, {640, 480, 24, true}, {16384, 16384, 1000, true},
		{639, 480, 24, false}, {640, 479, 24, false}, {16385, 480, 24, false}, {640, 16385, 24, false},
		{640, 480, -1, false}, {640, 480, 23, false}, {640, 480, 1001, false},
	} {
		p := Defaults()
		p.Display.ResolutionMode = "custom"
		p.Display.CustomWidth, p.Display.CustomHeight, p.Display.RefreshHz = tc.w, tc.h, tc.hz
		if (p.Validate() == nil) != tc.ok {
			t.Error(tc)
		}
	}
	for _, tc := range []struct {
		dpi     int
		entries map[string]int
		ok      bool
	}{
		{0, nil, false}, {0, map[string]int{}, false}, {125, nil, true},
		{0, map[string]int{"1024x768": 125}, true},
		{0, map[string]int{"01024x768": 125}, false}, {150, map[string]int{"1024x0768": 125}, false},
		{0, map[string]int{"1024x768": 275}, false},
	} {
		p := Defaults()
		p.Display.DPIMode, p.Display.CustomDPIPercent, p.Display.DPIByResolution = "custom", tc.dpi, tc.entries
		if (p.Validate() == nil) != tc.ok {
			t.Error(tc)
		}
		p.Normalize()
		if p.Validate() != nil || (p.Display.DPIMode == "custom") != (tc.dpi != 0 || tc.ok) {
			t.Error(tc, p.Display)
		}
	}
}
