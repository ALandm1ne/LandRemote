package winclipboard

import (
	"errors"
	"slices"
	"sync"
	"sync/atomic"

	"landremote/internal/clipboardwire"
)

var (
	ErrUnsupported = errors.New("clipboard unavailable")
	ErrPaused      = clipboardwire.ErrClipboardDenied
	ErrNoUpdate    = errors.New("no new clipboard content")
)

// LocalPaths stay on this endpoint. Only Item may be serialized.
type Content struct {
	Item       clipboardwire.Item
	LocalPaths []string `json:"-"`
	// FileCurrent checks the clipboard sequence even before the listener
	// processes a replacement notification. Only used for lazy HDROP.
	FileCurrent func() bool `json:"-"`
	fileOwner   uintptr
	identity    *fileCopyIdentity
	hasText     bool // additional text representation of a v2 image copy
	// Compare while the clipboard is open, before EmptyClipboard.
	expectedSeq uint32
}

type clipboardOps interface {
	sequence() uint32
	read(func() bool) (Content, uint32, error)
	write(Content, func() bool) (uint32, error)
}

type Options struct {
	Origin string
	// Allowed must fail closed on unknown/switching desktops. SetPaused must
	// also be called on transitions, including when there is no clipboard traffic.
	Allowed func() bool
	// OnChange is synchronous with the gate. Keep it short and do not reenter Watcher.
	OnChange func(Content)
	// AllowedKind gates reads before GetClipboardData and gates publication.
	// Nil retains v1's all-formats behavior. Gates must be concurrency safe.
	AllowedKind func(clipboardwire.Kind) bool
	// OnOffer replaces OnChange for v2 text/images. Files stay on OnChange.
	// Set a nonzero session generation. OriginID defaults to SHA256(Origin)[:16].
	OriginID   [16]byte
	Generation uint64
	OnOffer    OfferCallback
	Render     RenderHandler
	// Commit callbacks run under the watcher lock. Only swap references
	// and detach old work here. The returned cleanup runs after unlock.
	// A local file copy clears the local text/image offer with a zero Message.
	CommitLocalOffer  func(clipboardwire.Message) func()
	CommitRemoteOffer func(clipboardwire.Message) func()
	// LazyFiles keeps HDROP paths in this process. InvalidateFiles runs
	// even when the replacement is empty or an unsupported format.
	LazyFiles       bool
	InvalidateFiles func()
	// LocalFileCopy marks a copy before asynchronous metadata enumeration.
	LocalFileCopy func()
}

type Watcher struct {
	mu               sync.Mutex
	opts             Options
	ops              clipboardOps
	paused           atomic.Bool
	closing          atomic.Bool
	render           renderer
	snapshot         *snapshot
	assemblySeq      uint32
	listening        bool
	transitionErr    error
	blocked, closed  bool
	localFiles       *fileCopyIdentity
	lastSeq          uint32
	next             uint64
	echo             clipboardwire.EchoFilter
	assembly         clipboardwire.Reassembler
	pending          *clipboardwire.Item
	pendingSeq       uint32
	stop             func() error
	publicationMu    sync.Mutex
	publicationEpoch uint64
	transition       atomic.Uint64
	publishedManager *DelayedFileOfferManager
	publishedID      clipboardwire.Ref
	installFiles     func(*DelayedFileOfferManager, clipboardwire.Ref, uint32, uint64, uint64) (InstallResult, error)
	runSTA           func(func(func() bool)) error
	expireFiles      func()
	ownsFiles        func() bool
	fileInstalls     chan func()
	closeMu          sync.Mutex
}

func (w *Watcher) allowed() bool {
	return !w.closed && !w.closing.Load() && !w.paused.Load() && w.opts.Allowed != nil && w.opts.Allowed()
}

func (w *Watcher) retireLocalFiles() {
	if id := w.localFiles; id != nil {
		id.retire(nil, clipboardwire.RevokeReplaced)
		w.localFiles = nil
	}
}

func (w *Watcher) reset() {
	w.retireLocalFiles()
	w.assembly.Reset()
	w.assemblySeq = 0
	w.pending = nil
	w.dropSnapshot()
}

func (w *Watcher) gate() bool {
	ops, native := w.ops.(delayedOps)
	if !w.allowed() {
		w.transition.Add(1)
		w.retirePublished()
		w.blocked = true
		if w.localFiles != nil {
			w.localFiles.retire(nil, clipboardwire.RevokePolicy)
			w.localFiles.invalidateLocked(w)
		}
		w.reset()
		if native && w.listening {
			w.transitionErr = ops.listen(false)
			w.listening = w.transitionErr != nil
		}
		if !w.closing.Load() && w.destroyOffer() && native {
			w.transitionErr = errors.Join(w.transitionErr, ops.discard())
		}
		return false
	}
	if native && !w.listening {
		w.transitionErr = ops.listen(true)
		if w.transitionErr != nil {
			w.blocked = true
			return false
		}
		w.listening = true
		w.blocked = true
	}
	if w.blocked {
		w.lastSeq = w.ops.sequence()
		w.blocked = false
		w.reset()
	}
	return true
}

func (w *Watcher) SetPaused(p bool) {
	_ = w.SetSuspended(p)
}

func (w *Watcher) cancelRender() {
	w.render.mu.Lock()
	if w.render.cancel != nil {
		w.render.cancel()
	}
	w.render.mu.Unlock()
}

func (w *Watcher) SetSuspended(p bool) error {
	if p {
		// Interrupt a clipboard open retry or a read already holding mu.
		w.transition.Add(1)
		w.paused.Store(true)
		w.cancelRender()
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.paused.Store(p)
	w.transitionErr = nil
	w.gate()
	return w.transitionErr
}

func (w *Watcher) ResetBaseline() {
	w.transition.Add(1)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.reset()
	if w.gate() {
		w.lastSeq = w.ops.sequence()
	}
}

func (w *Watcher) read() (Content, error) {
	if !w.gate() {
		return Content{}, ErrPaused
	}
	seq := w.ops.sequence()
	if w.localFiles != nil && (seq == 0 || w.lastSeq != seq) {
		id := w.localFiles
		w.mu.Unlock()
		accepted := id.current(w)
		w.mu.Lock()
		if w.localFiles != id || !w.allowed() {
			return Content{}, ErrNoUpdate
		}
		if accepted != 0 {
			w.lastSeq = accepted
			return Content{}, ErrNoUpdate
		}
		id.invalidateLocked(w)
		w.localFiles = nil
		seq = w.ops.sequence()
	} else if (w.publishedManager != nil || w.opts.InvalidateFiles != nil) && (seq == 0 || w.lastSeq != seq) {
		// OLE can materialize a format without transferring ownership.
		if w.ownsFiles != nil && w.ownsFiles() {
			w.lastSeq = seq
			return Content{}, ErrNoUpdate
		}
		w.retirePublished()
		if w.opts.InvalidateFiles != nil {
			w.opts.InvalidateFiles()
		}
	}
	if w.snapshot != nil && w.snapshot.seq != seq {
		w.dropSnapshot()
	}
	if seq == 0 || w.lastSeq == 0 {
		// Zero means the sequence was unavailable. Establish a fresh baseline
		// before accepting local changes after a desktop transition.
		w.lastSeq = seq
		return Content{}, ErrNoUpdate
	}
	if w.lastSeq == seq {
		return Content{}, ErrNoUpdate
	}
	c, seq, e := w.ops.read(w.allowed)
	if !w.gate() {
		return Content{}, ErrPaused
	}
	if e != nil {
		return Content{}, e
	}
	if seq == 0 || seq == w.lastSeq {
		return Content{}, ErrNoUpdate
	}
	if !w.permit(c.Item.Kind) {
		return Content{}, ErrPaused
	}
	if w.opts.LazyFiles && c.Item.Kind == clipboardwire.KindFileList {
		// The legacy digest requires a flat v1 file list. Lazy offers
		// validate and hash the complete descriptor group separately.
		id := &fileCopyIdentity{watcher: w, generation: w.next + 1, seq: seq, owner: c.fileOwner, paths: slices.Clone(c.LocalPaths)}
		w.localFiles, c.identity = id, id
		c.FileCurrent = id.compatibleGate
	} else if w.opts.OnOffer == nil || c.Item.Kind == clipboardwire.KindFileList {
		sum, err := clipboardwire.Digest(c.Item)
		if err != nil {
			return Content{}, err
		}
		c.Item.SHA256 = sum
	}
	w.lastSeq = seq
	if w.echo.Suppress(c.Item, seq) {
		return Content{}, ErrNoUpdate
	}
	if !w.gate() {
		return Content{}, ErrPaused
	}
	w.pending = nil
	w.next++
	c.Item.UpdateID = w.next
	c.Item.Origin = w.opts.Origin
	if w.opts.OnOffer != nil && c.Item.Kind != clipboardwire.KindFileList {
		s, err := w.freeze(c, seq)
		if err != nil {
			return Content{}, err
		}
		if !w.gate() || !w.permitFormat(s.offer.Format) || w.ops.sequence() != seq {
			s.revoke()
			return Content{}, ErrNoUpdate
		}
		w.dropSnapshot()
		w.snapshot = s
	}
	return c, nil
}

func (w *Watcher) FileSequence() uint32 { return w.ops.sequence() }

// InstallRemoteFiles publishes a complete offer on the listener's STA.
// A local copy during reassembly or while waiting for the STA wins.
func (w *Watcher) InstallRemoteFiles(m *DelayedFileOfferManager, id clipboardwire.Ref, expected uint32) error {
	result, err := w.InstallRemoteFilesResult(m, id, expected)
	if result.Outcome == InstallSuppressed && err == nil {
		return ErrNoUpdate
	}
	return err
}

// Read consumes a fresh, authorized user copy.
func (w *Watcher) Read() (Content, error) {
	w.publicationMu.Lock()
	defer w.publicationMu.Unlock()
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.read()
}

func (w *Watcher) notify() {
	w.publicationMu.Lock()
	var cleanup func()
	var offer clipboardwire.Message
	w.mu.Lock()
	defer func() {
		w.mu.Unlock()
		w.publicationMu.Unlock()
		if cleanup != nil {
			cleanup()
		}
		// The single notification worker keeps local offers in order.
		if offer.Opcode == clipboardwire.OpOffer {
			w.opts.OnOffer(offer)
		}
	}()
	if !w.gate() || (w.opts.OnChange == nil && w.opts.OnOffer == nil) {
		return
	}
	c, e := w.read()
	if e == nil && w.gate() {
		if w.opts.OnOffer != nil && w.snapshot != nil {
			offer = w.snapshot.offer
		}
		if w.opts.CommitLocalOffer != nil {
			cleanup = w.opts.CommitLocalOffer(offer)
		}
		if offer.Opcode != clipboardwire.OpOffer && w.opts.OnChange != nil {
			w.opts.OnChange(c)
		}
	}
}

func (w *Watcher) write(c Content) error {
	if !w.gate() || !w.permit(c.Item.Kind) {
		return ErrPaused
	}
	if c.Item.Origin == "" || c.Item.UpdateID == 0 {
		return errors.New("missing clipboard origin or update ID")
	}
	if c.Item.Origin == w.opts.Origin {
		return nil
	}
	sum, e := clipboardwire.Digest(c.Item)
	if e != nil {
		return e
	}
	if c.Item.SHA256 != ([32]byte{}) && sum != c.Item.SHA256 {
		return errors.New("clipboard digest mismatch")
	}
	c.Item.SHA256 = sum
	// Hash-only suppression is for local observation. New remote IDs may
	// deliberately restore content that the user has since replaced.
	if w.echo.Suppress(clipboardwire.Item{Origin: c.Item.Origin, UpdateID: c.Item.UpdateID}, 0) {
		return nil
	}
	if c.expectedSeq == 0 || c.expectedSeq != w.ops.sequence() {
		return ErrNoUpdate
	}
	seq, e := w.ops.write(c, func() bool { return w.allowed() && w.permit(c.Item.Kind) })
	if seq != 0 {
		w.lastSeq = seq
	}
	if e == nil {
		w.retirePublished()
		w.retireLocalFiles()
		w.echo.Record(c.Item, seq)
		w.pending = nil
		w.dropSnapshot()
	}
	if !w.gate() {
		return ErrPaused
	}
	return e
}

func (w *Watcher) Write(c Content) error {
	w.publicationMu.Lock()
	defer w.publicationMu.Unlock()
	c.expectedSeq = w.ops.sequence()
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.write(c)
}

// Push applies complete text/image updates. File announcements are returned for
// local transfer staging. Pass the result to WriteStaged after transfer.
func (w *Watcher) Push(b []byte) (*clipboardwire.Item, error) {
	w.publicationMu.Lock()
	defer w.publicationMu.Unlock()
	expected := w.ops.sequence()
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.gate() {
		return nil, ErrPaused
	}
	if len(b) >= 2 && !w.permit(clipboardwire.Kind(b[1])) {
		w.assembly.Reset()
		w.assemblySeq = 0
		return nil, ErrPaused
	}
	if w.assemblySeq == 0 {
		if expected == 0 {
			return nil, ErrNoUpdate
		}
		w.assemblySeq = expected
	}
	i, e := w.assembly.Push(b)
	expected = w.assemblySeq
	if i != nil || e != nil {
		w.assemblySeq = 0
	}
	if i == nil || e != nil {
		return nil, e
	}
	if !w.gate() {
		return nil, ErrPaused
	}
	if i.Origin == w.opts.Origin || w.echo.Suppress(clipboardwire.Item{Origin: i.Origin, UpdateID: i.UpdateID}, 0) {
		return nil, nil
	}
	if p := w.pending; p != nil && p.Origin == i.Origin && p.UpdateID >= i.UpdateID {
		return nil, nil
	}
	w.pending = nil
	if w.ops.sequence() != expected {
		return nil, ErrNoUpdate
	}
	if i.Kind == clipboardwire.KindFileList {
		w.pending = &clipboardwire.Item{Origin: i.Origin, UpdateID: i.UpdateID, SHA256: i.SHA256}
		w.pendingSeq = expected
		return i, nil
	}
	return nil, w.write(Content{Item: *i, expectedSeq: expected})
}

// WriteStaged publishes transferred local paths only while their original file
// announcement is current. A desktop transition invalidates outstanding staging.
func (w *Watcher) WriteStaged(i clipboardwire.Item, localPaths []string) error {
	w.publicationMu.Lock()
	defer w.publicationMu.Unlock()
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.gate() {
		return ErrPaused
	}
	p := w.pending
	if p == nil || i.Kind != clipboardwire.KindFileList || p.Origin != i.Origin || p.UpdateID != i.UpdateID || p.SHA256 != i.SHA256 {
		return ErrNoUpdate
	}
	if w.pendingSeq == 0 || w.ops.sequence() != w.pendingSeq {
		w.pending = nil
		return ErrNoUpdate
	}
	return w.write(Content{Item: i, LocalPaths: localPaths, expectedSeq: w.pendingSeq})
}

func (w *Watcher) Close() error {
	w.closeMu.Lock()
	defer w.closeMu.Unlock()
	if !w.closing.Swap(true) {
		w.cancelRender()
		w.mu.Lock()
		w.closed = true
		w.retirePublished()
		w.reset()
		w.mu.Unlock()
	}
	if w.stop != nil {
		if err := w.stop(); err != nil {
			return err // Keep the stop hook available for another Close.
		}
		w.stop = nil
	}
	w.destroyOffer()
	return nil
}
