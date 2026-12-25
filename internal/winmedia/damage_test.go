package winmedia

import "testing"

func TestDamageClassification(t *testing.T) {
	var stats CaptureDamageStats
	for _, tc := range []struct {
		name                  string
		d                     FrameDamageInfo
		static, partial, full bool
	}{
		{"degenerate", FrameDamageInfo{}, false, false, false},
		{"empty delta", FrameDamageInfo{HasMetadata: true, FrameAreaPixels: 100}, true, false, false},
		{"sub-permille", FrameDamageInfo{HasMetadata: true, FrameAreaPixels: 10000, DirtyAreaPixels: 1}, false, true, false},
		{"full bounding box with gaps", FrameDamageInfo{HasMetadata: true, Width: 10, Height: 10,
			FrameAreaPixels: 100, DirtyAreaPixels: 2, DirtyCoverageMilli: 20, BoundingDirtyRect: DamageRect{0, 0, 10, 10}}, false, true, false},
		{"complete union", FrameDamageInfo{HasMetadata: true, FrameAreaPixels: 100, DirtyAreaPixels: 100, DirtyCoverageMilli: 1000}, false, false, true},
		{"missing metadata", FrameDamageInfo{FrameAreaPixels: 100, DirtyAreaPixels: 100, DirtyCoverageMilli: 1000}, false, false, true},
		{"overflow", FrameDamageInfo{MetadataOverflowFallback: true, FrameAreaPixels: 100, DirtyAreaPixels: 100, DirtyCoverageMilli: 1000}, false, false, true},
	} {
		if tc.d.Static() != tc.static || tc.d.Partial() != tc.partial || tc.d.Full() != tc.full {
			t.Errorf("%s: incorrect classification %+v", tc.name, tc.d)
		}
		stats.record(tc.d)
	}
	if stats.Frames != 6 || stats.MetadataFrames != 4 || stats.OverflowFallbacks != 1 ||
		stats.StaticFrames != 1 || stats.PartialFrames != 2 || stats.FullFrames != 3 || !stats.Latest.MetadataOverflowFallback {
		t.Fatalf("unexpected aggregate %+v", stats)
	}
}
