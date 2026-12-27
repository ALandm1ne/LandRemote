package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"landremote/internal/clipboardwire"
	"landremote/internal/winclipboard"
)

// The same endpoint runs in the controller, a standard user host or the
// Medium IL agent. A privileged parent only forwards bounded wire frames.
type delayedWatcher interface {
	sessionWatcher
	InstallRemoteOffer(clipboardwire.Message) error
	SnapshotSender(clipboardwire.Message) (*clipboardwire.ChunkSender, error)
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
}

func openEndpoint(parent context.Context, watch clipboardWatch, opts winclipboard.Options, v2 bool, send clipboardSend) (sessionWatcher, error) {
	if !v2 {
		return watch(opts)
	}
	ctx, stop := context.WithCancel(parent)
	d := &delayedClipboard{ctx: ctx, stop: stop, send: send}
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
	in, out := d.incoming, d.outgoing
	d.incoming, d.outgoing = nil, nil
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

func (d *delayedClipboard) control(m clipboardwire.Message) error {
	b, err := clipboardwire.EncodeV2(m)
	if err != nil {
		return err
	}
	return d.send(d.ctx, b)
}
func (d *delayedClipboard) offer(m clipboardwire.Message) {
	d.mu.Lock()
	current := d.local.Ref == m.Ref
	d.mu.Unlock()
	if !current {
		return
	}
	_ = d.control(m)
}
func (d *delayedClipboard) reject(m clipboardwire.Message, op clipboardwire.Opcode, code clipboardwire.Code) {
	m.Opcode, m.Code = op, code
	_ = d.control(m)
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
	d.mu.Lock()
	offer := d.remote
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
	if err := d.control(m); err != nil {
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
	if err = d.control(ack); err != nil {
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
		d.mu.Lock()
		old := d.remote
		d.mu.Unlock()
		if m.Origin == old.Origin && m.Generation == old.Generation && m.UpdateID <= old.UpdateID {
			return nil, winclipboard.ErrNoUpdate
		}
		if d.files != nil {
			d.files.revoke()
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
		if d.local.Ref != m.Ref || d.local.Format&m.Format == 0 {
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
	if d.control(sender.Begin()) != nil {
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
	reported   atomic.Uint32

	// Only metadata and lease swaps run under mu. Never hold it across
	// filesystem, listener, pipe or data channel waits.
	mu        sync.Mutex
	cancel    context.CancelFunc
	assembler clipboardwire.FileOfferAssembler
	sequence  uint32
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

func (f *delayedFiles) revokeLocked() {
	if f.cancel != nil {
		f.cancel()
		f.cancel = nil
	}
	f.assembler.Reset()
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
	ctx, cancel := context.WithCancel(f.ctx)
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
	current := func() bool { return f.allowed() && (job.content.FileCurrent == nil || job.content.FileCurrent()) }
	offer, read, err := job.content.LocalFileOffer(job.ctx, job.id, current)
	if err != nil || !current() {
		return
	}
	// Serialize with receiveOffer. OfferLocal checks the job context, so
	// metadata from a superseded worker cannot replace the new offer.
	f.mu.Lock()
	frames, err := f.manager.OfferLocal(job.ctx, offer, clipboardwire.MaxFileOfferTTL, read)
	f.mu.Unlock()
	if err != nil {
		return
	}
	for _, frame := range frames {
		if job.ctx.Err() != nil || !current() || f.send(job.ctx, frame) != nil {
			f.mu.Lock()
			if job.ctx.Err() == nil {
				f.revokeLocked()
			}
			f.mu.Unlock()
			return
		}
	}
}

// One diagnostic per direction and code per watcher. Do not print paths,
// raw errors, peer identifiers, or clipboard contents.
func (f *delayedFiles) reportCancel(c clipboardwire.FileContentPullCancel, incoming bool) {
	bit := uint32(1) << c.Code
	if incoming {
		bit <<= 8
	}
	if f.reported.Or(bit)&bit == 0 {
		fmt.Fprintf(os.Stderr, "clipboard file cancel incoming=%t code=%d fileIndex=%d offset=%d\n", incoming, c.Code, c.FileIndex, c.Offset)
	}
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
		f.reportCancel(c, false)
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
		if err := w.InstallRemoteFiles(f.manager, offer.OfferID, seq); err != nil {
			f.manager.RevokeRemote(offer.OfferID)
			return err
		}
		f.mu.Lock()
		err = f.manager.CommitRemote(offer.OfferID)
		if err == nil && f.cancel != nil {
			f.cancel()
			f.cancel = nil
		}
		f.mu.Unlock()
		if err == nil {
			d.clearOffers()
		}
		return err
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
		f.reportCancel(v, true)
		if f.manager.CancelSend(v) {
			return nil
		}
	}
	return f.client.Push(frame)
}

func (f *delayedFiles) receiveOffer(b []byte, seq uint32) (*clipboardwire.FileOffer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if clipboardwire.StartsFileOffer(b) {
		f.assembler.Reset()
		f.sequence = seq
	}
	if seq == 0 || seq != f.sequence {
		f.assembler.Reset()
		return nil, winclipboard.ErrNoUpdate
	}
	o, err := f.assembler.Push(b)
	if err != nil || o == nil {
		return nil, err
	}
	if o.OfferID.Origin == f.origin || !f.allowed() {
		return nil, winclipboard.ErrPaused
	}
	if err := f.manager.StageRemote(f.ctx, *o, clipboardwire.MaxFileOfferTTL, &f.client, nil); err != nil {
		return nil, err
	}
	return o, nil
}
