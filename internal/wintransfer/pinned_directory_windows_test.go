//go:build windows

package wintransfer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"landremote/internal/clipboardwire"
	"landremote/internal/dropwire"
	"landremote/internal/transfer"
)

type pinnedFixture struct {
	grant                 DirectoryGrant
	metadata              clipboardwire.FileOffer
	offer                 transfer.Offer
	store                 *TicketStore
	target                *FrameDropTarget
	commit                dropwire.Commit
	dir                   string
	revoked, loginChanged atomic.Bool
}

// The tests bypass only interactive hit testing. Every open, identity check,
// write, rename, abort and handle release uses the real Windows implementation.
func newPinnedFixture(t *testing.T) *pinnedFixture {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "destination")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	u, err := NewUserContext()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { u.Close() })
	h, id, _ := freshFrame(t)
	if err := h.RecordSent(id, true); err != nil {
		t.Fatal(err)
	}
	f := &pinnedFixture{dir: dir}
	f.metadata = clipboardwire.FileOffer{
		OfferID: clipboardwire.Ref{Origin: [16]byte{1}, UpdateID: 3, Generation: 4},
		Entries: []clipboardwire.FileDescriptorEntry{{Name: "报告.txt", Size: 3}, {Name: "empty", Size: 0}},
	}
	p := dropwire.Prepare{
		SourceGrant: 3, TargetGrant: 7, SourceID: id.SourceID, GeometryRevision: id.GeometryRevision,
		CaptureSerial: id.CaptureSerial, TransferID: 5, X: 20, Y: 0, AllowedRoutes: dropwire.RouteDirectory, AllowedEffects: dropwire.EffectCopy,
	}
	if err := p.BindOffer(f.metadata); err != nil {
		t.Fatal(err)
	}
	f.offer, err = TicketOffer(p, f.metadata)
	if err != nil {
		t.Fatal(err)
	}
	f.grant = DirectoryGrant{Epoch: id.SessionEpoch, Operation: 1, PolicyRevision: 4, Prepare: p}
	f.commit = dropwire.Commit{SourceGrant: p.SourceGrant, TargetGrant: p.TargetGrant, TransferID: p.TransferID, Route: dropwire.RouteDirectory, Effect: dropwire.EffectCopy}
	b := &frameBinding{user: u, history: h, id: id, encoded: dropPoint{p.X, p.Y}}
	if err := WithUserImpersonation(u, func() error {
		var e error
		b.pin, e = pinDirectory(u, dir, func() error {
			if f.loginChanged.Load() {
				return ErrDropSessionMismatch
			}
			return nil
		})
		return e
	}); err != nil {
		t.Fatal(err)
	}
	b.recheck = func() error { return b.pin.checkClaim() }
	f.target = &FrameDropTarget{binding: b}
	f.target.Route = DropTargetDirectory
	f.target.Dir = dir
	b.observed = *f.target
	f.store = NewTicketStore(u, id.SessionEpoch, func(g DirectoryGrant) bool { return !f.revoked.Load() && g == f.grant })
	if err := f.store.ObservePrepare(f.grant); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := errors.Join(f.store.Close(), f.target.Close()); err != nil {
			t.Fatal(err)
		}
	})
	return f
}

func (f *pinnedFixture) reserve(t *testing.T) *DiskRouteTicket {
	t.Helper()
	ticket, err := f.store.Reserve(f.target, f.grant, f.metadata, f.commit)
	if err != nil {
		t.Fatal(err)
	}
	if ticket.DiskRoute().Validate() != nil || ticket.Status().State != TicketReserved || f.target.Revalidate() == nil {
		t.Fatal("ownership not transferred")
	}
	if err := f.target.Close(); err != nil {
		t.Fatal(err)
	}
	return ticket
}

func TestPinnedDirectoryExactGroup(t *testing.T) {
	f := newPinnedFixture(t)
	explicit := transfer.Offer{TransferID: f.offer.TransferID, TargetKind: transfer.Explicit, DestDir: f.dir}
	if _, err := f.store.Resolve(explicit); !errors.Is(err, ErrDropTicket) {
		t.Fatal("ID already reserved by Prepare", err)
	}
	explicit.TransferID += 2
	if _, err := f.store.Resolve(explicit); err != nil {
		t.Fatal("parallel send blocked", err)
	}
	changed := f.commit
	changed.Route = dropwire.RouteVirtualOLE
	if _, err := f.store.Reserve(f.target, f.grant, f.metadata, changed); err == nil {
		t.Fatal("cross-route commit accepted")
	}
	altered := f.metadata
	altered.Entries = slices.Clone(f.metadata.Entries)
	altered.Entries[0].LastWriteTime++
	if _, err := f.store.Reserve(f.target, f.grant, altered, f.commit); err == nil {
		t.Fatal("metadata digest not bound")
	}
	ticket := f.reserve(t)
	if err := os.Rename(f.dir, f.dir+"-swapped"); err == nil {
		t.Fatal("unpinned after Prepare")
	}
	for _, kind := range []transfer.TargetKind{transfer.Explicit, transfer.Clipboard, transfer.Drop, transfer.Downloads} {
		if _, err := f.store.Resolve(transfer.Offer{TransferID: f.offer.TransferID, TargetKind: kind, DestDir: f.dir}); !errors.Is(err, ErrDropTicket) {
			t.Fatal("reserved ID reused", kind, err)
		}
	}
	for _, mutate := range []func(*transfer.Offer){
		func(o *transfer.Offer) { o.Files[0].Name = "报告.TXT" }, func(o *transfer.Offer) { o.Files[1].Size++ },
		func(o *transfer.Offer) { o.Files = o.Files[:1] }, func(o *transfer.Offer) { o.TransferID += 2 },
	} {
		o := f.offer
		o.Files = slices.Clone(f.offer.Files)
		mutate(&o)
		if _, err := f.store.BeginReceive(o); err == nil {
			t.Fatal("different group claimed ticket")
		}
	}
	var winners atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if _, err := f.store.BeginReceive(f.offer); err == nil {
				winners.Add(1)
			}
		})
	}
	wg.Wait()
	if winners.Load() != 1 || ticket.Status().State != TicketClaimed {
		t.Fatal("not exclusive", winners.Load())
	}
	if err := ticket.Abort(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.BeginReceive(f.offer); err == nil {
		t.Fatal("replay after abort")
	}
	if err := f.store.ObservePrepare(f.grant); err == nil {
		t.Fatal("replayed Prepare")
	}
	if err := os.Rename(f.dir, f.dir+"-released"); err != nil {
		t.Fatal("pins leaked", err)
	}
}

func TestPinnedDirectoryRevocation(t *testing.T) {
	for _, mode := range []string{"expired", "timed out", "login", "geometry", "directory", "before create", "before rename", "before write", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			f := newPinnedFixture(t)
			ticket := f.reserve(t)
			switch mode {
			case "expired":
				ticket.mu.Lock()
				ticket.status.ClaimDeadline = time.Now().Add(-time.Second)
				ticket.mu.Unlock()
			case "timed out":
				ticket.expire()
			case "login":
				f.loginChanged.Store(true)
			case "geometry":
				ticket.history.Invalidate(1, 1)
			case "directory":
				ticket.pin.ids[0].file[0] ^= 1
			}
			tx, err := f.store.BeginReceive(f.offer)
			switch mode {
			case "before create", "before write", "before rename", "cancelled":
				if err != nil {
					t.Fatal(err)
				}
				if mode == "before create" {
					f.revoked.Store(true)
				}
				file, e := tx.Create(f.offer.Files[0])
				if mode == "before create" {
					if e == nil {
						t.Fatal("created after revocation")
					}
				} else {
					if e != nil {
						t.Fatal(e)
					}
					data := []byte("123")
					if mode == "before write" {
						f.loginChanged.Store(true)
					}
					_, e = file.Write(data)
					if mode == "before write" {
						if e == nil {
							t.Fatal("write after login change")
						}
					} else {
						if e != nil {
							t.Fatal(e)
						}
						if mode == "cancelled" {
							ticket.Abort()
						} else {
							f.revoked.Store(true)
						}
						if _, e = file.Commit(3, sha256.Sum256(data)); e == nil {
							t.Fatal("published after revocation")
						}
					}
				}
				if err := tx.Abort(); err != nil {
					t.Fatal(err)
				}
			default:
				if err == nil {
					t.Fatal("claimed stale ticket")
				}
			}
			if s := ticket.Status(); s.State != TicketAborted || s.PublishedFiles != 0 {
				t.Fatal(s)
			}
			if entries, err := os.ReadDir(f.dir); err != nil || len(entries) != 0 {
				t.Fatal(entries, err)
			}
			if err := os.Rename(f.dir, f.dir+"-released"); err != nil {
				t.Fatal("pins leaked", err)
			}
		})
	}
}

func TestPinnedDirectoryTransfer(t *testing.T) {
	for _, mode := range []string{"complete", "after first", "ack failed", "accepted failed", "completed failed"} {
		t.Run(mode, func(t *testing.T) {
			f := newPinnedFixture(t)
			ticket := f.reserve(t)
			if err := os.WriteFile(filepath.Join(f.dir, "报告.txt"), []byte("old"), 0600); err != nil {
				t.Fatal(err)
			}
			var receiver *transfer.Receiver
			sender := transfer.NewSender(terminalTransport(func(b []byte) error { return receiver.Handle(b) }))
			receiver = transfer.NewReceiver(terminalTransport(func(b []byte) error {
				kind, _, _ := transfer.Inspect(b)
				switch kind {
				case transfer.Accepted:
					if ticket.Status().State != TicketClaimed {
						t.Fatal("accepted before claim")
					}
					if mode == "accepted failed" {
						return io.ErrClosedPipe
					}
				case transfer.Ack:
					if mode == "ack failed" {
						return io.ErrClosedPipe
					}
					if mode == "after first" {
						f.revoked.Store(true)
					}
				case transfer.Completed:
					if mode == "completed failed" {
						return io.ErrClosedPipe
					}
				}
				return sender.Handle(b)
			}), f.store, func(transfer.Offer) error { return nil })
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			err := sender.Send(ctx, f.offer, func(_ context.Context, file transfer.OfferFile) (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader([]byte("new")[:file.Size])), nil
			})
			if (err == nil) != (mode == "complete") {
				t.Fatal(err)
			}
			if err := receiver.TerminalDisconnect(); err != nil {
				t.Fatal(err)
			}
			want, published := TicketAborted, 1
			switch mode {
			case "complete", "completed failed":
				want, published = TicketCompleted, 2
			case "accepted failed":
				published = 0
			}
			if s := ticket.Status(); s.State != want || int(s.PublishedFiles) != published || s.PublishStarted != (published > 0) || len(receiver.SavedFiles()) != published {
				t.Fatal(s, receiver.SavedFiles())
			}
			wantStates := []uint8{dropwire.StateFailed, dropwire.StatePartial, dropwire.StateCompleted}
			if r, ok := ticket.Result(); !ok || r.Validate() != nil || int(r.DeliveredFiles) != published || r.State != wantStates[published] {
				t.Fatal("incorrect disk outcome", r)
			}
			if entries, err := os.ReadDir(f.dir); err != nil || len(entries) != published+1 {
				t.Fatal(entries, err)
			}
			if data, err := os.ReadFile(filepath.Join(f.dir, "报告.txt")); err != nil || string(data) != "old" {
				t.Fatal("overwrote existing file")
			}
			if published > 0 {
				if data, err := os.ReadFile(filepath.Join(f.dir, "报告 (1).txt")); err != nil || string(data) != "new" {
					t.Fatal("lost published file", string(data), err)
				}
			}
			if _, err := f.store.BeginReceive(f.offer); err == nil {
				t.Fatal("terminal replay")
			}
			if err := os.Rename(f.dir, f.dir+"-released"); err != nil {
				t.Fatal("pins leaked", err)
			}
		})
	}
}
