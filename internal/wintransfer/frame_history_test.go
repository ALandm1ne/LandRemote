package wintransfer

import (
	"errors"
	"math/rand/v2"
	"testing"
	"time"

	"landremote/internal/dropwire"
	"landremote/internal/input"
)

func freshFrame(t *testing.T) (*FrameHistory, dropwire.CaptureIdentity, dropwire.Geometry) {
	t.Helper()
	g := dropwire.Geometry{SourceID: 1, GeometryRevision: 1, FirstCaptureSerial: 2, EncodedWidth: 1920, EncodedHeight: 1080,
		Video: dropwire.Rect{X: 20, Width: 1880, Height: 1080}, Monitor: dropwire.Rect{X: -3840, Width: 3840, Height: 2160}, Flags: 3}
	id := dropwire.CaptureIdentity{SessionEpoch: 42, SourceID: 1, GeometryRevision: 1, CaptureSerial: 2}
	h := NewFrameHistory(id.SessionEpoch)
	if err := h.Activate(g); err != nil {
		t.Fatal(err)
	}
	return h, id, g
}

func TestFrameHistoryDrop(t *testing.T) {
	h, id, g := freshFrame(t)
	if err := h.RecordSent(id, false); err == nil {
		t.Fatal("partial access unit was eligible")
	}
	if _, _, err := h.MapPoint(id, 20, 0); !errors.Is(err, dropwire.ErrUnknownFrame) {
		t.Fatal(err)
	}
	if err := h.RecordSent(id, true); err != nil {
		t.Fatal(err)
	}
	if x, y, err := h.MapPoint(id, 20, 0); err != nil || x != -3840 || y != 0 {
		t.Fatal(x, y, err)
	}
	if _, _, err := h.MapPoint(id, 19, 0); !errors.Is(err, dropwire.ErrInvalidPoint) {
		t.Fatal(err)
	}
	for _, mutate := range []func(*dropwire.CaptureIdentity){
		func(i *dropwire.CaptureIdentity) { i.SessionEpoch++ }, func(i *dropwire.CaptureIdentity) { i.SourceID++ },
		func(i *dropwire.CaptureIdentity) { i.GeometryRevision++ }, func(i *dropwire.CaptureIdentity) { i.CaptureSerial++ },
	} {
		stale := id
		mutate(&stale)
		if got, err := (*UserContext)(nil).ResolveFrameDrop(h, stale, 20, 0, true, true); got != nil ||
			(!errors.Is(err, ErrStaleDropGeometry) && !errors.Is(err, dropwire.ErrUnknownFrame)) {
			t.Fatal("stale frame reached hit test", err)
		}
	}
	aged := h.records[id.CaptureSerial]
	aged.SentAt = time.Now().Add(-6 * time.Second)
	h.records[id.CaptureSerial] = aged
	if err := h.RecordSent(id, true); err == nil {
		t.Fatal("duplicate refreshed age")
	}
	if _, _, err := h.MapPoint(id, 20, 0); !errors.Is(err, dropwire.ErrUnknownFrame) {
		t.Fatal(err)
	}
	fresh := id
	for range 2048 {
		fresh.CaptureSerial++
		if err := h.RecordSent(fresh, true); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := h.records[id.CaptureSerial]; ok || len(h.records) != 2048 {
		t.Fatal("frame history did not evict")
	}
	if h.RecordSent(id, true) == nil {
		t.Fatal("evicted frame regained eligibility")
	}
	h.Invalidate(1, 1)
	if h.Current(fresh) || h.Activate(g) == nil || h.RecordSent(fresh, true) == nil {
		t.Fatal("stale source revived")
	}
	for _, source := range []uint64{2, 3} {
		g.GeometryRevision++
		g.SourceID = source
		fresh.SourceID, fresh.GeometryRevision = source, g.GeometryRevision
		if err := h.Activate(g); err != nil {
			t.Fatal(err)
		}
		h.Invalidate(1, 1)
		if err := h.RecordSent(fresh, true); err != nil {
			t.Fatal(err)
		}
		if _, _, err := h.MapPoint(id, 20, 0); !errors.Is(err, ErrStaleDropGeometry) {
			t.Fatal(err)
		}
	}
}

func TestFrameDropMatchesLegacyGeometry(t *testing.T) {
	random := rand.New(rand.NewPCG(811, 2026))
	_, id, g := freshFrame(t)
	for range 100000 {
		g.Video.Width, g.Video.Height = random.Int32N(1880)+1, random.Int32N(1080)+1
		g.Monitor.Width, g.Monitor.Height = random.Int32N(7680)+1, random.Int32N(4320)+1
		legacy := DropGeometryState{GeometryRevision: g.GeometryRevision, Video: input.Rect(g.Video), Monitor: input.Rect(g.Monitor)}
		px, py := random.Int32N(g.Video.Width)+g.Video.X, random.Int32N(g.Video.Height)+g.Video.Y
		x, y, err := legacy.MapPoint(DropCoordinateRequest{GeometryRevision: g.GeometryRevision, X: px, Y: py})
		wx, wy, e := g.MapPoint(id, px, py)
		if err != nil || e != nil || x != wx || y != wy {
			t.Fatal("geometry mismatch", g, px, py, x, y, wx, wy, e, err)
		}
	}
}

func TestFrameDropPreflightOnly(t *testing.T) {
	for _, bad := range []TargetDisposition{0, TargetAmbiguous, TargetUnsafe, TargetChanged, TargetUnknown, 255} {
		if route, err := PlanFrameDrop(bad, true, true); route != "" || !errors.Is(err, ErrNoDropRoute) {
			t.Fatal("unsafe fallback", bad, route, err)
		}
	}
	for _, tc := range []struct {
		disposition  TargetDisposition
		ready, allow bool
		want         DropTargetClassification
	}{
		{TargetDirectory, true, true, DropTargetDirectory},
		{TargetOLECandidate, true, true, DropTargetOLEWindow},
		{TargetOLECandidate, false, true, DropTargetFallbackDownloads},
		{TargetOLECandidate, false, false, ""},
		{TargetNoCompatibleApplication, true, false, ""},
		{TargetNoCompatibleApplication, false, true, DropTargetFallbackDownloads},
	} {
		got, err := PlanFrameDrop(tc.disposition, tc.ready, tc.allow)
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Fatal(tc, got, err)
		}
	}
}
