package winclipboard

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"io"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"landremote/internal/clipboardwire"
)

func zeroRange(_ context.Context, r clipboardwire.FileContentPullReq) ([]byte, error) {
	return make([]byte, r.Length), nil
}

func TestFileFallback(t *testing.T) {
	caps := clipboardwire.FileCapabilities{Version: clipboardwire.Version2, LazyFiles: true}
	o := fileTestOffer()
	for _, missing := range []clipboardwire.FileCapabilities{{}, {Version: clipboardwire.Version2}, {Version: 1, LazyFiles: true}} {
		for _, pair := range [][2]clipboardwire.FileCapabilities{{missing, caps}, {caps, missing}} {
			m := NewDelayedFileOfferManager(pair[0], pair[1])
			mode := m.SetPolicy(fileTestGrant())
			if !mode.FallbackToSlice3 || !mode.Allowed {
				t.Fatal(mode)
			}
			if err := m.InstallRemote(t.Context(), o, time.Minute, filePullFunc(zeroRange), nil); err != ErrPaused {
				t.Fatal(err)
			}
		}
	}
	for _, deny := range []clipboardwire.FilePolicy{
		{FilesEnabled: true, OrdinaryDesktop: true},
		{ClipboardEnabled: true, OrdinaryDesktop: true},
		{ClipboardEnabled: true, FilesEnabled: true},
		{},
	} {
		m := fileTestManager(t)
		if err := m.InstallRemote(t.Context(), o, time.Minute, filePullFunc(zeroRange), nil); err != nil {
			t.Fatal(err)
		}
		s := fileTestOpen(t, m, t.Context())
		if _, err := s.Read(make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		if mode := m.SetPolicy(deny); mode.Allowed || !mode.FallbackToSlice3 {
			t.Fatal("failed closed", mode)
		}
		if _, err := m.Descriptor(o.OfferID); err != ErrPaused {
			t.Fatal(err)
		}
		if _, err := m.OfferLocal(t.Context(), o, time.Minute, nil); err != ErrPaused {
			t.Fatal(err)
		}
		m.SetPolicy(fileTestGrant())
		if _, err := s.ReadAt(make([]byte, 1), 0); err == nil {
			t.Fatal("cached file survived disabled policy")
		}
		if _, err := m.Open(t.Context(), o.OfferID, 1); err != clipboardwire.ErrFileStale {
			t.Fatal(err)
		}
		if err := m.InstallRemote(t.Context(), o, time.Minute, filePullFunc(zeroRange), nil); err != clipboardwire.ErrFileStale {
			t.Fatal("replayed after resume", err)
		}
	}
}

func TestDelayedOfferRevocation(t *testing.T) {
	for _, why := range []string{"clipboard changed", "secure desktop", "TTL", "new generation", "session cancelled", "local copy"} {
		t.Run(why, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := fileTestManager(t)
				o := fileTestOffer()
				o.Format = clipboardwire.FormatUTF8
				o.TextLen = 1
				started := make(chan struct{}, 2)
				block := func(ctx context.Context) error {
					started <- struct{}{}
					<-ctx.Done()
					return ctx.Err()
				}
				pull := filePullFunc(func(ctx context.Context, _ clipboardwire.FileContentPullReq) ([]byte, error) { return nil, block(ctx) })
				render := func(ctx context.Context, _ clipboardwire.Message, _ uint32) (Rendered, error) {
					return Rendered{}, block(ctx)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if err := m.InstallRemote(ctx, o, time.Second, pull, render); err != nil {
					t.Fatal(err)
				}
				s := fileTestOpen(t, m, t.Context())
				done := make(chan error, 2)
				go func() { _, err := s.Read(make([]byte, 1)); done <- err }()
				go func() { _, err := m.RenderFormat(t.Context(), o.OfferID, o.Format); done <- err }()
				<-started
				<-started
				switch why {
				case "clipboard changed":
					m.Revoke()
				case "secure desktop":
					m.SetPolicy(clipboardwire.FilePolicy{ClipboardEnabled: true, FilesEnabled: true})
				case "TTL":
					time.Sleep(time.Second)
				case "session cancelled":
					cancel()
				case "new generation":
					next := fileTestOffer()
					next.OfferID.Generation++
					next.OfferID.UpdateID = 1
					if err := m.InstallRemote(ctx, next, time.Minute, filePullFunc(zeroRange), nil); err != nil {
						t.Fatal(err)
					}
					if err := m.InstallRemote(ctx, o, time.Minute, pull, render); err != clipboardwire.ErrFileStale {
						t.Fatal("generation rollback", err)
					}
					if _, err := m.Descriptor(next.OfferID); err != nil {
						t.Fatal("stale generation displaced new offer", err)
					}
				case "local copy":
					if _, err := m.OfferLocal(ctx, fileTestOffer(), time.Minute, func(_ context.Context, _ clipboardwire.FileContentPullReq, p []byte) (int, error) { return len(p), nil }); err != nil {
						t.Fatal(err)
					}
				}
				synctest.Wait()
				if len(done) != 2 || <-done == nil || <-done == nil || len(m.pulls)+len(m.formats)+len(m.streams) != 0 {
					t.Fatal("pending reads or retained resources")
				}
				if _, err := m.Descriptor(o.OfferID); err == nil {
					t.Fatal("stale descriptor")
				}
			})
		})
	}
}

func TestSourceOnlyRevoke(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host, viewer := fileTestManager(t), fileTestManager(t)
		o := fileTestOffer()
		started := make(chan struct{})
		_, err := host.OfferLocal(t.Context(), o, time.Minute, func(ctx context.Context, _ clipboardwire.FileContentPullReq, _ []byte) (int, error) {
			close(started)
			<-ctx.Done()
			return 0, ctx.Err()
		})
		if err != nil {
			t.Fatal(err)
		}
		if err = viewer.InstallRemote(t.Context(), o, time.Minute, fileLoopback(host), nil); err != nil {
			t.Fatal(err)
		}
		s := fileTestOpen(t, viewer, t.Context())
		done := make(chan error, 1)
		go func() { _, err := s.Read(make([]byte, 1)); done <- err }()
		<-started
		host.Revoke()
		synctest.Wait()
		if len(done) != 1 || !errors.Is(<-done, clipboardwire.ErrFileStale) {
			t.Fatal("peer left waiting for a timeout")
		}
		if _, err := viewer.Descriptor(o.OfferID); err != clipboardwire.ErrFileStale {
			t.Fatal("retained stale offer after source revoke", err)
		}
	})
}

func TestDelayedPolicyWithWatcher(t *testing.T) {
	w, d := fakeWatcher(func(context.Context, clipboardwire.Message, uint32) (Rendered, error) {
		return rendered([]byte("abc")), nil
	})
	defer w.Close()
	m := fileTestManager(t)
	o := fileTestOffer()
	if err := m.InstallRemote(t.Context(), o, time.Minute, filePullFunc(zeroRange), nil); err != nil {
		t.Fatal(err)
	}
	if err := w.InstallRemoteOffer(remoteOffer()); err != nil {
		t.Fatal(err)
	}
	p := fileTestGrant()
	p.OrdinaryDesktop = false
	if mode, err := w.ApplyDelayedPolicy(m, p); err != nil || !mode.FallbackToSlice3 || mode.Allowed || d.listening || d.owned {
		t.Fatal(mode, err)
	}
	if mode, err := w.ApplyDelayedPolicy(m, fileTestGrant()); err != nil || mode.FallbackToSlice3 || !d.listening {
		t.Fatal(mode, err)
	}
	if _, _, err := w.resolve(clipboardwire.FormatUTF8, false); err == nil {
		t.Fatal("revived legacy delayed offer")
	}
	if _, err := m.Descriptor(o.OfferID); err == nil {
		t.Fatal("revived file offer")
	}
}

func TestMixedCopyFormatSender(t *testing.T) {
	m := fileTestManager(t)
	o := fileTestOffer()
	o.Format, o.TextLen = clipboardwire.FormatUTF8, 3
	_, err := m.OfferLocal(t.Context(), o, time.Minute, func(context.Context, clipboardwire.FileContentPullReq, []byte) (int, error) {
		t.Error("text request read file data")
		return 0, ErrUnsupported
	})
	if err != nil {
		t.Fatal(err)
	}
	req := clipboardwire.Message{Opcode: clipboardwire.OpRequest, Ref: o.OfferID, RequestID: 1, Format: o.Format}
	if _, err := m.FormatSender(req, []byte("long")); err == nil {
		t.Fatal("accepted wrong length")
	}
	png := req
	png.Format = clipboardwire.FormatPNG
	if _, err := m.FormatSender(png, nil); err == nil {
		t.Fatal("served an unadvertised alternative")
	}
	sender, err := m.FormatSender(req, []byte("abc"))
	if err != nil || sender.Begin().Total != 3 {
		t.Fatal(err)
	}
	m.SetPolicy(clipboardwire.FilePolicy{})
	if _, err := sender.NextChunk(nil); err != context.Canceled {
		t.Fatal("text survived file revoke", err)
	}
	if _, err := m.FormatSender(req, []byte("abc")); err != clipboardwire.ErrFileStale {
		t.Fatal("served revoked text", err)
	}
}

func TestStreamCacheCancellationAndQuotas(t *testing.T) {
	m := fileTestManager(t)
	o := fileTestOffer()
	if err := m.InstallRemote(t.Context(), o, time.Minute, filePullFunc(zeroRange), nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := fileTestOpen(t, m, ctx)
	p := make([]byte, 1)
	if _, err := s.Read(p); err != nil {
		t.Fatal(err)
	}
	cancel()
	if n, err := s.ReadAt(p, 0); n != 0 || err != context.Canceled {
		t.Fatal("cached data after paste cancellation", n, err)
	}
	if _, err := s.Seek(0, io.SeekStart); err != context.Canceled {
		t.Fatal(err)
	}
	s.Close()
	for range cap(m.streams) {
		fileTestOpen(t, m, t.Context())
	}
	if _, err := m.Open(t.Context(), o.OfferID, 1); err != clipboardwire.ErrFileBusy {
		t.Fatal("unbounded open stream count", err)
	}
}

func TestFileFormatAlternatives(t *testing.T) {
	m := fileTestManager(t)
	o := fileTestOffer()
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewNRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	o.Format = clipboardwire.FormatUTF8 | clipboardwire.FormatPNG
	o.TextLen, o.PNGLen = 3, uint32(b.Len())
	var calls atomic.Uint32
	render := func(ctx context.Context, r clipboardwire.Message, n uint32) (Rendered, error) {
		if r.Ref != o.OfferID || r.Opcode != clipboardwire.OpRequest || r.Validate() != nil {
			return Rendered{}, ErrNoUpdate
		}
		if calls.Add(1) == 1 {
			return Rendered{Data: []byte("abc")}, nil
		}
		if r.Format == clipboardwire.FormatPNG && n == o.PNGLen {
			return rendered(b.Bytes()), nil
		}
		if r.Format == clipboardwire.FormatUTF8 && n == o.TextLen {
			return rendered([]byte("abc")), nil
		}
		return Rendered{}, ErrUnsupported
	}
	if err := m.InstallRemote(t.Context(), o, time.Minute, filePullFunc(zeroRange), render); err != nil {
		t.Fatal(err)
	}
	if _, err := m.RenderFormat(t.Context(), o.OfferID, o.Format); err == nil || calls.Load() != 0 {
		t.Fatal("ambiguous or eager fetch")
	}
	if _, err := m.RenderFormat(t.Context(), o.OfferID, clipboardwire.FormatUTF8); err == nil {
		t.Fatal("invalid digest cached")
	}
	for range 2 {
		for f, want := range map[clipboardwire.Format][]byte{clipboardwire.FormatUTF8: []byte("abc"), clipboardwire.FormatPNG: b.Bytes()} {
			v, err := m.RenderFormat(t.Context(), o.OfferID, f)
			if err != nil || !bytes.Equal(v.Data, want) {
				t.Fatal(f, err)
			}
			clear(v.Data)
		}
	}
	if calls.Load() != 3 {
		t.Fatal("unexpected render count", calls.Load())
	}
	m.Revoke()
	if _, err := m.RenderFormat(t.Context(), o.OfferID, clipboardwire.FormatUTF8); err == nil {
		t.Fatal("retained alternative after revoke")
	}
}
