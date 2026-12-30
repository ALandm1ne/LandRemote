//go:build windows && cgo

package winmedia

import (
	"errors"
	"math"
	"testing"
	"time"

	"landremote/internal/hostaccess"
)

func TestColorProbe(t *testing.T) {
	if o, err := QueryOutputColor(^uintptr(0)); err == nil || o != (OutputColorInfo{}) {
		t.Fatalf("unmatched monitor returned %+v, %v", o, err)
	}
	o, err := QueryOutputColor(0)
	if err != nil {
		t.Skipf("primary output unavailable: %v", err)
	}
	t.Logf("primary output %+v", o)
	for _, v := range []float32{o.MinLuminance, o.MaxLuminance, o.MaxFullFrameLuminance, o.SDRWhiteNits} {
		if v < 0 || math.IsInf(float64(v), 0) || math.IsNaN(float64(v)) {
			t.Fatalf("invalid luminance %g", v)
		}
	}
	if o.ColorSpace == "" || o.SDRWhiteNits < 40 || o.SDRWhiteNits > 1000 || !o.WhiteKnown && o.SDRWhiteNits != 80 ||
		o.WhiteKnown && !o.TargetUnambiguous || o.HDRActive && (!o.HDRCapable || o.ColorSpace != ColorHDR10) {
		t.Fatal(o)
	}
}

func TestHDRCaptureRotation(t *testing.T) {
	o := OutputColorInfo{AdapterLUID: 7, TargetUnambiguous: true, HDRActive: true, ColorSpace: ColorHDR10}
	for _, tc := range []struct {
		rotation uint32
		want     bool
	}{
		{0, true}, {1, true}, // unspecified and identity
		{2, false}, {3, false}, {4, false}, // 90, 180 and 270 degrees
		{math.MaxUint32, false},
	} {
		o.Rotation = tc.rotation
		if got := o.CanCaptureHDR10(o.AdapterLUID); got != tc.want {
			t.Errorf("rotation %d: CanCaptureHDR10 = %t, want %t", tc.rotation, got, tc.want)
		}
	}
}

func TestHDRCaptureRestrictions(t *testing.T) {
	d := desktopSource{ctl: SourceControl{VideoFormat: hdrSelection("hevc"), Mode: ViewerControlLive}, width: Width, height: Height}
	d.observeDesktop = func() (hostaccess.Desktop, string) { return hostaccess.LoginScreen, "" }
	d.allowLogin = func() bool { return true }
	if kind, _ := d.eligibleDesktop(); kind != hostaccess.Unknown {
		t.Fatal("unexpected HDR login capture")
	}
	if d.placeholder(time.Now(), nil, true) {
		t.Fatal("submitted an SDR placeholder")
	}
	c := &syntheticDesktop{w: Width, h: Height}
	if err := d.beginCapture(c, false); err == nil {
		t.Fatal("accepted NV12-only backend")
	}
	d.cap = c
	if _, err := d.nextSurface(time.Now(), 0, nil, false); err == nil {
		t.Fatal("missing P010 path")
	}
	if !errors.Is(captureStatus("target", targetChanged), ErrCaptureLost) {
		t.Fatal("stale output was not invalidated")
	}
}
