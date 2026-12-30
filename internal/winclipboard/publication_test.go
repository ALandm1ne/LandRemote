package winclipboard

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"landremote/internal/clipboardwire"
)

func TestPublicationRollbackUncached(t *testing.T) {
	host, viewer := fileTestManager(t), fileTestManager(t)
	o := fileTestOffer()
	_, err := host.OfferLocal(t.Context(), o, time.Minute, func(_ context.Context, _ clipboardwire.FileContentPullReq, p []byte) (int, error) {
		p[0] = 77
		return len(p), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = viewer.StageRemote(t.Context(), o, time.Minute, fileLoopback(host), nil); err != nil {
		t.Fatal(err)
	}
	w, d := fakeWatcher(func(context.Context, clipboardwire.Message, uint32) (Rendered, error) {
		return rendered([]byte("abc")), nil
	})
	defer w.Close()
	w.opts.LazyFiles = true
	w.installFiles = func(m *DelayedFileOfferManager, id clipboardwire.Ref, seq uint32, epoch, revision uint64) (InstallResult, error) {
		if w.mu.TryLock() {
			w.mu.Unlock()
		} else {
			t.Fatal("watcher lock held on STA")
		}
		d.seq++
		return InstallResult{PublishEpoch: epoch, Sequence: d.seq, OwnerCurrent: true, Outcome: InstallPublished}, nil
	}
	if err = w.InstallRemoteFiles(viewer, o.OfferID, d.seq); err != nil {
		t.Fatal(err)
	}
	if err = viewer.CommitRemote(o.OfferID); err != nil {
		t.Fatal(err)
	}
	s := fileTestOpen(t, viewer, t.Context())
	next := remoteOffer()
	next.UpdateID++
	w.runSTA = func(func(func() bool)) error { return ErrUnsupported }
	if r, e := w.InstallRemoteOfferResult(next); e != ErrUnsupported || r.Outcome != InstallUnchanged {
		t.Fatal(r, e)
	}
	if r, e := w.InstallRemoteOfferResult(remoteOffer()); e != nil || r.Outcome != InstallSuppressed {
		t.Fatal(r, e)
	}
	var b [1]byte
	if n, e := s.Read(b[:]); n != 1 || e != nil || b[0] != 77 {
		t.Fatal("uncached source lost on rollback", n, e, b)
	}
	host.Revoke()
	if _, e := s.Seek(clipboardwire.MaxFileRangeBytes, io.SeekStart); e != nil {
		t.Fatal(e)
	}
	if _, e := s.Read(b[:]); !errors.Is(e, clipboardwire.ErrFileStale) {
		t.Fatal("revoked source revived", e)
	}
	w.runSTA = nil
	if r, e := w.InstallRemoteOfferResult(next); e != nil || r.Outcome != InstallPublished || r.PublishEpoch <= 1 {
		t.Fatal(r, e)
	}
	if _, _, ok := w.RenderBinding(next.Ref); !ok {
		t.Fatal("missing render binding")
	}
}

type immediateRender struct {
	*delayedFake
	activated func()
}

func (d immediateRender) install(m clipboardwire.Message, seq uint32, allowed func() bool, activate func()) (uint32, error) {
	return d.delayedFake.install(m, seq, allowed, func() { activate(); d.activated() })
}

func TestPublicationStagedRender(t *testing.T) {
	w, d := fakeWatcher(func(context.Context, clipboardwire.Message, uint32) (Rendered, error) {
		return rendered([]byte("abc")), nil
	})
	defer w.Close()
	m := remoteOffer()
	var epoch uint64
	w.ops = immediateRender{d, func() {
		offer, staged, ok := w.RenderBinding(m.Ref)
		epoch = staged
		if !ok || offer.Ref != m.Ref || epoch == 0 {
			t.Fatal("not visible during activation")
		}
		if _, v, e := w.resolve(m.Format, false); e != nil || string(v.Data) != "abc" {
			t.Fatal("render during activation", e)
		}
	}}
	if r, e := w.InstallRemoteOfferResult(m); e != nil || r.PublishEpoch != epoch {
		t.Fatal(r, e)
	}
}

func TestPublicationLateInstallAfterSuspend(t *testing.T) {
	w, d := fakeWatcher(func(context.Context, clipboardwire.Message, uint32) (Rendered, error) { return Rendered{}, ErrPaused })
	defer w.Close()
	entered, resume := make(chan struct{}), make(chan struct{})
	w.ops = immediateRender{d, func() { close(entered); <-resume }}
	done := make(chan InstallResult, 1)
	go func() { r, _ := w.InstallRemoteOfferResult(remoteOffer()); done <- r }()
	<-entered
	w.SetPaused(true)
	w.SetPaused(false)
	close(resume)
	if r := <-done; r.Outcome == InstallPublished {
		t.Fatal("stale native commit", r)
	}
	if _, _, ok := w.RenderBinding(remoteOffer().Ref); ok {
		t.Fatal("late activation")
	}
}

func TestPublicationStagedRevokeReplay(t *testing.T) {
	caps := clipboardwire.FileCapabilities{Version: 2, LazyFiles: true, FileRevoke: true}
	m := NewDelayedFileOfferManager(caps, caps)
	if !m.SetPolicy(fileTestGrant()).FileRevoke {
		t.Fatal("revoke not negotiated")
	}
	defer m.Revoke()
	o := fileTestOffer()
	stage := func() error { return m.StageRemote(t.Context(), o, time.Minute, filePullFunc(zeroRange), nil) }
	if err := stage(); err != nil {
		t.Fatal(err)
	}
	revoke := clipboardwire.FileRevoke{OfferID: o.OfferID, Reason: clipboardwire.RevokePolicy}
	if err := m.ApplyFileRevoke(revoke); err != nil {
		t.Fatal(err)
	}
	if m.CommitRemote(o.OfferID) == nil || stage() != clipboardwire.ErrFileStale {
		t.Fatal("revocation replayed")
	}
	o.OfferID.UpdateID++
	if err := stage(); err != nil {
		t.Fatal(err)
	}
	if err := m.ApplyFileRevoke(revoke); err != nil {
		t.Fatal(err)
	}
	if err := m.CommitRemote(o.OfferID); err != nil {
		t.Fatal("stale revoke retired new grant", err)
	}
	if err := fileTestManager(t).ApplyFileRevoke(revoke); err != ErrUnsupported {
		t.Fatal("legacy endpoint accepted revoke", err)
	}
}
