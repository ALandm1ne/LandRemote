package winclipboard

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"math"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"landremote/internal/clipboardwire"
)

type filePullFunc func(context.Context, clipboardwire.FileContentPullReq) ([]byte, error)

func (f filePullFunc) Pull(ctx context.Context, r clipboardwire.FileContentPullReq) ([]byte, error) {
	return f(ctx, r)
}

func fileTestManager(t *testing.T) *DelayedFileOfferManager {
	t.Helper()
	caps := clipboardwire.FileCapabilities{Version: clipboardwire.Version2, LazyFiles: true}
	m := NewDelayedFileOfferManager(caps, caps)
	t.Cleanup(m.Revoke)
	if mode := m.SetPolicy(fileTestGrant()); !mode.Allowed || mode.FallbackToSlice3 {
		t.Fatal(mode)
	}
	return m
}

func fileTestGrant() clipboardwire.FilePolicy {
	return clipboardwire.FilePolicy{ClipboardEnabled: true, FilesEnabled: true, OrdinaryDesktop: true}
}

func fileTestOffer() clipboardwire.FileOffer {
	return clipboardwire.FileOffer{OfferID: remoteOffer().Ref, Entries: []clipboardwire.FileDescriptorEntry{
		{Name: "资料", Attributes: clipboardwire.FileAttributeDirectory},
		{Name: "资料/test.bin", Size: 1<<33 + 17},
		{Name: "empty"},
	}}
}

func fileTestOpen(t *testing.T, m *DelayedFileOfferManager, ctx context.Context) *RemoteFileStream {
	t.Helper()
	s, err := m.Open(ctx, fileTestOffer().OfferID, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// Synthetic ordered channel. Even cancellation takes the full codec path.
func fileLoopback(host *DelayedFileOfferManager) *clipboardwire.FileClient {
	var c clipboardwire.FileClient
	transfer := func(f clipboardwire.FileFrame) (clipboardwire.FileFrame, error) {
		b, err := clipboardwire.EncodeFileFrame(f)
		if err != nil {
			return nil, err
		}
		return clipboardwire.DecodeFileFrame(b)
	}
	c.Send = func(ctx context.Context, f clipboardwire.FileFrame) error {
		frame, err := transfer(f)
		if err != nil {
			return err
		}
		switch m := frame.(type) {
		case clipboardwire.FileContentPullReq:
			_, err = host.StartSend(m, func(ctx context.Context, resp clipboardwire.FileFrame) error {
				v, err := transfer(resp)
				if err != nil {
					return err
				}
				return c.Push(v)
			})
			return err
		case clipboardwire.FileContentPullCancel:
			host.CancelSend(m)
			return nil
		}
		return ErrUnsupported
	}
	return &c
}

func TestFileCopyPaste(t *testing.T) {
	host, viewer := fileTestManager(t), fileTestManager(t)
	o := fileTestOffer()
	var calls, readBytes atomic.Int64
	fill := func(p []byte, off int64) {
		for i := range p {
			p[i] = byte((int64(i) + off) % 251)
		}
	}
	frames, err := host.OfferLocal(t.Context(), o, time.Minute, func(ctx context.Context, r clipboardwire.FileContentPullReq, p []byte) (int, error) {
		calls.Add(1)
		readBytes.Add(int64(len(p)))
		if r.FileIndex != 1 {
			return 0, ErrUnsupported
		}
		fill(p, r.Offset)
		return len(p), nil
	})
	if err != nil || len(frames) != 1 {
		t.Fatal(err)
	}
	var a clipboardwire.FileOfferAssembler
	received, err := a.Push(frames[0])
	if err != nil || received == nil {
		t.Fatal(err)
	}
	if err = viewer.InstallRemote(t.Context(), *received, time.Minute, fileLoopback(host), nil); err != nil {
		t.Fatal(err)
	}
	received.Entries[1].Size = 0
	b, err := viewer.Descriptor(o.OfferID)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := UnmarshalFileGroupDescriptorW(b)
	if err != nil || entries[1] != o.Entries[1] {
		t.Fatal(entries, err)
	}
	for _, index := range []uint32{0, 3, math.MaxUint32} {
		if _, err := viewer.Open(t.Context(), o.OfferID, index); err == nil {
			t.Fatal("invalid lindex", index)
		}
	}
	empty, err := viewer.Open(t.Context(), o.OfferID, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer empty.Close()
	if n, err := empty.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Fatal(n, err)
	}
	s := fileTestOpen(t, viewer, t.Context())
	if s.Size() != o.Entries[1].Size {
		t.Fatal(s.Size())
	}
	if pos, err := s.Seek(0, io.SeekEnd); pos != s.Size() || err != nil {
		t.Fatal(pos, err)
	}
	if n, err := s.ReadAt(nil, 0); n != 0 || err != nil {
		t.Fatal(n, err)
	}
	if calls.Load() != 0 || readBytes.Load() != 0 {
		t.Fatal("read file data during copy or descriptor enumeration")
	}
	if _, err := s.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	check := func(off int64, n int, sequential bool, wantErr error) {
		t.Helper()
		data := make([]byte, n)
		want := make([]byte, min(int64(n), max(0, s.Size()-off)))
		fill(want, off)
		var got int
		var err error
		if sequential {
			got, err = s.Read(data)
		} else {
			got, err = s.ReadAt(data, off)
		}
		if err != wantErr || got != len(want) || !bytes.Equal(data[:got], want) {
			t.Fatalf("offset %d read %d bytes, err %v", off, got, err)
		}
	}
	const window = clipboardwire.MaxFileRangeBytes
	for i := range 64 {
		check(int64(i)*4096, 4096, true, nil)
	}
	check(1, 100, false, nil)
	if calls.Load() != 1 || readBytes.Load() != window {
		t.Fatal("4 KiB round trips", calls.Load(), readBytes.Load())
	}
	check(window, window+5, true, nil)
	if calls.Load() != 3 || cap(s.cache) > window {
		t.Fatal("unbounded cache", calls.Load(), cap(s.cache))
	}
	check(s.Size()-7, 8, false, io.EOF)
	check(s.Size(), 1, false, io.EOF)
	if calls.Load() != 4 || readBytes.Load() != 3*window+7 {
		t.Fatal("over-read at EOF", readBytes.Load())
	}
	check(0, 32, false, nil)
	if calls.Load() != 5 {
		t.Fatal("window did not slide")
	}
	if pos, err := s.Seek(0, io.SeekCurrent); pos != 2*window+5 || err != nil {
		t.Fatal("ReadAt moved the cursor", pos, err)
	}
	if _, err := s.ReadAt(nil, -1); !errors.Is(err, fs.ErrInvalid) {
		t.Fatal(err)
	}
	for _, offset := range []int64{math.MinInt64, math.MaxInt64} {
		if _, err := s.Seek(offset, io.SeekEnd); !errors.Is(err, fs.ErrInvalid) {
			t.Fatal("seek overflow", err)
		}
	}
}

func TestCancelWirePaste(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host, viewer := fileTestManager(t), fileTestManager(t)
		o := fileTestOffer()
		started, stopped := make(chan struct{}), make(chan struct{})
		_, err := host.OfferLocal(t.Context(), o, time.Minute, func(ctx context.Context, _ clipboardwire.FileContentPullReq, _ []byte) (int, error) {
			close(started)
			<-ctx.Done()
			close(stopped)
			return 0, ctx.Err()
		})
		if err != nil {
			t.Fatal(err)
		}
		if err = viewer.InstallRemote(t.Context(), o, time.Minute, fileLoopback(host), nil); err != nil {
			t.Fatal(err)
		}
		s := fileTestOpen(t, viewer, t.Context())
		done := make(chan error, 2)
		for range 2 {
			go func() { _, err := s.Read(make([]byte, 1)); done <- err }()
		}
		<-started
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		select {
		case <-stopped:
		default:
			t.Fatal("cancel never reached the sender")
		}
		if len(done) != 2 || <-done != io.ErrClosedPipe || <-done != io.ErrClosedPipe {
			t.Fatal("blocked readers")
		}
	})
}

func TestFileStreamRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := fileTestManager(t)
		var tries atomic.Int32
		release := make(chan struct{})
		source := filePullFunc(func(ctx context.Context, r clipboardwire.FileContentPullReq) ([]byte, error) {
			switch tries.Add(1) {
			case 1:
				// A tardy transport must not block the consumer or inject
				// bytes into the next read after the deadline.
				<-release
				return bytes.Repeat([]byte{99}, int(r.Length)), nil
			case 2:
				return []byte{1}, nil
			case 3:
				return nil, io.ErrClosedPipe
			case 4:
				return nil, io.EOF
			}
			return make([]byte, r.Length), nil
		})
		if err := m.InstallRemote(t.Context(), fileTestOffer(), time.Minute, source, nil); err != nil {
			t.Fatal(err)
		}
		s := fileTestOpen(t, m, t.Context())
		p := make([]byte, 1)
		for _, want := range []error{context.DeadlineExceeded, io.ErrUnexpectedEOF, io.ErrClosedPipe, io.ErrUnexpectedEOF} {
			if n, err := s.Read(p); n != 0 || err != want {
				t.Fatal(n, err)
			}
		}
		if n, err := s.Read(p); err != nil || n != 1 || p[0] != 0 {
			t.Fatal(n, err, p)
		}
		close(release)
		synctest.Wait()
		if n, err := s.Read(p); err != nil || n != 1 || p[0] != 0 || tries.Load() != 5 || len(m.pulls) != 0 {
			t.Fatal("late result or leaked slot", n, err)
		}
	})
}

func TestRemoteFileFingerprint(t *testing.T) {
	m := fileTestManager(t)
	o := fileTestOffer()
	o.Entries[1].Size = 1
	o.Entries[1].Fingerprint = rendered([]byte{1}).SHA256
	if err := m.InstallRemote(t.Context(), o, time.Minute, filePullFunc(zeroRange), nil); err != nil {
		t.Fatal(err)
	}
	s := fileTestOpen(t, m, t.Context())
	if n, err := s.Read(make([]byte, 1)); n != 0 || err != clipboardwire.ErrFileStale {
		t.Fatal("accepted file changed since copy", n, err)
	}
}

func TestFileReadFailurePreservesCursor(t *testing.T) {
	m := fileTestManager(t)
	o := fileTestOffer()
	var calls int
	source := filePullFunc(func(ctx context.Context, r clipboardwire.FileContentPullReq) ([]byte, error) {
		calls++
		if calls == 2 {
			return nil, clipboardwire.ErrFileBusy
		}
		return bytes.Repeat([]byte{7}, int(r.Length)), nil
	})
	if err := m.InstallRemote(t.Context(), o, time.Minute, source, nil); err != nil {
		t.Fatal(err)
	}
	s := fileTestOpen(t, m, t.Context())
	buf := make([]byte, clipboardwire.MaxFileRangeBytes+1)
	if n, err := s.Read(buf); n != 0 || !errors.Is(err, clipboardwire.ErrFileBusy) || !bytes.Equal(buf, make([]byte, len(buf))) {
		t.Fatal(n, err)
	}
	if pos, err := s.Seek(0, io.SeekCurrent); pos != 0 || err != nil {
		t.Fatal(pos, err)
	}
	if n, err := s.Read(buf); n != len(buf) || err != nil || !bytes.Equal(buf, bytes.Repeat([]byte{7}, len(buf))) {
		t.Fatal(n, err)
	}
}
