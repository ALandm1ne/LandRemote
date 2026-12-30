//go:build windows && amd64

package winclipboard

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	diag "landremote/internal/interactiondiag"
)

func TestMarshalAbandonedOnMTA(t *testing.T) {
	m := fileTestManager(t)
	o := fileTestOffer()
	if err := m.InstallRemote(t.Context(), o, time.Minute, filePullFunc(zeroRange), nil); err != nil {
		t.Fatal(err)
	}
	var notifications atomic.Int32
	count := func(uint32) { notifications.Add(1) }
	f := &oleFiles{manager: m, id: o.OfferID, hooks: VirtualHooks{Open: count, Release: count}}
	s := fileTestOpen(t, m, t.Context())
	abandon := make(chan struct{})
	close(abandon)
	done := make(chan struct{})
	go func() { defer close(done); f.createPacket(s, make(chan marshalResult), abandon) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("MTA stuck on unclaimed stream")
	}
	if len(m.streams) != 0 || notifications.Load() != 0 {
		t.Fatal("unclaimed stream was leaked or counted as delivered")
	}
	events := diag.Default.Snapshot().Events
	for i := len(events) - 1; i >= 0; i-- {
		if e := events[i]; e.Stage == diag.MarshalReleased && e.Operation == o.OfferID.UpdateID {
			if e.HRESULT != 0 {
				t.Fatalf("CoReleaseMarshalData returned %#x", e.HRESULT)
			}
			return
		}
	}
	t.Fatal("marshal release not observed")
}

func TestOLECopyToReentrantRelease(t *testing.T) {
	for _, status := range []windows.Handle{windows.E_FAIL, windows.S_OK} {
		m := fileTestManager(t)
		o := fileTestOffer()
		if err := m.InstallRemote(t.Context(), o, time.Minute, filePullFunc(zeroRange), nil); err != nil {
			t.Fatal(err)
		}
		f := &oleFiles{manager: m, id: o.OfferID, allowed: func() bool { return true }}
		stream := f.object(fileTestOpen(t, m, context.Background()))
		write := windows.NewCallback(func(_ uintptr, _ *byte, n uint32, out *uint32) windows.Handle {
			var pos uint64
			if hr := stream.seek(0, 1, &pos); hr != 0 || pos != uint64(n) {
				t.Errorf("reentrant seek %#x %d", hr, pos)
			}
			*out = n - 1
			stream.release()
			return status
		})
		dst := &oleDestination{table: &[5]uintptr{4: write}}
		want := status
		if status == windows.S_OK {
			want = windows.STG_E_WRITEFAULT
		}
		if hr := stream.copyTo(dst, 4, nil, nil); hr != want || stream.refs.Load() != 0 || len(m.streams) != 0 {
			t.Fatalf("CopyTo=%#x refs=%d", hr, stream.refs.Load())
		}
	}
}

func TestOLEReadRevokedAtCommit(t *testing.T) {
	m := fileTestManager(t)
	o := fileTestOffer()
	if err := m.InstallRemote(t.Context(), o, time.Minute, filePullFunc(zeroRange), nil); err != nil {
		t.Fatal(err)
	}
	var gates atomic.Int32
	f := &oleFiles{manager: m, id: o.OfferID, allowed: func() bool { return gates.Add(1) == 1 }}
	s := fileTestOpen(t, m, t.Context())
	// Keep the range pull out of the interval monitored by the ownership watchdog.
	if _, err := s.ReadAt(make([]byte, 4), 0); err != nil {
		t.Fatal(err)
	}
	obj := f.object(s)
	defer obj.release()
	var n uint32
	data := [4]byte{1, 2, 3, 4}
	if hr := obj.read(&data[0], 4, &n); hr != windows.STG_E_REVERTED || n != 0 || data != [4]byte{} || s.pos != 0 {
		t.Fatalf("failed read %#x %d %v cursor %d", hr, n, data, s.pos)
	}
}
