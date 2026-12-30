// Package windrop implements the explicit, copy-only virtual-file drag source
// in an authenticated, interactive user agent. It never injects input, calls a
// foreign IDropTarget directly, or puts the offered files on the clipboard.
package windrop

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"sync"
	"time"

	"landremote/internal/clipboardwire"
	"landremote/internal/dropwire"
	diag "landremote/internal/interactiondiag"
	"landremote/internal/winclipboard"
	"landremote/internal/wintransfer"
)

var (
	ErrUnsupported = errors.New("OLE drag agent unavailable")
	ErrDenied      = errors.New("drag authorization or target invalid")
	ErrBusy        = errors.New("drag operation already active")
	ErrOperation   = errors.New("invalid or retired drag operation")
	ErrClosed      = errors.New("drag agent closed")
)

type Result = dropwire.Result
type CancelReason = uint16

type Driver interface {
	Prepare(context.Context, PrepareRequest) error
	Begin(context.Context, uint64) (Result, error)
	Cancel(uint64, CancelReason)
	Close() error
}

// LocalTarget is private to the agent. ProcessHandle is borrowed for the
// duration of ApproveTarget. Never serialize it or use it after the call.
type LocalTarget struct {
	Window, Root, Hit    uintptr
	ProcessID            uint32
	ProcessStart         uint64
	ProcessHandle        uintptr
	SessionID, Integrity uint32
	GeometryRev          uint64
	PhysicalX, PhysicalY int32
}

// PrepareRequest binds the original validated frame and grant to one
// immutable offer. The host supplies the verified physical point. The agent
// independently resolves it and pins the target process. LeaseDeadline is the
// original source deadline, not a fresh 30 minutes starting at Begin.
//
// Current is required to check the agent trust, policy, login, operation,
// grant and geometry revisions. ApproveTarget checks the local compatibility
// allowlist. ContentOpen must enqueue on the ordered writer before any Pull.
// Callbacks must be concurrency safe and nonblocking.
type PrepareRequest struct {
	Epoch, Operation     uint64
	Prepare              dropwire.Prepare
	PhysicalX, PhysicalY int32
	Offer                clipboardwire.FileOffer
	Source               winclipboard.FileStreamSource
	LeaseDeadline        time.Time
	Current              func() bool
	ApproveTarget        func(LocalTarget) bool
	ContentOpen          func(dropwire.ContentOpen) bool
	Progress             func(Result)
}

// Resolve chooses the one delivery branch before Ready. Directory hits win.
// Downloads requires an explicit grant, a safe preflight and an allowed disk
// route. Never call this to compensate for a Begin outcome, even NONE.
func Resolve(user *wintransfer.UserContext, history *wintransfer.FrameHistory, epoch uint64, p dropwire.Prepare, agentReady, allowDownloads bool) (*wintransfer.FrameDropTarget, error) {
	if user == nil || history == nil || epoch == 0 || p.Validate() != nil {
		return nil, ErrDenied
	}
	directory := p.AllowedRoutes&dropwire.RouteDirectory != 0
	virtual := p.AllowedRoutes&dropwire.RouteVirtualOLE != 0 && agentReady && NativeAvailable
	resolved, err := user.ResolveFrameDrop(history, p.Identity(epoch), p.X, p.Y, virtual, directory && allowDownloads)
	if err != nil {
		return nil, err
	}
	switch resolved.Route {
	case wintransfer.DropTargetDirectory:
		if directory {
			return resolved, nil
		}
	case wintransfer.DropTargetFallbackDownloads:
		if directory && allowDownloads {
			return resolved, nil
		}
	case wintransfer.DropTargetOLEWindow:
		if virtual {
			return resolved, nil
		}
	}
	_ = resolved.Close()
	return nil, wintransfer.ErrNoDropRoute
}

type target interface {
	identity() LocalTarget
	valid() bool
	drag(*operation)
	close()
}

type driver struct {
	mu             sync.Mutex
	epoch, highest uint64
	active         *operation
	closed         bool
	bind           func(PrepareRequest) (target, error)
}

// NewDriver is scoped to one authenticated session epoch. It performs no
// work until Prepare and never launches or authenticates its own process.
func NewDriver() Driver { return &driver{bind: platformBind} }

func (d *driver) Prepare(ctx context.Context, r PrepareRequest) error {
	if d.bind == nil {
		return ErrUnsupported
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.Epoch == 0 || r.Operation&1 == 0 || r.Prepare.AllowedRoutes&dropwire.RouteVirtualOLE == 0 ||
		r.Offer.Format != 0 || r.Source == nil || r.Current == nil || r.ApproveTarget == nil || r.ContentOpen == nil ||
		r.Prepare.Validate() != nil || r.Prepare.ValidateOffer(r.Offer) != nil {
		return ErrOperation
	}
	if left := time.Until(r.LeaseDeadline); left <= 0 || left > clipboardwire.MaxFileOfferTTL || !r.Current() {
		return ErrDenied
	}
	r.Offer.Entries = slices.Clone(r.Offer.Entries)
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return ErrClosed
	}
	if d.epoch != 0 && d.epoch != r.Epoch || r.Operation <= d.highest {
		d.mu.Unlock()
		return ErrOperation
	}
	if d.active != nil {
		d.mu.Unlock()
		return ErrBusy
	}
	o := newOperation(r, time.Now())
	d.epoch, d.highest, d.active = r.Epoch, r.Operation, o
	d.mu.Unlock()

	o.record(diag.DropPrepare)
	go o.watch()
	go d.run(o)
	select {
	case <-o.ready:
		if ctx.Err() != nil {
			o.stop(dropwire.ReasonCancelledByUser, ctx.Err())
			return ctx.Err()
		}
		if o.ctx.Err() != nil {
			<-o.done
			return o.err
		}
		return nil
	case <-o.done:
		return o.err
	case <-ctx.Done():
		o.stop(dropwire.ReasonCancelledByUser, ctx.Err())
		return ctx.Err()
	}
}

func (d *driver) run(o *operation) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer func() {
		d.mu.Lock()
		d.active = nil
		d.mu.Unlock()
		close(o.stopped)
	}()
	t, err := d.bind(o.req)
	if err != nil {
		o.stop(dropwire.ReasonUnsafeTarget, err)
		return
	}
	o.target = t
	defer func() {
		// A stream callback may still be checking the pinned handle.
		o.targetMu.Lock()
		t.close()
		o.targetMu.Unlock()
	}()
	if !o.valid() || !o.req.ApproveTarget(t.identity()) || !o.valid() {
		o.stop(dropwire.ReasonUnsafeTarget, ErrDenied)
		return
	}
	o.mu.Lock()
	if o.liveLocked(time.Now()) {
		o.phase = prepared
		o.deadline = time.Now().Add(15 * time.Second)
		o.record(diag.DropReady)
		close(o.ready)
	}
	o.mu.Unlock()
	select {
	case <-o.start:
		if o.valid() {
			t.drag(o)
		}
		o.stop(dropwire.ReasonResultUnknown, ErrDenied)
	case <-o.done:
	}
}

func (d *driver) lookup(id uint64) *operation {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.active == nil || id != d.active.req.Operation {
		return nil
	}
	return d.active
}

// Begin must follow an exact Ready/Commit match on the host. It returns the
// terminal result. Cancellation retires data access even if native code is
// blocked in another application. Keep that STA quarantined until it unwinds.
func (d *driver) Begin(ctx context.Context, id uint64) (Result, error) {
	if d.bind == nil {
		return Result{}, ErrUnsupported
	}
	o := d.lookup(id)
	if o == nil {
		return Result{}, ErrOperation
	}
	o.mu.Lock()
	if o.phase != prepared || !o.liveLocked(time.Now()) {
		o.mu.Unlock()
		return Result{}, ErrOperation
	}
	o.phase = armed
	o.deadline = time.Now().Add(30 * time.Second)
	if ctx.Err() == nil {
		o.record(diag.DropCommit)
		close(o.start)
	}
	o.mu.Unlock()
	for {
		select {
		case <-ctx.Done():
			o.stop(dropwire.ReasonCancelledByUser, ctx.Err())
			return o.result, o.err
		case <-o.done:
			return o.result, o.err
		case r := <-o.progress:
			if o.req.Progress != nil {
				o.req.Progress(r)
			}
		}
	}
}

func (d *driver) Cancel(id uint64, reason CancelReason) {
	if o := d.lookup(id); o != nil {
		if reason == 0 || reason > dropwire.ReasonDesktopChanged {
			reason = dropwire.ReasonCancelledByUser
		}
		o.stop(reason, context.Canceled)
	}
}

func (d *driver) Close() error {
	d.mu.Lock()
	d.closed = true
	o := d.active
	d.mu.Unlock()
	if o != nil {
		o.stop(dropwire.ReasonAgentExit, ErrClosed)
		select {
		case <-o.stopped:
		case <-time.After(time.Second):
			return context.DeadlineExceeded
		}
	}
	return nil
}
