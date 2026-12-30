//go:build windows

package main

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/windows"
	"landremote/internal/clipboardwire"
	"landremote/internal/dropwire"
	"landremote/internal/transfer"
	"landremote/internal/windrop"
	"landremote/internal/wintransfer"
)

// The ordinary transfer sender pushes files in order. An IStream can seek,
// clone, and read the last file first. Bound the entire group before choosing
// OLE so that satisfying those reads never requires a second disk delivery.
const maxVirtualDropBytes = 64 << 20

var errOLEPreflightUnavailable = errors.New("OLE drop unavailable before handoff")

const (
	oleAwaitRelease uint32 = iota + 1
	oleContentOpen
)

func nativeOLEReady() bool {
	if !windrop.NativeAvailable {
		return false
	}
	// The driver must run as the ordinary interactive user. Impersonating
	// that user in a SYSTEM worker does not change its primary token.
	_, err := wintransfer.VerifyDropLogin(windows.CurrentProcess())
	return err == nil
}

type virtualDrop struct {
	ctx       context.Context
	cancel    context.CancelFunc
	current   func() bool
	driver    windrop.Driver
	operation uint64
	offer     clipboardwire.FileOffer
	phase     atomic.Uint32
	done      chan struct{}
	err       error // published by closing done

	// The receiver serializes Create, Publish, and Finish. Concurrent
	// streams wait for the SHA-verified publication of their own file.
	next     int
	writing  bool
	ready    []chan struct{}
	mu       sync.Mutex
	contents [][]byte
}

func beginVirtualDrop(ctx context.Context, driver windrop.Driver, g wintransfer.DirectoryGrant,
	offer clipboardwire.FileOffer, target *wintransfer.FrameDropTarget, current func() bool,
	beforeBegin func() error,
) (transfer.ReceiveTransaction, error) {
	p := g.Prepare
	if ctx.Err() != nil || current == nil || beforeBegin == nil || !current() || g.Epoch == 0 || g.Operation&1 == 0 || g.PolicyRevision == 0 ||
		p.AllowedRoutes&dropwire.RouteVirtualOLE == 0 || p.ValidateOffer(offer) != nil ||
		target == nil || target.Route != wintransfer.DropTargetOLEWindow ||
		target.Window == 0 || target.Root == 0 || target.Hit == 0 || target.ProcessID == 0 {
		return nil, windrop.ErrDenied
	}
	if driver == nil || p.TotalBytes > maxVirtualDropBytes {
		return nil, errOLEPreflightUnavailable
	}
	lease, cancel := context.WithTimeout(ctx, clipboardwire.MaxFileOfferTTL)
	deadline, _ := lease.Deadline()
	offer.Entries = slices.Clone(offer.Entries)
	d := &virtualDrop{
		ctx: lease, cancel: cancel, current: current, driver: driver, operation: g.Operation,
		offer: offer, done: make(chan struct{}), ready: make([]chan struct{}, len(offer.Entries)),
		contents: make([][]byte, len(offer.Entries)),
	}
	for i := range d.ready {
		d.ready[i] = make(chan struct{})
	}
	// Compare the driver's independent process pin with the host hit test.
	// Do not retain the host target (the caller releases it on return).
	window, root, hit, pid := target.Window, target.Root, target.Hit, target.ProcessID
	x, y := target.X, target.Y
	opened := make(chan struct{})
	req := windrop.PrepareRequest{
		Epoch: g.Epoch, Operation: g.Operation, Prepare: p, PhysicalX: x, PhysicalY: y,
		Offer: offer, Source: d, LeaseDeadline: deadline, Current: d.live,
		ApproveTarget: func(t windrop.LocalTarget) bool {
			return d.live() && t.Window == window && t.Root == root && t.Hit == hit && t.ProcessID == pid &&
				t.PhysicalX == x && t.PhysicalY == y && t.GeometryRev == p.GeometryRevision &&
				t.ProcessHandle != 0 && t.ProcessStart != 0 && t.SessionID != 0 && t.Integrity == 0x2000
		},
		ContentOpen: func(c dropwire.ContentOpen) bool {
			if c.TargetGrant != p.TargetGrant || c.ExtractionGeneration != g.Operation ||
				!d.live() || !d.phase.CompareAndSwap(oleAwaitRelease, oleContentOpen) {
				return false
			}
			close(opened)
			return true
		},
	}
	if err := driver.Prepare(lease, req); err != nil {
		cancel()
		if ctx.Err() != nil || !current() {
			return nil, windrop.ErrDenied
		}
		if errors.Is(err, windrop.ErrUnsupported) || errors.Is(err, windrop.ErrBusy) || errors.Is(err, windrop.ErrClosed) {
			return nil, errOLEPreflightUnavailable
		}
		return nil, err
	}
	// Preparing the drag STA can block longer than a display transition.
	// Sample on the disk worker, keeping the driver's Current callback fast.
	if !d.live() || beforeBegin() != nil || !d.live() {
		_ = d.Abort()
		return nil, windrop.ErrDenied
	}
	// From Begin onward no outcome permits another route. The driver's
	// source card and release checks run before the sender receives Accepted.
	go d.run(p.TotalBytes)
	select {
	case <-opened:
	case <-d.done:
	case <-lease.Done():
	}
	if err := d.Validate(); err != nil {
		_ = d.Abort()
		return nil, err
	}
	return d, nil
}

func (d *virtualDrop) live() bool {
	return d.ctx.Err() == nil && d.current()
}

func (d *virtualDrop) run(total uint64) {
	d.phase.Store(oleAwaitRelease)
	r, err := d.driver.Begin(d.ctx, d.operation)
	phase := d.phase.Swap(0)
	// Never let a driver's terminal error reopen the preflight branch.
	if errors.Is(err, errOLEPreflightUnavailable) {
		err = windrop.ErrOperation
	}
	if err == nil && (phase != oleContentOpen || r.Validate() != nil || r.Route != dropwire.RouteVirtualOLE ||
		r.State != dropwire.StateCompleted || r.Effect != dropwire.EffectCopy ||
		r.DeliveredFiles != uint32(len(d.ready)) || r.BytesProvided < total) {
		err = windrop.ErrOperation
	}
	d.err = err
	// Even if the application retains a stale COM object, release the group.
	d.mu.Lock()
	d.contents = nil
	d.mu.Unlock()
	close(d.done)
}

func (d *virtualDrop) Pull(ctx context.Context, r clipboardwire.FileContentPullReq) ([]byte, error) {
	if d.phase.Load() != oleContentOpen || !d.live() || r.ValidateFor(d.offer) != nil {
		return nil, windrop.ErrDenied
	}
	select {
	case <-d.ready[r.FileIndex]:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-d.ctx.Done():
		return nil, d.ctx.Err()
	case <-d.done:
		return nil, windrop.ErrDenied
	}
	d.mu.Lock()
	var b []byte
	if d.contents != nil {
		b = bytes.Clone(d.contents[r.FileIndex][r.Offset : r.Offset+int64(r.Length)])
	}
	d.mu.Unlock()
	if b == nil || ctx.Err() != nil || !d.live() || d.phase.Load() != oleContentOpen {
		return nil, windrop.ErrDenied
	}
	return b, nil
}

func (d *virtualDrop) Validate() error {
	if !d.live() {
		return windrop.ErrDenied
	}
	select {
	case <-d.done:
		// A target can cover zero-length streams before their Done frames.
		return d.err
	default:
		return nil
	}
}

func (d *virtualDrop) Create(f transfer.OfferFile) (*transfer.Incoming, error) {
	if err := d.Validate(); err != nil {
		return nil, err
	}
	if d.writing || d.next >= len(d.ready) || f.FileID != uint32(d.next+1) {
		return nil, windrop.ErrOperation
	}
	entry := d.offer.Entries[d.next]
	if f.Name != entry.Name || f.Size != entry.Size {
		return nil, windrop.ErrOperation
	}
	if f.Size > 0 {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.contents == nil {
			return nil, windrop.ErrOperation
		}
		d.contents[d.next] = make([]byte, 0, f.Size)
	}
	d.writing = true
	return transfer.NewIncoming(virtualDropPart{d}, f.Size), nil
}

type virtualDropPart struct{ *virtualDrop }

func (p virtualDropPart) Write(b []byte) (int, error) {
	if err := p.Validate(); err != nil {
		return 0, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.contents == nil {
		return 0, windrop.ErrOperation
	}
	p.contents[p.next] = append(p.contents[p.next], b...)
	return len(b), nil
}

// Incoming.Commit verifies the length and SHA-256 before calling Publish.
func (p virtualDropPart) Publish() (string, error) {
	if err := p.Validate(); err != nil {
		return "", err
	}
	i := p.next
	p.next++
	p.writing = false
	close(p.ready[i])
	return p.offer.Entries[i].Name, nil
}

func (d *virtualDrop) Finish() error {
	defer d.cancel()
	if d.next != len(d.ready) || !d.live() {
		return windrop.ErrOperation
	}
	select {
	case <-d.done:
		return d.Validate()
	case <-d.ctx.Done():
		return d.ctx.Err()
	}
}

func (d *virtualDrop) Abort() error {
	d.cancel()
	d.driver.Cancel(d.operation, dropwire.ReasonCancelledByUser)
	return nil
}
