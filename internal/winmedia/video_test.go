package winmedia

import (
	"bytes"
	"encoding/hex"
	"errors"
	"math"
	"slices"
	"testing"
	"time"
)

func TestAV1Normalizer(t *testing.T) {
	// NVENC Main 640x360, 8-bit NV12, limited BT.709.
	tu, err := hex.DecodeString("12000a0e00000046627fb380433202020208321c100102c100820820200080004098669d52e60883bb36cadfc548fdda")
	if err != nil {
		t.Fatal(err)
	}
	n := normalizer{codec: "av1"}
	if err := n.header(tu[:18]); err != nil {
		t.Fatal(err)
	}
	b, err := n.sample(tu)
	if err != nil || !bytes.Equal(b, tu) || &b[0] == &tu[0] || !sourceKeyFrame("av1", b) {
		t.Fatalf("invalid normalized AV1 sample %x: %v", b, err)
	}
	bare := tu[18:]
	if key, usable := InspectKeyFrame("av1", bare); !key || usable || sourceKeyFrame("av1", bare) {
		t.Fatalf("key without sequence header: key %v usable %v", key, usable)
	}
	for _, bad := range [][]byte{bare, tu[:len(tu)-1], {0, 0, 0, 1, 0x65, 0xff}} {
		if _, err := n.sample(bad); err == nil {
			t.Errorf("accepted invalid sample %x", bad)
		}
	}
	inter := []byte{0x32, 5, 0x30, 0, 0, 1, 0x65}
	if got, err := n.sample(inter); err != nil || !bytes.Equal(got, inter) || sourceKeyFrame("av1", got) {
		t.Fatalf("AV1 inter frame containing a start code: %x, %v", got, err)
	}
}

func TestDXGIAcquireTimeout(t *testing.T) {
	for fps, want := range map[int]int{30: 16, 60: 8, 120: 4, 144: 3, 240: 2, 2000: 1, 0: dxgiAcquireTimeoutMs(FPS)} {
		if got := dxgiAcquireTimeoutMs(fps); got != want {
			t.Errorf("%d fps: got %d ms, want %d", fps, got, want)
		}
	}
}

func TestFrameBytes(t *testing.T) {
	for _, tt := range []struct{ w, h, want int }{
		{2, 2, 6}, {1280, 720, rawSize}, {1920, 1080, 3_110_400}, {3840, 2160, 12_441_600},
		{0, 720, 0}, {1280, 1, 0}, {1279, 720, 0}, {1280, 719, 0}, {math.MaxInt - 1, 2, 0},
	} {
		if got := FrameBytes(tt.w, tt.h); got != tt.want {
			t.Errorf("FrameBytes(%d, %d) = %d, want %d", tt.w, tt.h, got, tt.want)
		}
	}
}

func TestFitCaptureSize(t *testing.T) {
	for _, tt := range []struct{ w, h, wantW, wantH int }{
		{1280, 720, 1280, 720}, {1920, 1080, 1920, 1080}, {2560, 1440, 2560, 1440},
		{3840, 2160, 3840, 2160}, {1921, 1081, 1920, 1080}, {5120, 2880, 3840, 2160},
		{5120, 1440, 3840, 1080}, {2160, 3840, 1214, 2160}, {1, 720, 0, 0},
	} {
		if w, h := FitCaptureSize(tt.w, tt.h, 3840, 2160); w != tt.wantW || h != tt.wantH {
			t.Errorf("FitCaptureSize(%dx%d) = %dx%d, want %dx%d", tt.w, tt.h, w, h, tt.wantW, tt.wantH)
		}
	}
}

func TestTargetBitrate(t *testing.T) {
	for _, tt := range []struct {
		w, h, fps int
		low, high uint32
	}{
		{1280, 720, 15, 4_000_000, 4_000_000}, {1280, 720, 60, 8_000_000, 8_000_000},
		{1920, 1080, 60, 14_000_000, 16_000_000}, {2560, 1440, 60, 26_000_000, 27_000_000},
		{2560, 1600, 60, 29_000_000, 30_000_000}, {3840, 2160, 30, 29_000_000, 30_000_000},
		{2560, 1600, 120, 58_000_000, 60_000_000}, {3840, 2160, 60, 60_000_000, 60_000_000}, {math.MaxInt, math.MaxInt, math.MaxInt, 60_000_000, 60_000_000},
		{2, 2, math.MaxInt, 60_000_000, 60_000_000}, {0, 720, 60, 4_000_000, 4_000_000},
	} {
		if got := TargetBitrate(tt.w, tt.h, tt.fps); got < tt.low || got > tt.high {
			t.Errorf("%dx%d@%d = %d, want [%d,%d]", tt.w, tt.h, tt.fps, got, tt.low, tt.high)
		}
	}
	var prev uint32
	for w := 2; w <= 4096; w++ {
		got := TargetBitrate(w, 1600, 60)
		if got < prev {
			t.Fatalf("bitrate decreased at width %d: %d -> %d", w, prev, got)
		}
		prev = got
	}
}

func TestFrameCounterIsInPixels(t *testing.T) {
	raw := make([]byte, rawSize)
	for _, v := range []uint32{0, 9, 17, 1025, 0xffffff} {
		Pattern(raw, v)
		n, ok := ReadCounter(raw)
		if !ok || n != v {
			t.Fatalf("want %d got %d,%v", v, n, ok)
		}
	}
	if _, ok := ReadCounter(make([]byte, rawSize)); ok {
		t.Fatal("blank frame counted")
	}
}
func TestAnnexBParameterSets(t *testing.T) {
	n := normalizer{}
	avcc := []byte{1, 66, 0x40, 31, 255, 225, 0, 4, 0x67, 66, 0x40, 31, 1, 0, 2, 0x68, 1}
	if e := n.header(avcc); e != nil {
		t.Fatal(e)
	}
	au, e := n.sample([]byte{0, 0, 0, 2, 0x65, 0x55})
	if e != nil || !Keyframe(au) {
		t.Fatal(e)
	}
	want := []byte{0, 0, 0, 1, 0x67, 66, 0x40, 31, 0, 0, 0, 1, 0x68, 1, 0, 0, 0, 1, 0x65, 0x55}
	if !bytes.Equal(want, au) {
		t.Fatalf("unexpected AU %x", au)
	}
	aud := []byte{0, 0, 0, 1, 9, 0x10}
	au, e = n.sample([]byte{0, 0, 0, 2, 9, 0x10, 0, 0, 0, 2, 0x65, 0x55})
	if e != nil || !bytes.Equal(au, append(aud, want...)) {
		t.Fatalf("expected AUD before parameter sets: %x, %v", au, e)
	}
	if _, e = n.sample([]byte{0, 0, 0, 8, 1}); e == nil {
		t.Fatal("accepted truncated sample")
	}
	empty := normalizer{}
	if _, e = empty.sample([]byte{0, 0, 1, 0x65, 1}); e == nil {
		t.Fatal("accepted IDR without SPS/PPS")
	}
	for _, bad := range [][]byte{{1}, {1, 66, 0x40, 31, 255, 225, 255, 255}, {1, 0, 0, 0, 0, 0, 0}} {
		if e = n.header(bad); e == nil {
			t.Fatalf("accepted corrupt avcC %x", bad)
		}
	}
}

func TestIDRRequiresInBandParameterSets(t *testing.T) {
	sps := []byte{0, 0, 0, 1, 0x67, 100, 0, 52}
	pps := []byte{0, 0, 1, 0x68, 0x22}
	sei := []byte{0, 0, 1, 6, 0x80}
	idr := []byte{0, 0, 0, 1, 0x65, 0x55}
	delta := []byte{0, 0, 1, 0x41, 0x11}
	for _, tc := range []struct {
		name        string
		nals        [][]byte
		key, usable bool
	}{
		{"tagged", [][]byte{sps, pps, sei, idr, idr}, true, true},
		{"bare", [][]byte{idr}, true, false},
		{"missing sps", [][]byte{pps, idr}, true, false},
		{"missing pps", [][]byte{sps, sei, idr}, true, false},
		{"late sets", [][]byte{idr, sps, pps}, true, false},
		{"short sps", [][]byte{sps[:6], pps, idr}, true, false},
		{"short pps", [][]byte{sps, pps[:4], idr}, true, false},
		{"empty slice", [][]byte{sps, pps, idr[:5]}, true, false},
		{"mixed slices", [][]byte{sps, pps, delta, idr}, true, false},
		{"delta", [][]byte{delta}, false, false},
		{"sets alone", [][]byte{sps, pps}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			au := bytes.Join(tc.nals, nil)
			key, usable := InspectIDR(au)
			if key != tc.key || usable != tc.usable || Keyframe(au) != tc.key {
				t.Fatalf("IDR=%t usable=%t Keyframe=%t", key, usable, Keyframe(au))
			}
		})
	}
}

func TestAVCLengthOverlapsAnnexBStartCode(t *testing.T) {
	var n normalizer
	if err := n.header([]byte{1, 66, 0x40, 31, 255, 225, 0, 4, 0x67, 0x42, 0x40, 31, 1, 0, 2, 0x68, 1}); err != nil {
		t.Fatal(err)
	}
	idr := append([]byte{0x65}, bytes.Repeat([]byte{0x55}, 299)...)
	input := append([]byte{0, 0, 1, 0x2c}, idr...)
	got, err := n.sample(input)
	want := append([]byte{0, 0, 0, 1, 0x67, 0x42, 0x40, 31, 0, 0, 0, 1, 0x68, 1, 0, 0, 0, 1}, idr...)
	if err != nil || !bytes.Equal(got, want) || !Keyframe(got) {
		t.Fatalf("300-byte AVC IDR not normalized: len=%d err=%v", len(got), err)
	}
	if _, err := n.sample(input[:len(input)-1]); err == nil {
		t.Fatal("truncated AVC accepted as Annex B")
	}
}

func TestLevel52Capture(t *testing.T) {
	for _, tc := range [][3]int{{1920, 1080, 240}, {2560, 1440, 144}, {2560, 1600, 129}, {3840, 2160, 64}, {13, 2, 0}} {
		if got := CaptureFPS(tc[0], tc[1]); got != tc[2] {
			t.Fatal(tc, got)
		}
	}
	var n normalizer
	if n.remember([]byte{0x67, 100, 0, 52}) != nil || n.remember([]byte{0x67, 100, 0, 53}) == nil {
		t.Fatal("SPS level limit")
	}
}
func TestLevel51Capture(t *testing.T) {
	for _, tc := range [][3]int{{1920, 1080, 120}, {2560, 1440, 68}, {3840, 2160, 30}, {5120, 1440, 60}, {3440, 1440, 50}} {
		w, h := FitCaptureSize(tc[0], tc[1], 3840, 2160)
		fps := CaptureFPSForLevel(w, h, 51)
		mb := ((w + 15) / 16) * ((h + 15) / 16)
		if fps != tc[2] || mb*fps > 983040 || mb > 36864 {
			t.Errorf("%dx%d -> %dx%d@%d", tc[0], tc[1], w, h, fps)
		}
	}
	for _, sps := range [][]byte{{0x67, 100, 0, 51}, {0x67, 77, 0, 51}, {0x67, 66, 0x40, 51}} {
		var n normalizer
		if err := n.remember(sps); err != nil {
			t.Fatalf("compatible fallback %x: %v", sps, err)
		}
	}
	for _, sps := range [][]byte{{0x67, 100, 0, 52}, {0x67, 110, 0, 51}, {0x67, 66, 0, 51}, {0x67, 66, 0}} {
		n := normalizer{maxLevel: 51}
		if _, err := n.sample(append(startCode[:len(startCode):len(startCode)], sps...)); err == nil {
			t.Errorf("accepted SPS %x", sps)
		}
	}
}
func TestIdenticalCaptureDelivery(t *testing.T) {
	var p capturePacer
	start := time.Now()
	var encoded []int
	for i := 0; i <= 25; i++ {
		now := start.Add(time.Duration(i) * 20 * time.Millisecond)
		pixels := []byte{1, 2, 3}
		if i >= 24 {
			pixels[1]++
		}
		if p.due(now, pixels, true, false) {
			encoded = append(encoded, i)
			p.accepted(now, pixels)
		}
	}
	if !slices.Equal(encoded, []int{0, 1, 2, 12, 22, 24, 25}) {
		t.Fatalf("encoded ticks %v", encoded)
	}
}
func TestDelayedEncoderIDR(t *testing.T) {
	key := []byte{0, 0, 1, 0x65}
	delta := []byte{0, 0, 1, 0x41}
	start := time.Now()
	var k keyRecovery
	k.emitted(start, key)
	// Five-fps idle, ForceKeyFrame ignored for the first two accepted frames.
	for tick := 1; tick <= 53; tick++ {
		now := start.Add(time.Duration(tick) * 200 * time.Millisecond)
		force := k.request(now, false)
		if force != (tick >= 50 && tick <= 52) {
			t.Fatalf("force=%v at idle tick %d", force, tick)
		}
		au := delta
		if force {
			k.accepted(errors.New("ForceKeyFrame unsupported"), func(string) {})
			if k.attempts == 3 {
				au = key
			}
		}
		k.emitted(now, au)
	}
	if !k.request(start.Add(11*time.Second), true) || !k.request(start.Add(11*time.Second), false) {
		t.Fatal("lost explicit PLI before IDR")
	}
}

func TestIgnoredForceHasBoundedRecovery(t *testing.T) {
	var k keyRecovery
	var logs int
	now := time.Now()
	log := func(string) { logs++ }
	ignored := errors.New("encoder ignored ForceKeyFrame")
	for i := 0; i < maxForceInputs; i++ {
		if k.needsRestart() || !k.request(now, false) {
			t.Fatalf("request lost/restarted after %d inputs", i)
		}
		k.accepted(ignored, log)
		k.emitted(now, []byte{0, 0, 1, 0x41})
	}
	if !k.needsRestart() || logs != 1 {
		t.Fatalf("restart=%v logs=%d", k.needsRestart(), logs)
	}
	k.emitted(now, []byte{0, 0, 1, 0x65})
	if k.request(now, false) || k.needsRestart() {
		t.Fatal("actual IDR did not clear recovery")
	}
}

func TestAsyncEncoderCredits(t *testing.T) {
	for _, readyDuringCapture := range []bool{false, true} {
		pending, ready := false, false
		pushes, outputs := 0, 0
		drain := func() error {
			if pending && ready {
				outputs++
				pending, ready = false, false
			}
			return nil
		}
		capture := func() error {
			ready = true
			accepted, err := pushWithDrain(func() (bool, error) {
				pushes++
				if pending {
					return false, nil
				}
				pending, ready = true, false
				return true, nil
			}, drain)
			if err != nil || !accepted {
				t.Fatalf("dropped frame: %v", err)
			}
			return nil
		}
		for range 120 {
			ready = !readyDuringCapture
			if err := encoderTick(drain, capture); err != nil {
				t.Fatal(err)
			}
		}
		ready = true
		drain()
		wantPushes := 120
		if readyDuringCapture {
			wantPushes += 119
		}
		if pushes != wantPushes || outputs != 120 {
			t.Fatalf("pushes=%d outputs=%d", pushes, outputs)
		}
	}
	attempts := 0
	ok, err := pushWithDrain(func() (bool, error) { attempts++; return false, nil }, func() error { return nil })
	if ok || err != nil || attempts != 2 {
		t.Fatal(ok, err, attempts)
	}
}
func TestDrainInterval(t *testing.T) {
	for fps, want := range map[int]time.Duration{30: 4 * time.Millisecond, 60: 4 * time.Millisecond, 120: 4 * time.Millisecond, 240: time.Second / 240 / 2, 1000: time.Millisecond} {
		if got := drainInterval(fps); got != want {
			t.Errorf("drainInterval(%d)=%v want %v", fps, got, want)
		}
	}
}

func TestHEVCKeyFrameNormalization(t *testing.T) {
	au := func(types ...byte) []byte {
		var b []byte
		for _, k := range types {
			b = addNAL(b, []byte{k << 1, 1, 0x80})
		}
		return b
	}
	sets := au(32, 33, 34)
	for k := byte(0); k <= 31; k++ {
		key := k >= 16 && k <= 21
		if is, usable := InspectKeyFrame("hevc", au(32, 33, 34, k)); is != key || usable != key {
			t.Fatal(k, is, usable)
		}
		if !key {
			continue
		}
		for _, partial := range [][]byte{au(33, 34, k), au(32, 34, k), au(32, 33, k, 34), au(k), au(32, 33, 34, 1, k)} {
			if is, usable := InspectKeyFrame("hevc", partial); !is || usable {
				t.Fatal(k, partial)
			}
		}
		n := normalizer{codec: "hevc"}
		if _, err := n.sample(au(k)); err == nil {
			t.Fatal("missing headers")
		}
		if err := n.header(sets); err != nil {
			t.Fatal(err)
		}
		for _, sample := range [][]byte{au(k), au(34, k), au(32, 33, 34, k)} {
			got, err := n.sample(sample)
			if err != nil || !bytes.Equal(got, au(32, 33, 34, k)) {
				t.Fatal(k, got, err)
			}
		}
		if b, err := n.sample(au(35, 39, k)); err != nil || !bytes.Equal(b, au(35, 32, 33, 34, 39, k)) {
			t.Fatal("AUD order", b, err)
		}
		if b, err := n.sample(au(1)); err != nil || !bytes.Equal(b, au(1)) {
			t.Fatal("delta", b, err)
		}
	}
	n := normalizer{codec: "hevc"}
	if b, err := n.sample(sets); err != nil || len(b) != 0 {
		t.Fatal("parameter sets only")
	}
	updated := au(33)
	updated[6] = 0x81
	if _, err := n.sample(append(updated, au(1)...)); err != nil {
		t.Fatal(err)
	}
	if b, err := n.sample(au(21)); err != nil || b[13] != 0x81 {
		t.Fatal("stale SPS")
	}
	hvcc := make([]byte, 23)
	hvcc[0], hvcc[21], hvcc[22] = 1, 3, 3
	for k := byte(32); k <= 34; k++ {
		hvcc = append(hvcc, k, 0, 1, 0, 3, k<<1, 1, 0x80)
	}
	n = normalizer{codec: "hevc"}
	if err := n.header(hvcc); err != nil {
		t.Fatal(err)
	}
	if b, err := n.sample([]byte{0, 0, 0, 3, 38, 1, 0x80}); err != nil || !bytes.Equal(b, au(32, 33, 34, 19)) {
		t.Fatal(b, err)
	}
	if n.header(hvcc[:len(hvcc)-1]) == nil {
		t.Fatal("truncated hvcC accepted")
	}
}
