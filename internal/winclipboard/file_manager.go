package winclipboard

import (
	"bytes"
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"landremote/internal/clipboardwire"
	diag "landremote/internal/interactiondiag"
)

// FileStreamSource transfers ownership of exactly the requested bytes. It
// must stop on cancellation. *clipboardwire.FileClient is a wire-backed source.
type FileStreamSource interface {
	Pull(context.Context, clipboardwire.FileContentPullReq) ([]byte, error)
}

// DelayedFileOfferManager manages lazy file offers for one paired session.
// A copy in either direction revokes the opposite offer. Call SetPolicy on
// every transition, including idle desktop switches, and Revoke on clipboard
// ownership loss or teardown.
type DelayedFileOfferManager struct {
	mu                      sync.Mutex
	local, peer             clipboardwire.FileCapabilities
	allowed                 bool
	server                  clipboardwire.FileServer
	lifetime                clipboardwire.FileLifetime
	remote, staged          *remoteFiles
	next                    atomic.Uint64
	ingress                 clipboardwire.OfferIngress
	streams, pulls, formats chan struct{}
}

type remoteFiles struct {
	ctx      context.Context
	lifetime clipboardwire.FileLifetime
	offer    clipboardwire.FileOffer
	source   FileStreamSource
	render   RenderHandler
	cache    map[clipboardwire.Format]Rendered
}

// A manager starts disabled. Only an explicit grant on the ordinary desktop
// can enable it. Limit both open stream caches and active transport callbacks.
func NewDelayedFileOfferManager(local, peer clipboardwire.FileCapabilities) *DelayedFileOfferManager {
	return &DelayedFileOfferManager{
		local: local, peer: peer,
		streams: make(chan struct{}, 16),
		pulls:   make(chan struct{}, clipboardwire.MaxFileRequests),
		formats: make(chan struct{}, 1),
	}
}

func (m *DelayedFileOfferManager) SetPolicy(policy clipboardwire.FilePolicy) clipboardwire.FileNegotiation {
	m.mu.Lock()
	defer m.mu.Unlock()
	mode := clipboardwire.NegotiateFiles(m.local, m.peer, policy)
	m.allowed = mode.Allowed && !mode.FallbackToSlice3
	if !m.allowed {
		m.revokeLocked()
	}
	return mode
}

// ApplyDelayedPolicy updates both the existing delayed clipboard and file
// streams on the session's serialized policy/desktop transition path. Revoke
// the files before waiting for a suspended listener to release ownership.
func (w *Watcher) ApplyDelayedPolicy(m *DelayedFileOfferManager, p clipboardwire.FilePolicy) (clipboardwire.FileNegotiation, error) {
	p.OrdinaryDesktop = p.OrdinaryDesktop && w.opts.Allowed != nil && w.opts.Allowed()
	if !p.OrdinaryDesktop || !p.ClipboardEnabled {
		mode := m.SetPolicy(p)
		return mode, w.SetSuspended(true)
	}
	p.FilesEnabled = p.FilesEnabled && w.permit(clipboardwire.KindFileList)
	if !p.FilesEnabled {
		m.SetPolicy(p)
	}
	if err := w.SetSuspended(false); err != nil {
		return m.SetPolicy(clipboardwire.FilePolicy{}), err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	p.OrdinaryDesktop = w.allowed()
	return m.SetPolicy(p), nil
}

func (m *DelayedFileOfferManager) discardRemoteLocked() {
	m.ingress = clipboardwire.OfferIngress{Seen: m.ingress.Seen}
	if m.staged != nil {
		m.staged.lifetime.Revoke()
		m.staged = nil
	}
	m.remote = nil
	m.lifetime.Revoke()
}

func (m *DelayedFileOfferManager) revokeLocked() {
	m.discardRemoteLocked()
	m.server.Revoke()
}

func (m *DelayedFileOfferManager) Revoke() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.revokeLocked()
}

// OfferLocal returns metadata frames for the ordered transport. Keep the
// originating paths private in read. A failed announcement must be revoked.
func (m *DelayedFileOfferManager) OfferLocal(ctx context.Context, o clipboardwire.FileOffer, ttl time.Duration, read clipboardwire.ReadFileRange) ([][]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.allowed {
		return nil, ErrPaused
	}
	frames, err := clipboardwire.EncodeFileOffer(o)
	if err != nil {
		return nil, err
	}
	if err = m.server.Offer(ctx, o, ttl, read); err != nil {
		return nil, err
	}
	m.discardRemoteLocked()
	return frames, nil
}

// StartSend and CancelSend run on the ordered receiver. No file I/O or
// transport waits occur while the manager is locked.
func (m *DelayedFileOfferManager) StartSend(req clipboardwire.FileContentPullReq, send clipboardwire.SendFileFrame) (<-chan error, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.allowed {
		return nil, ErrPaused
	}
	return m.server.Start(req, send)
}

func (m *DelayedFileOfferManager) CancelSend(cancel clipboardwire.FileContentPullCancel) bool {
	return m.server.Cancel(cancel)
}

// FormatSender serves optional text and PNG alternatives under the same
// lease as the file ranges. Keep the bytes local until this request arrives.
func (m *DelayedFileOfferManager) FormatSender(req clipboardwire.Message, data []byte) (*clipboardwire.ChunkSender, error) {
	return m.server.FormatSender(req, data)
}

// RevokeRemote invalidates only the specified remote copy.
// A peer may revoke a copy before its replacement arrives. Never discard
// the new clipboard because of a late error from an older read.
func (m *DelayedFileOfferManager) RevokeRemote(id clipboardwire.Ref) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ingress.Revoke(id)
	if m.staged != nil && m.staged.offer.OfferID == id {
		m.staged.lifetime.Revoke()
		m.staged = nil
	}
	if m.remote != nil && m.remote.offer.OfferID == id {
		m.remote = nil
		m.lifetime.Revoke()
	}
}

// ApplyFileRevoke is called by the ordered receiver only after negotiation.
func (m *DelayedFileOfferManager) ApplyFileRevoke(v clipboardwire.FileRevoke) error {
	if !m.local.FileRevoke || !m.peer.FileRevoke || !m.local.LazyFiles || !m.peer.LazyFiles ||
		m.local.Version != clipboardwire.Version2 || m.peer.Version != clipboardwire.Version2 || v.Validate() != nil {
		return ErrUnsupported
	}
	diag.Record(diag.Event{Stage: diag.OfferRevokeReceived, Operation: v.OfferID.UpdateID, GrantRev: v.OfferID.Generation, Cause: uint16(v.Reason)})
	m.RevokeRemote(v.OfferID)
	return nil
}

func (m *DelayedFileOfferManager) lease(id clipboardwire.Ref) (context.Context, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, err := m.currentLocked(id)
	if err != nil {
		return nil, err
	}
	return r.ctx, nil
}

// InstallRemote accepts only complete groups. No pull runs until an explicit
// FileContents read or a request for an advertised alternative format.
func (m *DelayedFileOfferManager) InstallRemote(ctx context.Context, o clipboardwire.FileOffer, ttl time.Duration, source FileStreamSource, render RenderHandler) error {
	if err := m.StageRemote(ctx, o, ttl, source, render); err != nil {
		return err
	}
	return m.CommitRemote(o.OfferID)
}

// StageRemote keeps the old lease live while OLE probes the new descriptor.
// A local copy, suspension or teardown cancels both, even during publication.
func (m *DelayedFileOfferManager) StageRemote(ctx context.Context, o clipboardwire.FileOffer, ttl time.Duration, source FileStreamSource, render RenderHandler) error {
	if source == nil || o.Validate() != nil || o.Format != 0 && render == nil {
		return ErrUnsupported
	}
	o.Entries = slices.Clone(o.Entries)
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.allowed {
		return ErrPaused
	}
	if m.staged != nil {
		return clipboardwire.ErrFileBusy
	}
	if err := m.ingress.Seen.Advance(o.OfferID); err != nil {
		return err
	}
	m.ingress = clipboardwire.OfferIngress{Seen: m.ingress.Seen, Published: m.ingress.Published, Candidate: o.OfferID}
	return m.stageLocked(ctx, o, ttl, source, render)
}

// PushRemoteOffer runs on the ordered receiver. The first valid fragment
// supersedes unfinished work, including a candidate queued on the STA.
// A non-nil result is already staged. Install and commit it off the receiver
// so range responses and revocation never wait for native publication.
func (m *DelayedFileOfferManager) PushRemoteOffer(ctx context.Context, frame []byte, ttl time.Duration, source FileStreamSource, render RenderHandler) (*clipboardwire.FileOffer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.allowed {
		return nil, ErrPaused
	}
	before := m.ingress.Seen
	o, err := m.ingress.Push(frame)
	if before != m.ingress.Seen && m.staged != nil {
		m.staged.lifetime.Revoke()
		m.staged = nil
	}
	if err != nil || o == nil {
		return nil, err
	}
	if source == nil || o.Format != 0 && render == nil {
		m.ingress.Revoke(o.OfferID)
		return nil, ErrUnsupported
	}
	if err := m.stageLocked(ctx, *o, ttl, source, render); err != nil {
		return nil, err
	}
	o.Entries = slices.Clone(o.Entries)
	return o, nil
}

func (m *DelayedFileOfferManager) stageLocked(ctx context.Context, o clipboardwire.FileOffer, ttl time.Duration, source FileStreamSource, render RenderHandler) error {
	lifetime, lease, err := m.lifetime.Stage(ctx, o.OfferID, ttl)
	if err != nil {
		m.ingress.Revoke(o.OfferID)
		return err
	}
	r := &remoteFiles{ctx: lease, lifetime: lifetime, offer: o, source: source, render: render, cache: make(map[clipboardwire.Format]Rendered, 2)}
	m.staged = r
	id := o.OfferID
	diag.Record(diag.Event{Stage: diag.OfferStaged, Operation: id.UpdateID, GrantRev: id.Generation})
	context.AfterFunc(lease, func() {
		cause := clipboardwire.RevokeReplaced
		if lease.Err() == context.DeadlineExceeded {
			cause = clipboardwire.RevokeExpired
		}
		diag.Record(diag.Event{Stage: diag.LeaseRetired, Operation: id.UpdateID, GrantRev: id.Generation, Cause: uint16(cause)})
		m.mu.Lock()
		defer m.mu.Unlock()
		m.ingress.Revoke(id)
		if m.staged == r {
			m.staged = nil
		}
		if m.remote == r {
			m.remote = nil
		}
	})
	return nil
}

// CommitRemote swaps only the still-staged offer; a failed or late commit
// cannot restore an offer that was revoked while waiting for the STA.
func (m *DelayedFileOfferManager) CommitRemote(id clipboardwire.Ref) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.allowed {
		return ErrPaused
	}
	r := m.staged
	if r == nil || r.ctx.Err() != nil || r.offer.OfferID != id {
		return clipboardwire.ErrFileStale
	}
	if err := m.ingress.Commit(id); err != nil {
		return err
	}
	m.server.Revoke()
	m.lifetime.Revoke()
	m.lifetime, m.remote, m.staged = r.lifetime, r, nil
	diag.Record(diag.Event{Stage: diag.LeaseGranted, Operation: id.UpdateID, GrantRev: id.Generation})
	return nil
}

func (m *DelayedFileOfferManager) currentLocked(id clipboardwire.Ref) (*remoteFiles, error) {
	if !m.allowed {
		return nil, ErrPaused
	}
	r := m.remote
	if m.staged != nil && m.staged.offer.OfferID == id {
		r = m.staged
	}
	if r == nil || r.ctx.Err() != nil || r.offer.OfferID != id {
		return nil, clipboardwire.ErrFileStale
	}
	return r, nil
}

// Descriptor returns FileGroupDescriptorW bytes for this particular data
// object. An old IDataObject must never resolve indices against a new copy.
func (m *DelayedFileOfferManager) Descriptor(id clipboardwire.Ref) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, err := m.currentLocked(id)
	if err != nil {
		return nil, err
	}
	return MarshalFileGroupDescriptorW(r.offer.Entries)
}

// RenderFormat reuses the v2 request protocol for optional text and image
// alternatives. The cache and pending render share the files' lifetime.
func (m *DelayedFileOfferManager) RenderFormat(parent context.Context, id clipboardwire.Ref, f clipboardwire.Format) (Rendered, error) {
	if err := parent.Err(); err != nil {
		return Rendered{}, err
	}
	m.mu.Lock()
	r, err := m.currentLocked(id)
	if err != nil {
		m.mu.Unlock()
		return Rendered{}, err
	}
	if (f != clipboardwire.FormatUTF8 && f != clipboardwire.FormatPNG) || r.offer.Format&f == 0 {
		m.mu.Unlock()
		return Rendered{}, ErrUnsupported
	}
	v, hit := r.cache[f]
	m.mu.Unlock()
	if !hit {
		n := r.offer.TextLen
		if f == clipboardwire.FormatPNG {
			n = r.offer.PNGLen
		}
		ctx, cancel := context.WithTimeout(r.ctx, renderTimeout(f))
		defer cancel()
		stop := context.AfterFunc(parent, cancel)
		defer stop()
		req := clipboardwire.Message{Ref: id, Opcode: clipboardwire.OpRequest, Format: f, RequestID: m.next.Add(1)}
		v, err = waitForPull(ctx, m.formats, func() (Rendered, error) {
			out, err := r.render(ctx, req, n)
			if err == nil {
				err = out.validate(f, n)
			}
			return out, err
		})
		if err != nil {
			return Rendered{}, err
		}
		m.mu.Lock()
		if m.remote == r && ctx.Err() == nil && parent.Err() == nil {
			r.cache[f] = v
		}
		m.mu.Unlock()
	}
	v.Data = bytes.Clone(v.Data)
	if err := r.ctx.Err(); err != nil {
		return Rendered{}, err
	}
	if err := parent.Err(); err != nil {
		return Rendered{}, err
	}
	return v, nil
}

// Release the caller on cancellation even if the transport is late to
// return. Keep the slot charged until that callback actually exits.
func waitForPull[T any](ctx context.Context, slots chan struct{}, pull func() (T, error)) (T, error) {
	var zero T
	select {
	case slots <- struct{}{}:
	default:
		return zero, clipboardwire.ErrFileBusy
	}
	type result struct {
		v   T
		err error
	}
	done := make(chan result, 1)
	go func() {
		var v T
		err := ctx.Err()
		if err == nil {
			v, err = pull()
		}
		<-slots
		done <- result{v, err}
	}()
	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case out := <-done:
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		return out.v, out.err
	}
}
