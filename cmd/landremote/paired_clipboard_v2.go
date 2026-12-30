package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"landremote/internal/clipboardwire"
	diag "landremote/internal/interactiondiag"
	"landremote/internal/winclipboard"
)

// The same endpoint runs in the controller, a standard user host or the
// Medium IL agent. A privileged parent only forwards bounded wire frames.
type delayedWatcher interface {
	sessionWatcher
	InstallRemoteOffer(clipboardwire.Message) error
	SnapshotSender(clipboardwire.Message) (*clipboardwire.ChunkSender, error)
}

// The native watcher serializes both kinds of publication on one STA. Its
// render binding becomes visible at activation, before installation returns.
type publicationWatcher interface {
	FileSequence() uint32
	InstallRemoteOfferResult(clipboardwire.Message) (winclipboard.InstallResult, error)
	InstallRemoteFilesResult(*winclipboard.DelayedFileOfferManager, clipboardwire.Ref, uint32) (winclipboard.InstallResult, error)
	RenderBinding(clipboardwire.Ref) (clipboardwire.Message, uint64, bool)
}

type clipboardPublication struct {
	offer    clipboardwire.Message
	sequence uint32
}

// The authenticated Windows agent-start record supplies this value. The
// parent proxy never creates a file manager or opens a source path.
type agentLazyFilesKey struct{}

type clipboardSend func(context.Context, []byte) error
type clipboardWatch func(winclipboard.Options) (sessionWatcher, error)

type clipRequest struct {
	request clipboardwire.Message
	done    <-chan struct{}
	cancel  context.CancelFunc
	frames  chan clipboardwire.Message
	ack     chan struct{}
	sent    atomic.Bool
}

func (r *clipRequest) matches(m clipboardwire.Message) bool {
	return r != nil && r.request.Ref == m.Ref && r.request.RequestID == m.RequestID && r.request.Format == m.Format
}

type delayedClipboard struct {
	delayedWatcher
	ctx                context.Context
	stop               context.CancelFunc
	send               clipboardSend
	mu                 sync.Mutex
	local, remote      clipboardwire.Message
	incoming, outgoing *clipRequest
	workers            sync.WaitGroup
	files              *delayedFiles
	native             publicationWatcher
	publications       chan clipboardPublication
	origin             [16]byte
	seen               clipboardwire.OfferWatermark // ordered receiver only
	revision           uint64                       // guarded by mu
}

func openEndpoint(parent context.Context, watch clipboardWatch, opts winclipboard.Options, v2 bool, send clipboardSend) (sessionWatcher, error) {
	if !v2 {
		return watch(opts)
	}
	ctx, stop := context.WithCancel(parent)
	if opts.OriginID == ([16]byte{}) {
		sum := sha256.Sum256([]byte(opts.Origin))
		opts.OriginID = [16]byte(sum[:16])
	}
	d := &delayedClipboard{ctx: ctx, stop: stop, send: send, origin: opts.OriginID}
	if agent, _ := parent.Value(agentLazyFilesKey{}).(bool); agent {
		opts.LazyFiles = true
	}
	if opts.LazyFiles && opts.AllowedKind != nil && opts.AllowedKind(clipboardwire.KindFileList) && opts.AllowedKind(clipboardwire.KindText) {
		d.files = newDelayedFiles(ctx, opts, send)
		opts.InvalidateFiles = d.files.revoke
	} else {
		opts.LazyFiles = false
	}
	opts.OnOffer = d.offer
	opts.CommitRemoteOffer = func(m clipboardwire.Message) func() { return d.commit(m, true) }
	opts.CommitLocalOffer = func(m clipboardwire.Message) func() { return d.commit(m, false) }
	opts.Render = d.render
	changed := opts.OnChange
	opts.OnChange = func(c winclipboard.Content) {
		if d.files != nil {
			if opts.LocalFileCopy != nil {
				opts.LocalFileCopy()
			}
			d.files.copy(c)
			return
		}
		changed(c)
	}
	w, err := watch(opts)
	if err != nil {
		stop()
		return nil, err
	}
	var ok bool
	if d.delayedWatcher, ok = w.(delayedWatcher); !ok {
		stop()
		_ = w.Close()
		return nil, winclipboard.ErrUnsupported
	}
	if d.files != nil {
		if _, ok := w.(fileWatcher); !ok {
			stop()
			_ = w.Close()
			return nil, winclipboard.ErrUnsupported
		}
		d.workers.Go(d.files.publish)
	}
	if d.native, ok = w.(publicationWatcher); ok {
		d.publications = make(chan clipboardPublication, 1)
		d.workers.Go(d.publish)
	}
	return d, nil
}

// Every watcher belongs to a single, immutable grant. Revoke streams before
// waiting for the clipboard apartment, which may itself be serving a paste.
func (d *delayedClipboard) SetPaused(paused bool) {
	if d.files != nil && paused {
		d.files.disable()
	}
	d.delayedWatcher.SetPaused(paused)
}

func (d *delayedClipboard) Close() error {
	d.stop()
	if d.files != nil {
		d.files.disable()
	}
	d.clearOffers()
	err := d.delayedWatcher.Close()
	d.workers.Wait()
	return err
}

// The watcher owns publication order. Never reenter it or wait for network
// work with d.mu held. A detached request cannot retire its replacement.
func (d *delayedClipboard) commit(m clipboardwire.Message, remote bool) func() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if remote && d.files != nil {
		// The watcher calls this only after native ownership is confirmed.
		// A failed OpenClipboard or a suppressed echo leaves files untouched.
		d.files.retireActive()
	}
	return d.commitLocked(m, remote)
}

func (d *delayedClipboard) commitLocked(m clipboardwire.Message, remote bool) func() {
	d.revision++
	in, out := d.incoming, d.outgoing
	d.incoming, d.outgoing = nil, nil
	if remote && in != nil && in.request.Ref == m.Ref {
		// A synchronous WM_RENDERFORMAT can already be using this binding.
		d.incoming, in = in, nil
	}
	d.local, d.remote = clipboardwire.Message{}, clipboardwire.Message{}
	// Close may have won the race with an in-progress install.
	if d.ctx.Err() == nil {
		if remote {
			d.remote = m
		} else {
			d.local = m
		}
	}
	if in == nil && out == nil {
		return nil
	}
	return func() {
		if in != nil {
			in.cancel()
		}
		if out != nil {
			out.cancel()
		}
	}
}

func (d *delayedClipboard) clearOffers() {
	if cleanup := d.commit(clipboardwire.Message{}, false); cleanup != nil {
		cleanup()
	}
}

// Only the ordered reader enqueues. Coalesce pending installations so a
// nested OLE paste never blocks the reader needed for its range responses.
func (d *delayedClipboard) enqueue(p clipboardPublication) error {
	if d.native == nil {
		return d.install(p) // synchronous watcher without native publication
	}
	select {
	case <-d.publications:
	default:
	}
	select {
	case d.publications <- p:
		return nil
	case <-d.ctx.Done():
		return d.ctx.Err()
	}
}

func (d *delayedClipboard) publish() {
	for {
		select {
		case <-d.ctx.Done():
			return
		case p := <-d.publications:
			_ = d.install(p)
		}
	}
}

func (d *delayedClipboard) install(p clipboardPublication) error {
	d.mu.Lock()
	before := d.revision
	d.mu.Unlock()
	m := p.offer
	files := m.Opcode == clipboardwire.OpFileOffer
	f := d.files
	result := winclipboard.InstallResult{Outcome: winclipboard.InstallUnchanged}
	var err error
	switch {
	case d.ctx.Err() != nil || files && !f.allowed():
		err = winclipboard.ErrPaused
	case d.native == nil:
		err = d.delayedWatcher.(fileWatcher).InstallRemoteFiles(f.manager, m.Ref, p.sequence)
		if err == nil {
			result.Outcome = winclipboard.InstallPublished
		}
	case p.sequence == 0 || p.sequence != d.native.FileSequence():
		err = winclipboard.ErrNoUpdate
	case files:
		result, err = d.native.InstallRemoteFilesResult(f.manager, m.Ref, p.sequence)
	default:
		result, err = d.native.InstallRemoteOfferResult(m)
	}
	if files && err == nil && result.Outcome == winclipboard.InstallPublished {
		// Bind the manager swap and the text/PNG retirement to one revision.
		// Never clear a local copy that won the race after the STA returned.
		d.mu.Lock()
		f.mu.Lock()
		var cleanup func()
		if d.revision != before || !f.allowed() {
			err = winclipboard.ErrNoUpdate
		} else if err = f.manager.CommitRemote(m.Ref); err == nil {
			f.cancelLocalLocked()
			f.published, f.candidate = m.Ref, clipboardwire.Ref{}
			cleanup = d.commitLocked(clipboardwire.Message{}, false)
		}
		f.mu.Unlock()
		d.mu.Unlock()
		if cleanup != nil {
			cleanup()
		}
	}
	if result.Outcome == winclipboard.InstallPublished && err == nil {
		return nil // text and PNG commit in the watcher's callback
	}
	if files {
		f.manager.RevokeRemote(m.Ref)
	}
	if result.Outcome != winclipboard.InstallUnchanged && result.Outcome != winclipboard.InstallSuppressed {
		// Partial or uncertain ownership must not restore a prior grant.
		d.mu.Lock()
		var cleanup func()
		if d.revision == before {
			if f != nil {
				f.retireActive()
			}
			cleanup = d.commitLocked(clipboardwire.Message{}, false)
		}
		d.mu.Unlock()
		if cleanup != nil {
			cleanup()
		}
	}
	diag.Record(diag.Event{Stage: diag.PublicationReconciled, GrantRev: m.Generation, Operation: m.UpdateID,
		PublishRev: result.PublishEpoch, HRESULT: result.HRESULT, Win32: result.Win32, Cause: uint16(result.Outcome)})
	return err
}

func (d *delayedClipboard) control(ctx context.Context, m clipboardwire.Message) error {
	b, err := clipboardwire.EncodeV2(m)
	if err != nil {
		return err
	}
	return d.send(ctx, b)
}
func (d *delayedClipboard) offer(m clipboardwire.Message) {
	d.mu.Lock()
	current := d.local.Ref == m.Ref
	d.mu.Unlock()
	if !current {
		return
	}
	_ = d.control(d.ctx, m)
}
func (d *delayedClipboard) reject(m clipboardwire.Message, op clipboardwire.Opcode, code clipboardwire.Code) {
	m.Opcode, m.Code = op, code
	_ = d.control(d.ctx, m)
}
func renderLimit(f clipboardwire.Format) time.Duration {
	if f == clipboardwire.FormatUTF8 {
		return 3 * time.Second
	}
	return 10 * time.Second
}

func (d *delayedClipboard) render(parent context.Context, m clipboardwire.Message, n uint32) (winclipboard.Rendered, error) {
	ctx, cancel := context.WithTimeout(parent, renderLimit(m.Format))
	defer cancel()
	unlink := context.AfterFunc(d.ctx, cancel)
	defer unlink()
	r := &clipRequest{request: m, cancel: cancel, done: ctx.Done(), frames: make(chan clipboardwire.Message, 16)}
	var offer clipboardwire.Message
	var epoch uint64
	if d.native != nil {
		var ok bool
		offer, epoch, ok = d.native.RenderBinding(m.Ref)
		if !ok || epoch == 0 {
			return winclipboard.Rendered{}, winclipboard.ErrNoUpdate
		}
	}
	d.mu.Lock()
	if d.native == nil {
		offer = d.remote
	}
	expected := offer.TextLen
	if m.Format == clipboardwire.FormatPNG {
		expected = offer.PNGLen
	}
	if d.incoming != nil || offer.Ref != m.Ref || offer.Format&m.Format == 0 || expected != n || d.ctx.Err() != nil || ctx.Err() != nil {
		d.mu.Unlock()
		return winclipboard.Rendered{}, winclipboard.ErrNoUpdate
	}
	d.incoming = r
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		if d.incoming == r {
			d.incoming = nil
		}
		d.mu.Unlock()
	}()
	if err := d.control(ctx, m); err != nil {
		return winclipboard.Rendered{}, err
	}
	data, sum, ack, err := clipboardwire.ReceiveStream(ctx, m, n, r.frames)
	if err != nil {
		code := clipboardwire.CodeInvalid
		if errors.Is(err, context.DeadlineExceeded) {
			code = clipboardwire.CodeTimeout
		} else if errors.Is(err, context.Canceled) {
			code = clipboardwire.CodeStale
		}
		d.reject(m, clipboardwire.OpCancel, code)
		return winclipboard.Rendered{}, err
	}
	if err = ctx.Err(); err != nil {
		return winclipboard.Rendered{}, err
	}
	if d.native != nil {
		if _, current, ok := d.native.RenderBinding(m.Ref); !ok || current != epoch {
			d.reject(m, clipboardwire.OpCancel, clipboardwire.CodeStale)
			return winclipboard.Rendered{}, winclipboard.ErrNoUpdate
		}
	}
	if err = d.control(ctx, ack); err != nil {
		return winclipboard.Rendered{}, err
	}
	return winclipboard.Rendered{Data: data, SHA256: sum}, nil
}

// Push runs on the ordered receiver. Never wait for a render or a snapshot
// sender here. In particular Cancel must still run during SCTP backpressure.
func (d *delayedClipboard) Push(b []byte) (*clipboardwire.Item, error) {
	if len(b) < 2 {
		return nil, winclipboard.ErrUnsupported
	}
	if clipboardwire.IsFileFrame(b) {
		if d.files == nil {
			return nil, winclipboard.ErrUnsupported
		}
		return nil, d.pushFile(b)
	}
	if b[0] == 1 && clipboardwire.Kind(b[1]) == clipboardwire.KindFileList {
		if d.files != nil {
			return nil, winclipboard.ErrUnsupported
		}
		item, err := d.delayedWatcher.Push(b)
		if item != nil {
			d.clearOffers()
		}
		return item, err
	}
	m, err := clipboardwire.DecodeV2(b)
	if err != nil {
		return nil, err
	}
	if m.Opcode == clipboardwire.OpOffer {
		if m.Origin == d.origin {
			return nil, nil
		}
		if d.native != nil {
			if err := d.seen.Advance(m.Ref); err != nil {
				return nil, winclipboard.ErrNoUpdate
			}
			if d.files != nil {
				d.files.discardCandidate()
			}
			return nil, d.enqueue(clipboardPublication{m, d.native.FileSequence()})
		}
		d.mu.Lock()
		old := d.remote
		d.mu.Unlock()
		if m.Origin == old.Origin && m.Generation == old.Generation && m.UpdateID <= old.UpdateID {
			return nil, winclipboard.ErrNoUpdate
		}
		// OpenClipboard may fail while the old delayed formats still belong
		// to us. Keep their render request and reference until native success.
		return nil, d.InstallRemoteOffer(m)
	}
	if m.Opcode == clipboardwire.OpBegin || m.Opcode == clipboardwire.OpChunk {
		d.mu.Lock()
		r := d.incoming
		d.mu.Unlock()
		if r.matches(m) {
			m.Data = slices.Clone(m.Data) // DecodeV2 borrows the reader's buffer.
			// Backpressure the ordered reader instead of losing a valid chunk
			// when the render goroutine is descheduled. Hold no lock here.
			select {
			case r.frames <- m:
			case <-r.done:
			case <-d.ctx.Done():
			}
		}
		return nil, nil
	}
	var reject clipboardwire.Code
	var incoming, outgoing *clipRequest
	d.mu.Lock()
	switch m.Opcode {
	case clipboardwire.OpRequest:
		if d.ctx.Err() != nil || d.local.Ref != m.Ref || d.local.Format&m.Format == 0 {
			reject = clipboardwire.CodeStale
		} else if d.outgoing != nil {
			reject = clipboardwire.CodeBusy
		} else {
			ctx, cancel := context.WithTimeout(d.ctx, renderLimit(m.Format))
			r := &clipRequest{request: m, cancel: cancel, ack: make(chan struct{}, 1)}
			d.outgoing = r
			d.workers.Add(1)
			d.mu.Unlock()
			go d.stream(ctx, r)
			return nil, nil
		}
	case clipboardwire.OpComplete:
		if r := d.outgoing; r.matches(m) && r.sent.Load() {
			d.outgoing = nil
			select {
			case r.ack <- struct{}{}:
			default:
			}
		}
	case clipboardwire.OpCancel, clipboardwire.OpError:
		if d.incoming.matches(m) {
			incoming = d.incoming
		}
		if d.outgoing.matches(m) {
			outgoing = d.outgoing
		}
	}
	d.mu.Unlock()
	if reject != 0 {
		d.reject(m, clipboardwire.OpError, reject)
	}
	if incoming != nil {
		incoming.cancel()
	}
	if outgoing != nil {
		outgoing.cancel()
	}
	return nil, nil
}

func (d *delayedClipboard) stream(ctx context.Context, r *clipRequest) {
	defer d.workers.Done()
	defer r.cancel()
	defer func() {
		d.mu.Lock()
		if d.outgoing == r {
			d.outgoing = nil
		}
		d.mu.Unlock()
	}()
	sender, err := d.SnapshotSender(r.request)
	if err != nil || ctx.Err() != nil {
		d.reject(r.request, clipboardwire.OpError, clipboardwire.CodeStale)
		return
	}
	left := int(sender.Begin().Total)
	r.sent.Store(left == 0)
	if d.control(ctx, sender.Begin()) != nil {
		return
	}
	buf := make([]byte, clipboardwire.MaxWireMessageBytes)
	for ctx.Err() == nil {
		b, err := sender.NextChunk(buf)
		if err == io.EOF {
			select {
			case <-r.ack:
				return
			case <-ctx.Done():
			}
			break
		}
		if err != nil {
			break
		}
		left -= len(b) - clipboardwire.HeaderSize - 4
		r.sent.Store(left == 0)
		if d.send(ctx, b) != nil {
			break
		}
	}
	code := clipboardwire.CodeStale
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		code = clipboardwire.CodeTimeout
	}
	d.reject(r.request, clipboardwire.OpCancel, code)
}

// The listener handles OLE publication only. Network responses are delivered
// by the ordered reader even while Explorer blocks in IStream::Read.
type fileWatcher interface {
	FileSequence() uint32
	InstallRemoteFiles(*winclipboard.DelayedFileOfferManager, clipboardwire.Ref, uint32) error
}

type fileCopyJob struct {
	ctx     context.Context
	id      clipboardwire.Ref
	content winclipboard.Content
}

type delayedFiles struct {
	ctx        context.Context
	send       clipboardSend
	allowed    func() bool
	origin     [16]byte
	generation uint64
	manager    *winclipboard.DelayedFileOfferManager
	client     clipboardwire.FileClient
	jobs       chan fileCopyJob

	// Only metadata and lease swaps run under mu. Never hold it across
	// filesystem, listener, pipe or data channel waits.
	mu                   sync.Mutex
	cancel               context.CancelFunc
	published, candidate clipboardwire.Ref
	sequence             uint32
}

func newDelayedFiles(ctx context.Context, o winclipboard.Options, send clipboardSend) *delayedFiles {
	caps := clipboardwire.FileCapabilities{Version: clipboardwire.Version2, LazyFiles: true}
	f := &delayedFiles{
		ctx: ctx, send: send, origin: o.OriginID, generation: o.Generation,
		manager: winclipboard.NewDelayedFileOfferManager(caps, caps),
		jobs:    make(chan fileCopyJob, 1),
		allowed: func() bool {
			return ctx.Err() == nil && o.Allowed != nil && o.Allowed() &&
				o.AllowedKind(clipboardwire.KindText) && o.AllowedKind(clipboardwire.KindFileList)
		},
	}
	if f.origin == ([16]byte{}) {
		sum := sha256.Sum256([]byte(o.Origin))
		f.origin = [16]byte(sum[:16])
	}
	f.client.Send = f.sendFrame
	f.manager.SetPolicy(clipboardwire.FilePolicy{ClipboardEnabled: true, FilesEnabled: true, OrdinaryDesktop: f.allowed()})
	return f
}

func (f *delayedFiles) cancelLocalLocked() {
	if f.cancel != nil {
		f.cancel()
		f.cancel = nil
	}
}

func (f *delayedFiles) retireActive() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancelLocalLocked()
	if f.published != (clipboardwire.Ref{}) {
		f.manager.RevokeRemote(f.published)
		f.published = clipboardwire.Ref{}
	}
}

func (f *delayedFiles) discardCandidate() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.candidate != (clipboardwire.Ref{}) {
		f.manager.RevokeRemote(f.candidate)
		f.candidate = clipboardwire.Ref{}
	}
	f.sequence = 0
}

func (f *delayedFiles) revokeLocked() {
	f.cancelLocalLocked()
	f.published, f.candidate = clipboardwire.Ref{}, clipboardwire.Ref{}
	f.sequence = 0
	f.manager.Revoke()
}

func (f *delayedFiles) revoke() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revokeLocked()
}

func (f *delayedFiles) disable() {
	f.manager.SetPolicy(clipboardwire.FilePolicy{})
	f.revoke()
}

// OnChange runs under the watcher lock. Enqueue only the latest local copy.
// The authenticated interactive process is the only process that sees paths.
func (f *delayedFiles) copy(c winclipboard.Content) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revokeLocked()
	if c.Item.Kind != clipboardwire.KindFileList || !f.allowed() {
		return
	}
	ctx, cancel := context.WithTimeout(f.ctx, clipboardwire.MaxFileOfferTTL)
	f.cancel = cancel
	select {
	case <-f.jobs:
	default:
	}
	c.LocalPaths = slices.Clone(c.LocalPaths)
	f.jobs <- fileCopyJob{ctx: ctx, id: clipboardwire.Ref{Origin: f.origin, Generation: f.generation, UpdateID: c.Item.UpdateID},
		content: c}
}

func (f *delayedFiles) publish() {
	for {
		select {
		case <-f.ctx.Done():
			return
		case job := <-f.jobs:
			f.announce(job)
		}
	}
}

func (f *delayedFiles) announce(job fileCopyJob) {
	// Enumeration only needs a live grant. The snapshot binds the HDROP
	// identity and performs bounded revalidation before and after each read.
	snapshot, err := job.content.NewLocalFileSnapshot(job.ctx, job.id, f.allowed)
	if err != nil {
		return
	}
	context.AfterFunc(job.ctx, func() { _ = snapshot.Close() })
	current := func() bool {
		return job.ctx.Err() == nil && f.allowed() && (job.content.FileCurrent == nil || job.content.FileCurrent())
	}
	if !current() {
		return
	}
	offer := snapshot.Offer()
	// Serialize with receiveOffer. OfferLocal checks the job context, so
	// metadata from a superseded worker cannot replace the new offer.
	f.mu.Lock()
	frames, err := f.manager.OfferLocal(job.ctx, offer, clipboardwire.MaxFileOfferTTL, snapshot.ReadRange)
	f.mu.Unlock()
	if err != nil {
		return
	}
	for _, frame := range frames {
		if !current() || f.send(job.ctx, frame) != nil {
			f.mu.Lock()
			if job.ctx.Err() == nil {
				f.cancelLocalLocked()
			}
			f.mu.Unlock()
			return
		}
	}
}

func recordFileCancel(c clipboardwire.FileContentPullCancel) {
	diag.Record(diag.Event{Stage: diag.StreamRangeCancel, Operation: c.OfferID.UpdateID,
		GrantRev: c.OfferID.Generation, RequestID: c.RequestID, FileIndex: c.FileIndex,
		Offset: uint64(c.Offset), Expected: c.Length, Cause: uint16(c.Code)})
}

func (f *delayedFiles) sendFrame(ctx context.Context, m clipboardwire.FileFrame) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !f.allowed() {
		return winclipboard.ErrPaused
	}
	b, err := clipboardwire.EncodeFileFrame(m)
	if err != nil {
		return err
	}
	if c, ok := m.(clipboardwire.FileContentPullCancel); ok {
		recordFileCancel(c)
	}
	return f.send(ctx, b)
}

func (d *delayedClipboard) pushFile(b []byte) error {
	f := d.files
	if !f.allowed() {
		f.disable()
		return winclipboard.ErrPaused
	}
	if clipboardwire.Opcode(b[1]) == clipboardwire.OpFileOffer {
		w := d.delayedWatcher.(fileWatcher)
		seq := w.FileSequence()
		offer, err := f.receiveOffer(b, seq)
		if err != nil || offer == nil {
			return err
		}
		return d.enqueue(clipboardPublication{clipboardwire.Message{Opcode: clipboardwire.OpFileOffer, Ref: offer.OfferID}, seq})
	}
	if clipboardwire.Opcode(b[1]) == clipboardwire.OpFileRevoke {
		// Whole-group revocation is independent of lazy file negotiation.
		// The manager rejects it unless both endpoints explicitly opted in.
		v, err := clipboardwire.DecodeFileRevoke(b)
		if err != nil {
			return err
		}
		return f.manager.ApplyFileRevoke(v)
	}
	frame, err := clipboardwire.DecodeFileFrame(b)
	if err != nil {
		return err
	}
	switch v := frame.(type) {
	case clipboardwire.FileContentPullReq:
		if _, err = f.manager.StartSend(v, f.sendFrame); err != nil {
			code := clipboardwire.FileErrorCode(err)
			return f.sendFrame(d.ctx, clipboardwire.FileContentPullCancel{FileContentPullReq: v, Code: code})
		}
		return nil
	case clipboardwire.FileContentPullCancel:
		recordFileCancel(v)
		if f.manager.CancelSend(v) {
			return nil
		}
	}
	return f.client.Push(frame)
}

func (f *delayedFiles) receiveOffer(b []byte, seq uint32) (*clipboardwire.FileOffer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(b) >= clipboardwire.HeaderSize && [16]byte(b[4:20]) == f.origin {
		return nil, winclipboard.ErrNoUpdate
	}
	// PushRemoteOffer advances the watermark on the first valid fragment.
	// It cancels an older candidate, never the lease being pasted.
	o, err := f.manager.PushRemoteOffer(f.ctx, b, clipboardwire.MaxFileOfferTTL, &f.client, nil)
	if err != nil {
		return nil, err
	}
	if clipboardwire.StartsFileOffer(b) {
		f.sequence = seq
		f.candidate = clipboardwire.Ref{}
	}
	if seq == 0 || seq != f.sequence {
		f.sequence = 0
		if o != nil {
			f.manager.RevokeRemote(o.OfferID)
		}
		return nil, winclipboard.ErrNoUpdate
	}
	if o != nil {
		f.candidate = o.OfferID
	}
	return o, nil
}
