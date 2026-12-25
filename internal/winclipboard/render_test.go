package winclipboard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"image"
	"image/png"
	"strings"
	"testing"
	"time"

	"landremote/internal/clipboardwire"
)

type delayedFake struct {
	memoryClip
	listening, owned   bool
	installs, discards int
}

func (d *delayedFake) listen(on bool) error { d.listening = on; return nil }
func (d *delayedFake) install(m clipboardwire.Message, seq uint32, allowed func() bool, activate func()) (uint32, error) {
	if d.before != nil {
		d.before()
	}
	if !allowed() {
		return 0, ErrPaused
	}
	if seq != d.seq {
		return 0, ErrNoUpdate
	}
	d.owned = true
	d.installs++
	d.seq++
	activate()
	return d.seq, nil
}
func (d *delayedFake) discard() error {
	if d.owned {
		d.owned = false
		d.discards++
		d.seq++
	}
	return nil
}

func remoteOffer() clipboardwire.Message {
	return clipboardwire.Message{Ref: clipboardwire.Ref{Origin: [16]byte{8}, UpdateID: 11, Generation: 1}, Opcode: clipboardwire.OpOffer, Format: clipboardwire.FormatUTF8, TextLen: 3}
}
func fakeWatcher(render RenderHandler) (*Watcher, *delayedFake) {
	d := &delayedFake{memoryClip: memoryClip{seq: 8}}
	w := &Watcher{ops: d, opts: Options{Origin: "local", Generation: 1, Allowed: func() bool { return true }, Render: render}}
	w.ResetBaseline()
	return w, d
}
func rendered(data []byte) Rendered { return Rendered{data, sha256.Sum256(data)} }

func TestResolveAndCache(t *testing.T) {
	offer := remoteOffer()
	var calls int
	w, d := fakeWatcher(func(ctx context.Context, r clipboardwire.Message, n uint32) (Rendered, error) {
		calls++
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > 3*time.Second || r.Ref != offer.Ref || r.Opcode != clipboardwire.OpRequest || r.Validate() != nil || n != 3 {
			t.Error("request or deadline")
		}
		return rendered([]byte("abc")), nil
	})
	defer w.Close()
	for range 2 {
		if err := w.InstallRemoteOffer(offer); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 0 || d.installs != 1 || !w.echo.Suppress(clipboardwire.Item{}, d.seq) {
		t.Fatal("eager request or replay")
	}
	if _, _, err := w.resolve(offer.Format, true); err == nil || calls != 0 {
		t.Fatal("shutdown fetched data")
	}
	for _, cached := range []bool{false, true, false} {
		ref, v, err := w.resolve(offer.Format, cached)
		if err != nil || ref != offer.Ref || string(v.Data) != "abc" || calls != 1 {
			t.Fatal(err, calls)
		}
	}
	w.destroyOffer()
	if _, _, err := w.resolve(offer.Format, true); err == nil {
		t.Fatal("lost ownership")
	}
}

func TestRenderInvalidAndCancel(t *testing.T) {
	for _, v := range []Rendered{rendered([]byte("a\x00b")), rendered([]byte("abcx")), {Data: []byte("abc")}} {
		w, _ := fakeWatcher(func(context.Context, clipboardwire.Message, uint32) (Rendered, error) { return v, nil })
		if err := w.InstallRemoteOffer(remoteOffer()); err != nil {
			t.Fatal(err)
		}
		if _, _, err := w.resolve(clipboardwire.FormatUTF8, false); err == nil {
			t.Fatal("invalid response cached")
		}
		w.Close()
	}
	for _, why := range []string{"suspend", "close", "destroy"} {
		t.Run(why, func(t *testing.T) {
			started, cancelled, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			w, d := fakeWatcher(func(ctx context.Context, _ clipboardwire.Message, _ uint32) (Rendered, error) {
				close(started)
				<-ctx.Done()
				close(cancelled)
				return Rendered{}, ctx.Err()
			})
			defer w.Close()
			if err := w.InstallRemoteOffer(remoteOffer()); err != nil {
				t.Fatal(err)
			}
			go func() { _, _, err := w.resolve(clipboardwire.FormatUTF8, false); done <- err }()
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("render stalled")
			}
			switch why {
			case "suspend":
				w.SetSuspended(true)
				if d.listening || d.discards != 1 {
					t.Fatal("retained offer/listener")
				}
			case "close":
				w.Close()
			case "destroy":
				w.destroyOffer()
			}
			select {
			case <-cancelled:
			case <-time.After(time.Second):
				t.Fatal("handler still running")
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("published after cancellation")
				}
			case <-time.After(time.Second):
				t.Fatal("owner blocked")
			}
		})
	}
}

func TestOfferSnapshotAndResume(t *testing.T) {
	w, d := fakeWatcher(nil)
	defer w.Close()
	var offers []clipboardwire.Message
	w.opts.OnOffer = func(m clipboardwire.Message) { offers = append(offers, m) }
	d.seq++
	d.text = "first"
	w.notify()
	if len(offers) != 1 || offers[0].TextLen != 5 {
		t.Fatal(offers)
	}
	req := clipboardwire.Message{Ref: offers[0].Ref, Opcode: clipboardwire.OpRequest, Format: clipboardwire.FormatUTF8, RequestID: 1}
	d.text = "modified"
	s, err := w.SnapshotSender(req)
	if err != nil || s.Begin().SHA256 != sha256.Sum256([]byte("first")) {
		t.Fatal("mutable snapshot", err)
	}
	d.seq++
	w.notify()
	if _, err = w.SnapshotSender(req); !errors.Is(err, ErrNoUpdate) {
		t.Fatal("stale snapshot")
	}
	if _, err := s.NextChunk(nil); !errors.Is(err, context.Canceled) {
		t.Fatal("continued a revoked copy", err)
	}
	w.SetSuspended(true)
	if d.listening || w.snapshot != nil {
		t.Fatal("suspended snapshot")
	}
	d.seq++
	w.SetSuspended(false)
	w.notify()
	if !d.listening || len(offers) != 2 {
		t.Fatal("retroactive offer")
	}
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewNRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	data := b.Bytes()
	snap, err := w.freeze(Content{hasText: true, Item: clipboardwire.Item{Kind: clipboardwire.KindImagePNG, ImagePNG: data, Text: "abc", UpdateID: 12}}, d.seq)
	if err != nil || snap.offer.Format != clipboardwire.FormatUTF8|clipboardwire.FormatPNG {
		t.Fatal(err)
	}
	data[0] ^= 1
	if snap.png[0] == data[0] {
		t.Fatal("alias to local image")
	}
}

func TestSequenceAndPermissionRaces(t *testing.T) {
	w, d := fakeWatcher(func(context.Context, clipboardwire.Message, uint32) (Rendered, error) { return Rendered{}, nil })
	defer w.Close()
	frames, err := clipboardwire.EncodeItem(clipboardwire.Item{Origin: "remote", UpdateID: 1, Kind: clipboardwire.KindText, Text: strings.Repeat("a", 15000)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Push(frames[0]); err != nil {
		t.Fatal(err)
	}
	d.seq++
	if _, err := w.Push(frames[1]); !errors.Is(err, ErrNoUpdate) || d.writes != 0 {
		t.Fatal("overwrote recopy", err)
	}
	d.before = func() { d.seq++ }
	if !errors.Is(w.InstallRemoteOffer(remoteOffer()), ErrNoUpdate) || d.installs != 0 {
		t.Fatal("install lost race")
	}
	d.before = nil
	w.opts.AllowedKind = func(k clipboardwire.Kind) bool { return k == clipboardwire.KindFileList }
	if !errors.Is(w.InstallRemoteOffer(remoteOffer()), ErrPaused) {
		t.Fatal("text leaked into file-only session")
	}
	if _, err := w.Push(frames[0]); !errors.Is(err, ErrPaused) {
		t.Fatal(err)
	}
	w.opts.AllowedKind = nil
	if err := w.InstallRemoteOffer(remoteOffer()); err != nil {
		t.Fatal(err)
	}
	d.owned = false
	d.seq++
	w.SetSuspended(true)
	if d.discards != 0 {
		t.Fatal("discarded newer local content")
	}
}
