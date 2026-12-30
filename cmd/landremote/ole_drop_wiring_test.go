//go:build windows

package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"landremote/internal/clipboardwire"
	"landremote/internal/dropwire"
	"landremote/internal/transfer"
	"landremote/internal/windrop"
	"landremote/internal/wintransfer"
)

// Stand in for the native STA only. Exercise the real transaction and the
// same range interface a virtual IDataObject uses, even in a no-cgo build.
type oleTestDriver struct {
	prepare   func(windrop.PrepareRequest) error
	begin     func(context.Context, windrop.PrepareRequest) (windrop.Result, error)
	request   atomic.Pointer[windrop.PrepareRequest]
	started   atomic.Uint32
	cancelled atomic.Uint64
}

func (d *oleTestDriver) Prepare(_ context.Context, r windrop.PrepareRequest) error {
	d.request.Store(&r)
	if d.prepare != nil {
		return d.prepare(r)
	}
	return nil
}

func (d *oleTestDriver) Begin(ctx context.Context, id uint64) (windrop.Result, error) {
	d.started.Add(1)
	r := d.request.Load()
	if r == nil || id != r.Operation {
		return windrop.Result{}, windrop.ErrOperation
	}
	if d.begin != nil {
		return d.begin(ctx, *r)
	}
	if !r.ContentOpen(dropwire.ContentOpen{TargetGrant: r.Prepare.TargetGrant, ExtractionGeneration: id}) {
		return windrop.Result{}, windrop.ErrDenied
	}
	result := windrop.Result{
		State: dropwire.StateCompleted, Route: dropwire.RouteVirtualOLE, Effect: dropwire.EffectCopy,
		EvidenceFlags: dropwire.EvidenceEnteredOLE | dropwire.EvidenceStreamIssued |
			dropwire.EvidenceDropAccepted | dropwire.EvidenceFullContentCoverage,
	}
	q := clipboardwire.FileContentPullReq{OfferID: r.Offer.OfferID}
	// Read in reverse file order to exercise independent publication.
	for i := len(r.Offer.Entries) - 1; i >= 0; i-- {
		size := r.Offer.Entries[i].Size
		q.FileIndex = uint32(i)
		for q.Offset = 0; q.Offset < size; q.Offset += int64(q.Length) {
			q.RequestID++
			q.Length = uint32(min(size-q.Offset, clipboardwire.MaxFileRangeBytes))
			data, err := r.Source.Pull(ctx, q)
			if err != nil {
				return windrop.Result{}, err
			}
			result.EvidenceFlags |= dropwire.EvidenceBytesProvided
			result.BytesProvided += uint64(len(data))
		}
		result.DeliveredFiles++
	}
	return result, nil
}

func (d *oleTestDriver) Cancel(id uint64, _ uint16) { d.cancelled.Store(id) }
func (*oleTestDriver) Close() error                 { return nil }
func oleTestGeometry() error                        { return nil }

func oleFixture(t *testing.T, sizes ...int64) (wintransfer.DirectoryGrant, clipboardwire.FileOffer, *wintransfer.FrameDropTarget) {
	t.Helper()
	g := wintransfer.DirectoryGrant{
		Epoch: 9, Operation: 3, PolicyRevision: 1,
		Prepare: dropwire.Prepare{SourceGrant: 1, TargetGrant: 2, SourceID: 4, GeometryRevision: 5, CaptureSerial: 6,
			TransferID: 7, AllowedRoutes: dropwire.RouteVirtualOLE, AllowedEffects: dropwire.EffectCopy},
	}
	o := clipboardwire.FileOffer{OfferID: clipboardwire.Ref{Origin: [16]byte{1}, UpdateID: 1, Generation: 1}}
	for i, size := range sizes {
		o.Entries = append(o.Entries, clipboardwire.FileDescriptorEntry{Name: string(rune('a'+i)) + ".txt", Size: size})
	}
	if err := g.Prepare.BindOffer(o); err != nil {
		t.Fatal(err)
	}
	target := &wintransfer.FrameDropTarget{Hit: 1, Root: 2, X: 101, Y: 220}
	target.Route, target.Window, target.ProcessID = wintransfer.DropTargetOLEWindow, 3, 4
	return g, o, target
}

func TestOLEDropVerifiedContent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g, offer, target := oleFixture(t, 6, 3)
		q := clipboardwire.FileContentPullReq{OfferID: offer.OfferID, RequestID: 1, Offset: 1, Length: 3}
		d := &oleTestDriver{prepare: func(r windrop.PrepareRequest) error {
			good := windrop.LocalTarget{Window: 3, Root: 2, Hit: 1, ProcessID: 4, ProcessHandle: 5, ProcessStart: 6,
				SessionID: 7, Integrity: 0x2000, GeometryRev: 5, PhysicalX: 101, PhysicalY: 220}
			changed := good
			changed.ProcessID++
			if !r.ApproveTarget(good) || r.ApproveTarget(changed) {
				t.Fatal("target identity check failed")
			}
			if _, err := r.Source.Pull(t.Context(), q); err == nil {
				t.Fatal("read before release")
			}
			if r.ContentOpen(dropwire.ContentOpen{TargetGrant: g.Prepare.TargetGrant, ExtractionGeneration: g.Operation}) {
				t.Fatal("accepted ContentOpen during preflight")
			}
			return nil
		}}
		tx, err := beginVirtualDrop(t.Context(), d, g, offer, target, func() bool { return true }, oleTestGeometry)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Abort()
		r := d.request.Load()
		if r.ContentOpen(dropwire.ContentOpen{TargetGrant: g.Prepare.TargetGrant, ExtractionGeneration: g.Operation}) {
			t.Fatal("duplicate ContentOpen")
		}
		f := transfer.OfferFile{FileID: 1, Name: "a.txt", Size: 6}
		wrong := f
		wrong.Name = "other.txt"
		if _, err := tx.Create(wrong); err == nil {
			t.Fatal("substituted file accepted")
		}
		first, err := tx.Create(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := first.Write([]byte("abcdef")); err != nil {
			t.Fatal(err)
		}
		read := make(chan []byte, 1)
		go func() {
			b, _ := r.Source.Pull(t.Context(), q)
			read <- b
		}()
		synctest.Wait()
		if len(read) != 0 {
			t.Fatal("unverified bytes exposed")
		}
		if name, err := first.Commit(6, sha256.Sum256([]byte("abcdef"))); err != nil || name != f.Name {
			t.Fatalf("first commit = %q, %v", name, err)
		}
		b := <-read
		if string(b) != "bcd" {
			t.Fatalf("range = %q", b)
		}
		b[0] = '!'
		q.RequestID++
		if again, err := r.Source.Pull(t.Context(), q); err != nil || string(again) != "bcd" {
			t.Fatalf("repeated range = %q, %v", again, err)
		}
		wrongRef := q
		wrongRef.OfferID.Generation++
		if _, err := r.Source.Pull(t.Context(), wrongRef); err == nil {
			t.Fatal("stale offer read")
		}
		second, err := tx.Create(transfer.OfferFile{FileID: 2, Name: "b.txt", Size: 3})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := second.Write([]byte("xyz")); err != nil {
			t.Fatal(err)
		}
		if _, err := second.Commit(3, sha256.Sum256([]byte("xyz"))); err != nil {
			t.Fatal(err)
		}
		if err := tx.Finish(); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Source.Pull(t.Context(), q); err == nil || r.Current() {
			t.Fatal("completed lease still active")
		}
	})
}

func TestOLEDropPreflightOnlyFallback(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		size                    int64
		prepare, begin          error
		wantFallback, wantBegin bool
	}{
		{"oversized", maxVirtualDropBytes + 1, nil, nil, true, false},
		{"unavailable", 1, windrop.ErrUnsupported, nil, true, false},
		{"busy", 1, windrop.ErrBusy, nil, true, false},
		{"unsafe", 1, windrop.ErrDenied, nil, false, false},
		{"lost agent", 1, nil, windrop.ErrUnsupported, false, true},
		{"preflight error after handoff", 1, nil, errOLEPreflightUnavailable, false, true},
		{"cancelled", 1, nil, context.Canceled, false, true},
		{"rejected", 1, nil, nil, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, o, target := oleFixture(t, tc.size)
			d := &oleTestDriver{
				prepare: func(windrop.PrepareRequest) error { return tc.prepare },
				begin: func(context.Context, windrop.PrepareRequest) (windrop.Result, error) {
					return windrop.Result{Route: dropwire.RouteVirtualOLE, State: dropwire.StateRejected, EvidenceFlags: dropwire.EvidenceEnteredOLE}, tc.begin
				},
			}
			tx, err := beginVirtualDrop(t.Context(), d, g, o, target, func() bool { return true }, oleTestGeometry)
			if tx != nil || err == nil || errors.Is(err, errOLEPreflightUnavailable) != tc.wantFallback || (d.started.Load() == 1) != tc.wantBegin {
				t.Fatalf("tx=%v, err=%v, Begin calls=%d", tx, err, d.started.Load())
			}
		})
	}
}

func TestOLEDropCancelDuringSourceCard(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g, o, target := oleFixture(t, 1)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		d := &oleTestDriver{begin: func(ctx context.Context, _ windrop.PrepareRequest) (windrop.Result, error) {
			<-ctx.Done()
			return windrop.Result{}, ctx.Err()
		}}
		done := make(chan error, 1)
		go func() {
			_, err := beginVirtualDrop(ctx, d, g, o, target, func() bool { return true }, oleTestGeometry)
			done <- err
		}()
		synctest.Wait()
		if d.started.Load() != 1 || len(done) != 0 {
			t.Fatal("receiver did not wait for the user's release")
		}
		cancel()
		if err := <-done; err == nil || errors.Is(err, errOLEPreflightUnavailable) || d.cancelled.Load() != g.Operation {
			t.Fatalf("cancellation error = %v, cancelled id = %d", err, d.cancelled.Load())
		}
	})
}

func TestOLEDropAcceptedWithoutExtraction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g, o, target := oleFixture(t, 3)
		result := make(chan struct{})
		d := &oleTestDriver{begin: func(ctx context.Context, r windrop.PrepareRequest) (windrop.Result, error) {
			open := dropwire.ContentOpen{TargetGrant: r.Prepare.TargetGrant, ExtractionGeneration: r.Operation}
			wrong := open
			wrong.ExtractionGeneration++
			if r.ContentOpen(wrong) || !r.ContentOpen(open) {
				return windrop.Result{}, windrop.ErrDenied
			}
			select {
			case <-result:
				return windrop.Result{
					Route: dropwire.RouteVirtualOLE, State: dropwire.StateAccepted, Effect: dropwire.EffectCopy,
					EvidenceFlags: dropwire.EvidenceEnteredOLE | dropwire.EvidenceDropAccepted,
				}, nil
			case <-ctx.Done():
				return windrop.Result{}, ctx.Err()
			}
		}}
		tx, err := beginVirtualDrop(t.Context(), d, g, o, target, func() bool { return true }, oleTestGeometry)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Abort()
		in, err := tx.Create(transfer.OfferFile{FileID: 1, Name: "a.txt", Size: 3})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := in.Write([]byte("abc")); err != nil {
			t.Fatal(err)
		}
		if _, err := in.Commit(3, sha256.Sum256([]byte("abc"))); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- tx.Finish() }()
		synctest.Wait()
		if len(done) != 0 {
			t.Fatal("reported success before the OLE outcome")
		}
		close(result)
		if err := <-done; !errors.Is(err, windrop.ErrOperation) {
			t.Fatalf("accepted without reading returned %v", err)
		}
	})
}

func TestOLEDropChecksumAndGrant(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		g, o, target := oleFixture(t, 3)
		var revoked atomic.Bool
		d := new(oleTestDriver)
		tx, err := beginVirtualDrop(t.Context(), d, g, o, target, func() bool { return !revoked.Load() }, oleTestGeometry)
		if err != nil {
			t.Fatal(err)
		}
		in, err := tx.Create(transfer.OfferFile{FileID: 1, Name: "a.txt", Size: 3})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := in.Write([]byte("abc")); err != nil {
			t.Fatal(err)
		}
		var sum [32]byte
		if revoke {
			sum = sha256.Sum256([]byte("abc"))
			revoked.Store(true)
		}
		if _, err := in.Commit(3, sum); err == nil || d.cancelled.Load() != g.Operation || d.request.Load().Current() {
			t.Fatalf("invalid commit with revoked=%t, err=%v", revoke, err)
		}
	}
}

func TestOLEDropEmptyFile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g, o, target := oleFixture(t, 0)
		tx, err := beginVirtualDrop(t.Context(), new(oleTestDriver), g, o, target, func() bool { return true }, oleTestGeometry)
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		in, err := tx.Create(transfer.OfferFile{FileID: 1, Name: "a.txt"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := in.Commit(0, sha256.Sum256(nil)); err != nil {
			t.Fatal(err)
		}
		if err := tx.Finish(); err != nil {
			t.Fatal(err)
		}
	})
}
