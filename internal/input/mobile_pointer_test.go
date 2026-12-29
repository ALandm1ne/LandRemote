package input

import (
	"landremote/internal/media"
	"testing"
)

func TestMapMobileCapture(t *testing.T) {
	g := media.SourceGeometry{SourceRevision: 1, DisplayRevision: 1, CaptureX: -500, CaptureY: 15, CaptureW: 5, CaptureH: 3, VideoX: 3, VideoY: 1, VideoW: 4, VideoH: 2, EncodedW: 8, EncodedH: 4}
	if _, ok := MapMobilePoint(g, 2, 2); ok {
		t.Fatal("letterbox")
	}
	if _, ok := MapMobilePoint(g, 7, 2); ok {
		t.Fatal("off picture")
	}
	pos, ok := MapMobilePoint(g, 5, 2)
	if !ok || pos.X != 49151 || pos.Y != 65535 {
		t.Fatal(pos)
	}
}
