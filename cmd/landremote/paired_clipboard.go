package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"
	"landremote/internal/clipboardwire"
	"landremote/internal/transfer"
	"landremote/internal/winclipboard"
	"landremote/internal/wintransfer"
)

type sessionWatcher interface {
	SetPaused(bool)
	Push([]byte) (*clipboardwire.Item, error)
	WriteStaged(clipboardwire.Item, []string) error
	Close() error
}
type sharingBackend struct {
	interactiveStation func() bool
	desktopState       func() string
	watch              clipboardWatch
	native             bool
	fileProfile        func() (string, error)
	legacy             bool
	storage            func() (transfer.FileStore, func(func() error) error, func() error, error)
}

func nativeSharing() *sharingBackend {
	return &sharingBackend{
		interactiveStation: interactiveWindowStation,
		desktopState:       residentDesktopState,
		native:             true,
		storage: func() (transfer.FileStore, func(func() error) error, func() error, error) {
			u, e := wintransfer.NewUserContext()
			if e != nil {
				return nil, nil, nil, e
			}
			return wintransfer.Store{User: u}, func(fn func() error) error { return wintransfer.WithUserImpersonation(u, fn) }, u.Close, nil
		}}
}

func (b *sharingBackend) clipboardVersion(enabled bool) uint8 {
	if enabled && b != nil && !b.legacy {
		return clipboardwire.Version2
	}
	return 0
}

const fileTransferVersionV2 = 2

func (b *sharingBackend) fileTransferVersion(enabled bool) int {
	if enabled && b != nil && !b.legacy && newTransferV2Session != nil {
		return fileTransferVersionV2
	}
	return 0
}

type fileManagerTask struct {
	ID               string                  `json:"id"`
	Direction        string                  `json:"direction"`
	FileName         string                  `json:"fileName"`
	LocalPath        string                  `json:"localPath"`
	RemotePath       string                  `json:"remotePath"`
	ConflictPolicy   transfer.ConflictPolicy `json:"conflictPolicy"`
	State            string                  `json:"state"`
	BytesTotal       int64                   `json:"bytesTotal"`
	BytesTransferred int64                   `json:"bytesTransferred"`
	BytesPerSecond   int64                   `json:"bytesPerSecond"`
	ResolvedPath     string                  `json:"resolvedPath,omitempty"`
	Error            string                  `json:"error,omitempty"`

	id         uint64
	checkpoint transfer.ResumeQuery
	discard    bool
}

// Windows registers the file manager alongside the existing sharing channels.
type fileManagerSession interface {
	ready() bool
	close()
	dir(context.Context, transfer.DirRequest) (transfer.DirResponse, error)
	enqueue(string, []string, string, transfer.ConflictPolicy) error
	taskAction(uint64, string) error
	snapshot() []fileManagerTask
	clearTasks()
}

var newTransferV2Session func(*sharingEpoch, *webrtc.DataChannel) fileManagerSession

func (s *sharingEpoch) closeTransferV2() {
	s.mu.Lock()
	v := s.transferV2
	s.fileV2DC = nil
	s.mu.Unlock()
	if v != nil {
		v.close()
	}
}

func (s *sharingEpoch) fileManager() fileManagerSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.transferV2
}

func (s *sharingEpoch) fileManagerReady() bool {
	v := s.fileManager()
	return v != nil && v.ready()
}

func (s *sharingEpoch) fileManagerDir(ctx context.Context, q transfer.DirRequest) (transfer.DirResponse, error) {
	if v := s.fileManager(); v != nil {
		return v.dir(ctx, q)
	}
	return transfer.DirResponse{}, transfer.ErrPermissionDenied
}

func (s *sharingEpoch) enqueueFileManager(direction string, paths []string, dest string, policy transfer.ConflictPolicy) error {
	if v := s.fileManager(); v != nil {
		return v.enqueue(direction, paths, dest, policy)
	}
	return transfer.ErrPermissionDenied
}

func (s *sharingEpoch) fileManagerTaskAction(id uint64, action string) error {
	if v := s.fileManager(); v != nil {
		return v.taskAction(id, action)
	}
	return transfer.ErrPermissionDenied
}

func (s *sharingEpoch) fileManagerTasks() []fileManagerTask {
	if v := s.fileManager(); v != nil {
		return v.snapshot()
	}
	return nil
}

func (s *sharingEpoch) clearFileManagerTasks() {
	if v := s.fileManager(); v != nil {
		v.clearTasks()
	}
}

type sharingGrant struct {
	peerFeatures
	reason              string
	desktop             uint64
	prefs, fileRevision uint64
	remote              uint64
	hostPolicy          *bool
}
type clipFrame struct {
	data  []byte
	grant sharingGrant
}
type clipboardDelivery struct {
	clipFrame
	observedCopy uint64
}
type localCopy struct {
	winclipboard.Content
	grant sharingGrant
}
type stagedCopy struct {
	id    uint64
	files []transfer.OfferFile
	paths []string
	grant sharingGrant
}
type clipAnnouncement struct {
	item  clipboardwire.Item
	grant sharingGrant
}
type sharingEpoch struct {
	ctx     context.Context
	stop    context.CancelFunc
	backend *sharingBackend
	prefs   *peerPreferences
	// Zero denies access. A host desktop change invalidates queued work even
	// if the user returns to the same desktop before a worker next runs.
	desktop                      func() uint64
	clipboard, files, controller bool
	v2, lazyFiles                bool
	filesV2                      bool
	fileV2DC                     *webrtc.DataChannel
	transferV2                   fileManagerSession
	hostDir                      string
	hostPolicyMu                 sync.Mutex
	hostPolicy                   atomic.Pointer[bool]
	unavailable                  atomic.Bool
	low                          chan struct{}
	sendMu                       sync.Mutex
	bulkMu                       sync.Mutex
	batch                        uint64
	onClipboardChange            func()
	active                       atomic.Bool
	mu                           sync.Mutex
	closed                       bool
	stopOnce                     sync.Once
	closeOnce                    sync.Once
	workers                      sync.WaitGroup
	clipDC, fileDC               *webrtc.DataChannel
	sender                       *transfer.Sender
	receiver                     *transfer.Receiver
	cancelReceive                atomic.Uint64
	checkReceive                 chan struct{}
	next                         uint64
	latestID                     uint64
	sendStatus                   transfer.Progress
	storageMu                    sync.Mutex
	store                        transfer.FileStore
	asUser                       func(func() error) error
	closeStore                   func() error
	applied                      atomic.Pointer[sharingGrant]
	localPolicy                  atomic.Pointer[clipboardPolicy]
	remotePolicy                 atomic.Pointer[clipboardPolicy]
	policyChanged                chan struct{}
	clips                        chan clipboardDelivery
	copies                       chan localCopy
	incoming                     chan clipFrame
	staged                       chan stagedCopy
	currentOffer                 transfer.Offer // receiver worker only
	localGeometry                func() dropGeometry
	remoteGeometry               atomic.Pointer[dropGeometry]
	sending                      atomic.Pointer[sendWindow]
	viewerRequests               chan viewerFileRequest
	latestCopy                   atomic.Uint64
	autoFiles                    chan localCopy
}

func newSharingEpoch(parent context.Context, b *sharingBackend, p *peerPreferences, desktop func() uint64, clip, files, controller bool) *sharingEpoch {
	p.refresh()
	ctx, stop := context.WithCancel(parent)
	return &sharingEpoch{ctx: ctx, stop: stop, backend: b, prefs: p, desktop: desktop, clipboard: clip, files: files, controller: controller, low: make(chan struct{}, 1),
		checkReceive: make(chan struct{}, 1), viewerRequests: make(chan viewerFileRequest, 1), autoFiles: make(chan localCopy, 1), policyChanged: make(chan struct{}, 1), clips: make(chan clipboardDelivery, 256), copies: make(chan localCopy, 2), incoming: make(chan clipFrame, 256), staged: make(chan stagedCopy, 2)}
}
func (s *sharingEpoch) grant() sharingGrant {
	if s.ctx.Err() != nil || !s.active.Load() {
		return sharingGrant{}
	}
	prefs := s.prefs.current.Load()
	v := prefs.features
	d := s.desktop()
	if d == 0 {
		return sharingGrant{reason: "secure_desktop"}
	}
	v.Files = v.Files && s.files
	v.Clipboard = v.Clipboard && s.clipboard
	hostPolicy := s.hostPolicy.Load()
	var reason string
	switch {
	case !s.clipboard || s.unavailable.Load():
		reason = "unavailable"
	case !v.Clipboard:
		reason = "disabled_local"
	case hostPolicy != nil && !*hostPolicy:
		reason = "host_policy_disabled"
	}
	v.Clipboard = reason == ""
	return sharingGrant{peerFeatures: v, hostPolicy: hostPolicy, reason: reason, desktop: d, prefs: prefs.revision, fileRevision: prefs.fileRevision}
}

// Policy and batch markers share the ordered clipboard stream. A batch
// copied before a pause cannot become current merely by arriving after resume.
type clipboardPolicy struct {
	Generation uint64 `json:"generation,omitempty"`
	Batch      uint64 `json:"batch,omitempty"`
	Clipboard  bool   `json:"clipboard,omitempty"`
	Files      bool   `json:"files,omitempty"`
	Reason     string `json:"reason,omitempty"`
	grant      sharingGrant
}

func (s *sharingEpoch) clipboardGrant() sharingGrant {
	g := s.grant()
	p := s.remotePolicy.Load()
	if p == nil {
		return sharingGrant{}
	}
	g.remote = p.Generation
	g.Clipboard = g.Clipboard && p.Clipboard
	g.Files = g.Files && p.Files && !s.unavailable.Load()
	return g
}
func (s *sharingEpoch) publishPolicy(g sharingGrant) {
	if !s.clipboard {
		return
	}
	p := s.localPolicy.Load()
	if p != nil && p.grant == g {
		return
	}
	s.mu.Lock()
	d := s.clipDC
	s.mu.Unlock()
	if d == nil || d.ReadyState() != webrtc.DataChannelStateOpen {
		return
	}
	generation := uint64(1)
	if p != nil {
		generation = p.Generation + 1
	}
	next := &clipboardPolicy{Generation: generation, Clipboard: g.Clipboard, Files: g.Files && !s.unavailable.Load(), Reason: g.reason, grant: g}
	b, _ := json.Marshal(next)
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	s.localPolicy.Store(next)
	if d.SendText(string(b)) != nil {
		s.stop()
	}
}

// Keep v2 file records distinct from v1 staging metadata on both the
// ordered channel and the agent IPC boundary. Never accept this internal
// classification as a v1 content kind.
const kindLazyFile clipboardwire.Kind = 0xff

func (g sharingGrant) permits(k clipboardwire.Kind) bool {
	if k == kindLazyFile {
		return g.Clipboard && g.Files && g.reason == ""
	}
	if k == clipboardwire.KindFileList {
		return g.Files
	}
	return g.Clipboard && (k == clipboardwire.KindText || k == clipboardwire.KindImagePNG)
}
func (s *sharingEpoch) clipAllowed(g sharingGrant, k clipboardwire.Kind) bool {
	a := s.applied.Load()
	return a != nil && *a == g && g.permits(k) && s.clipboardGrant() == g
}

// Bridge writes synchronously invalidate grants in this process. Polling
// remains necessary for service workers and edits by another process.
var hostClipboardEpochs sync.Map // *sharingEpoch -> struct{}

func (s *sharingEpoch) refreshHostPolicy() {
	if s.controller || s.hostDir == "" {
		return
	}
	// Serialize with the poll so a stale read cannot undo a revocation.
	s.hostPolicyMu.Lock()
	defer s.hostPolicyMu.Unlock()
	allowed, _ := readHostClipboardAllowed(s.hostDir)
	if old := s.hostPolicy.Load(); old != nil && *old == allowed {
		return
	}
	// Pointer identity invalidates queued copies even across a fast off/on.
	s.hostPolicy.Store(&allowed)
	select {
	case s.policyChanged <- struct{}{}:
	default:
	}
}

func (s *sharingEpoch) activate() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.ctx.Err() != nil || s.active.Load() {
		return
	}
	if !s.controller && s.hostDir != "" {
		hostClipboardEpochs.Store(s, struct{}{})
		s.refreshHostPolicy()
	}
	s.active.Store(true)
	s.workers.Add(1)
	go func() { defer s.workers.Done(); s.runClipboard() }()
	if s.controller && s.files {
		s.workers.Add(1)
		go func() { defer s.workers.Done(); s.runViewerFiles() }()
	}
	s.workers.Add(1)
	go func() {
		defer s.workers.Done()
		for {
			select {
			case <-s.ctx.Done():
				return
			case c := <-s.copies:
				if s.clipAllowed(c.grant, c.Item.Kind) {
					s.exportCopy(c)
				}
			}
		}
	}()
}

// A DataChannel close notification must not wait on a worker that may still
// be inside Send. The peer owner joins those workers after closing transport.
func (s *sharingEpoch) beginStop() {
	s.stopOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.active.Store(false)
		sender := s.sender
		s.mu.Unlock()
		hostClipboardEpochs.Delete(s)
		s.stop()
		if sender != nil {
			sender.Cancel()
		}
		s.wakeReceiver()
		s.closeTransferV2()
	})
}

func (s *sharingEpoch) finishClose() {
	s.beginStop()
	s.closeOnce.Do(func() {
		s.workers.Wait()
		if s.closeStore != nil {
			_ = s.closeStore()
		}
	})
}

func (s *sharingEpoch) close() {
	s.beginStop()
	s.finishClose()
}

func (s *sharingEpoch) closeWithPeer(closePeer func()) {
	s.beginStop()
	closePeer()
	s.finishClose()
}

func (s *sharingEpoch) bind(d *webrtc.DataChannel) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.ctx.Err() != nil || !d.Ordered() || d.MaxRetransmits() != nil || d.MaxPacketLifeTime() != nil {
		return false
	}
	switch d.Label() {
	case clipboardwire.ChannelLabel:
		if !s.clipboard || s.clipDC != nil {
			return false
		}
		s.clipDC = d
		d.SetBufferedAmountLowThreshold(64 << 10)
		d.OnBufferedAmountLow(func() {
			select {
			case s.low <- struct{}{}:
			default:
			}
		})
		var batch uint64 // ordered receive callback only
		d.OnMessage(func(m webrtc.DataChannelMessage) {
			if m.IsString {
				var p clipboardPolicy
				if len(m.Data) > 192 || json.Unmarshal(m.Data, &p) != nil {
					return
				}
				if p.Generation != 0 {
					if old := s.remotePolicy.Load(); old != nil && old.Generation >= p.Generation {
						return
					}
					s.remotePolicy.Store(&p)
					select {
					case s.policyChanged <- struct{}{}:
					default:
					}
				} else {
					batch = p.Batch
				}
				return
			}
			observed := s.latestCopy.Load()
			local := s.localPolicy.Load()
			if local == nil || local.Generation != batch || local.grant != s.grant() {
				return
			}
			if len(m.Data) < 2 || len(m.Data) > clipboardwire.MaxWireMessageBytes {
				return
			}
			g := s.clipboardGrant()
			if !g.permits(s.frameKind(m.Data)) {
				return
			}
			select {
			case s.clips <- clipboardDelivery{clipFrame{m.Data, g}, observed}:
			case <-s.ctx.Done():
			}
		})
	case transfer.ChannelLabel:
		if !s.files || s.fileDC != nil {
			return false
		}
		s.bindTransfer(d)
	case transfer.ChannelLabelV2:
		if !s.files || !s.filesV2 || s.transferV2 != nil || newTransferV2Session == nil {
			return false
		}
		s.fileV2DC, s.transferV2 = d, newTransferV2Session(s, d)
		d.OnClose(s.closeTransferV2)
		return true
	default:
		return false
	}
	// Loss of either negotiated channel invalidates staged clipboard offers.
	d.OnClose(s.beginStop)
	return true
}
func (s *sharingEpoch) runClipboard() {
	var w sessionWatcher
	var revoke context.CancelFunc
	var lost <-chan struct{}
	closeWatcher := func() {
		s.applied.Store(nil)
		lost = nil
		if w != nil {
			revoke()
			w.SetPaused(true)
			_ = w.Close()
			w = nil
		}
	}
	var last, local sharingGrant
	var announcement *clipAnnouncement
	var completed *stagedCopy
	var pending *clipboardDelivery
	var auto *localCopy
	var sentGeometry dropGeometry
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	refresh := time.NewTicker(time.Second)
	defer refresh.Stop()
	defer func() {
		closeWatcher()
		if s.onClipboardChange != nil {
			s.onClipboardChange()
		}
	}()
	for s.ctx.Err() == nil {
		_, _, changed := s.prefs.snapshot()
		current := s.grant()
		if local.Files && !local.sameFiles(current) {
			if w := s.sending.Load(); w != nil && !w.grant.sameFiles(current) {
				w.cancel()
			}
			s.wakeReceiver()
		}
		local = current
		s.publishPolicy(local)
		g := s.clipboardGrant()
		if g != last {
			closeWatcher()
			announcement = nil
			completed = nil
			auto = nil
			last = g
			if s.clipboard && (g.Clipboard || !s.lazyFiles && g.Files) {
				s.applied.Store(&g)
				var err error
				w, revoke, err = s.startWatcher(g)
				if err != nil {
					s.applied.Store(nil)
					if g == s.clipboardGrant() {
						s.unavailable.Store(true)
					}
					continue
				}
				if a, ok := w.(interface{ Done() <-chan struct{} }); ok {
					lost = a.Done()
				}
				w.SetPaused(false)
			}
			if s.onClipboardChange != nil {
				s.onClipboardChange()
			}
		}
		if auto != nil {
			if s.latestCopy.Load() != auto.Item.UpdateID || !s.clipAllowed(auto.grant, clipboardwire.KindFileList) {
				auto = nil
			} else {
				offer := transfer.Offer{TransferID: clipboardTransferID(auto.Item.UpdateID, s.controller), TargetKind: transfer.Clipboard}
				if err := s.send(auto.LocalPaths, offer, auto.Item.Files, auto.grant); !errors.Is(err, errTransferBusy) {
					auto = nil
				}
			}
		}
		if frame := pending; frame != nil {
			pending = nil
			// Cover time spent in the session queue. InstallRemoteOffer also
			// checks the OS sequence while it has the clipboard open.
			offer := isClipboardOffer(frame.data)
			if w != nil && (!offer || frame.observedCopy == s.latestCopy.Load()) && s.clipAllowed(frame.grant, s.frameKind(frame.data)) {
				item, err := w.Push(frame.data)
				if err == nil && item != nil {
					announcement = &clipAnnouncement{*item, frame.grant}
				}
			}
		}
		if announcement != nil && completed != nil && clipboardTransferID(announcement.item.UpdateID, !s.controller) == completed.id {
			i := announcement.item
			if w != nil && completed.grant.sameFiles(announcement.grant) && s.clipAllowed(announcement.grant, i.Kind) && matchingFiles(i.Files, completed.files) {
				_ = w.WriteStaged(i, completed.paths)
			}
			announcement = nil
			completed = nil
		}
		select {
		case <-s.ctx.Done():
			return
		case <-lost:
			if last == s.clipboardGrant() {
				s.unavailable.Store(true)
			}
			closeWatcher()
		case <-changed:
		case <-s.policyChanged:
		case <-ticker.C:
			s.publishGeometry(&sentGeometry)
		case <-refresh.C:
			s.refreshHostPolicy()
			s.prefs.refresh()
		case frame := <-s.clips:
			pending = &frame
		case c := <-s.staged:
			completed = &c
		case c := <-s.autoFiles:
			auto = &c
		}
	}
}

func isClipboardOffer(b []byte) bool {
	return len(b) >= 2 && b[0] == clipboardwire.Version2 &&
		(clipboardwire.Opcode(b[1]) == clipboardwire.OpOffer || clipboardwire.Opcode(b[1]) == clipboardwire.OpFileOffer)
}

func (s *sharingEpoch) frameKind(b []byte) clipboardwire.Kind {
	k := clipboardFrameKind(b, s.v2)
	if k == kindLazyFile && !s.lazyFiles || k == clipboardwire.KindFileList && s.lazyFiles {
		return 0
	}
	return k
}

func clipboardFrameKind(b []byte, v2 bool) clipboardwire.Kind {
	if len(b) < 2 || len(b) > clipboardwire.MaxWireMessageBytes {
		return 0
	}
	if b[0] == clipboardwire.Version2 && v2 {
		if clipboardwire.IsFileFrame(b) {
			return kindLazyFile
		}
		if op := clipboardwire.Opcode(b[1]); op < clipboardwire.OpOffer || op > clipboardwire.OpError {
			return 0
		}
		return clipboardwire.KindText
	}
	k := clipboardwire.Kind(b[1])
	if b[0] != 1 || k == kindLazyFile || (v2 && k != clipboardwire.KindFileList) {
		return 0
	}
	return k
}

// Each watcher belongs to exactly one policy/desktop grant. Revocation
// invalidates even callbacks still in flight from a previous listener.
func (s *sharingEpoch) startWatcher(g sharingGrant) (sessionWatcher, context.CancelFunc, error) {
	ctx, revoke := context.WithCancel(s.ctx)
	opts, send := s.watcherCallbacks(ctx, g, func(c context.Context, b []byte) error { return s.sendClipboard(c, g, b) })
	var w sessionWatcher
	var err error
	if s.backend.watch != nil {
		w, err = openEndpoint(ctx, s.backend.watch, opts, s.v2, send)
	} else if s.backend.native {
		w, err = nativeClipboard(ctx, opts, s.v2, send)
	} else {
		err = winclipboard.ErrUnsupported
	}
	if err != nil {
		revoke()
		return nil, nil, err
	}
	return w, revoke, nil
}

func (s *sharingEpoch) watcherCallbacks(ctx context.Context, g sharingGrant, forward clipboardSend) (winclipboard.Options, clipboardSend) {
	opts := winclipboard.Options{
		Origin: rand.Text(), Generation: g.desktop, LazyFiles: s.v2 && s.lazyFiles,
		LocalFileCopy: func() {
			if ctx.Err() == nil && s.clipAllowed(g, kindLazyFile) {
				s.latestCopy.Add(1)
			}
		},
		Allowed: func() bool { return ctx.Err() == nil && s.clipboardGrant() == g },
		AllowedKind: func(k clipboardwire.Kind) bool {
			if k == kindLazyFile && !s.lazyFiles {
				return false
			}
			if s.lazyFiles && k == clipboardwire.KindFileList {
				return g.permits(kindLazyFile)
			}
			return g.permits(k)
		},
		OnChange: func(c winclipboard.Content) {
			if ctx.Err() != nil || s.lazyFiles && c.Item.Kind == clipboardwire.KindFileList || !s.clipAllowed(g, c.Item.Kind) {
				return
			}
			c.Item.UpdateID = s.latestCopy.Add(1)
			select {
			case s.copies <- localCopy{c, g}:
			default:
				select {
				case <-s.copies:
				default:
				}
				select {
				case s.copies <- localCopy{c, g}:
				case <-ctx.Done():
				}
			}
		},
	}
	send := func(c context.Context, b []byte) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if clipboardwire.IsFileFrame(b) && (!s.lazyFiles || !s.v2 || !s.clipAllowed(g, kindLazyFile)) {
			return winclipboard.ErrPaused
		}
		if isClipboardOffer(b) && !clipboardwire.IsFileFrame(b) {
			s.latestCopy.Add(1)
		}
		return forward(c, b)
	}
	if !s.v2 {
		// Only the agent relays already encoded v1 frames. Local watchers
		// and all file announcements allocate their ID in OnChange above.
		send = sequenceAgentFrames(send, func() uint64 { return s.latestCopy.Add(1) })
	}
	return opts, send
}

// A batch marker binds all following binary records to the peer's policy.
// Serialize marker + record, but never hold the lock while waiting for credit.
func (s *sharingEpoch) sendClipboard(ctx context.Context, g sharingGrant, b []byte) error {
	k := s.frameKind(b)
	if !s.clipAllowed(g, k) {
		return winclipboard.ErrPaused
	}
	s.mu.Lock()
	d := s.clipDC
	s.mu.Unlock()
	if d == nil {
		return winclipboard.ErrPaused
	}
	op := clipboardwire.Opcode(b[1])
	bulk := b[0] == 1 || op == clipboardwire.OpChunk || op == clipboardwire.OpFileChunk || op == clipboardwire.OpFileOffer
	if bulk {
		// Only one bulk writer waits for the low-water notification.
		// Policy and cancellation frames can always bypass it.
		s.bulkMu.Lock()
		defer s.bulkMu.Unlock()
	}
	if bulk && d.BufferedAmount()+uint64(len(b)) > 256<<10 {
		for d.BufferedAmount() > 64<<10 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-s.ctx.Done():
				return s.ctx.Err()
			case <-s.low:
			}
		}
	}
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if ctx.Err() != nil || !s.clipAllowed(g, k) {
		return winclipboard.ErrPaused
	}
	if s.batch != g.remote {
		marker, _ := json.Marshal(clipboardPolicy{Batch: g.remote})
		if err := d.SendText(string(marker)); err != nil {
			return err
		}
		s.batch = g.remote
	}
	return d.Send(b)
}

const clipboardStageLimit int64 = 100 << 20

func matchingFiles(entries []clipboardwire.FileEntry, files []transfer.OfferFile) bool {
	if len(entries) != len(files) {
		return false
	}
	for n, f := range files {
		if f.Name != entries[n].Name || f.Size != entries[n].Size {
			return false
		}
	}
	return true
}

// Clipboard IDs occupy the upper half. Correlation survives independent SCTP
// stream ordering and identical filenames in successive clipboard copies.
func clipboardTransferID(update uint64, controller bool) uint64 {
	id := uint64(1)<<63 | update<<1
	if controller {
		id++
	}
	return id
}
func (s *sharingEpoch) exportCopy(c localCopy) {
	if s.lazyFiles && c.Item.Kind == clipboardwire.KindFileList {
		return
	}
	s.mu.Lock()
	d := s.clipDC
	s.mu.Unlock()
	if d == nil || d.ReadyState() != webrtc.DataChannelStateOpen {
		return
	}
	if c.Item.Kind == clipboardwire.KindFileList {
		var total int64
		for _, f := range c.Item.Files {
			if f.Size < 0 || f.Size > clipboardStageLimit-total {
				return
			}
			total += f.Size
		}
		if !s.files || c.Item.UpdateID >= 1<<62 {
			return
		}
	}
	frames, e := clipboardwire.EncodeItem(c.Item)
	if e != nil {
		return
	}
	for _, b := range frames {
		if s.sendClipboard(s.ctx, c.grant, b) != nil {
			return
		}
	}
	if c.Item.Kind == clipboardwire.KindFileList {
		select {
		case s.autoFiles <- c:
		case <-s.ctx.Done():
		}
	}
}

var errSharingUnavailable = errors.New("file transfer unavailable")

func (s *sharingEpoch) storage() (transfer.FileStore, func(func() error) error, error) {
	s.storageMu.Lock()
	defer s.storageMu.Unlock()
	if s.store == nil {
		var err error
		s.store, s.asUser, s.closeStore, err = s.backend.storage()
		if err != nil {
			return nil, nil, err
		}
	}
	return s.store, s.asUser, nil
}
func (s *sharingEpoch) Resolve(o transfer.Offer) (string, error) {
	if s.lazyFiles && o.TargetKind == transfer.Clipboard {
		return "", errSharingUnavailable
	}
	store, _, e := s.storage()
	if e != nil {
		return "", e
	}
	return store.Resolve(o)
}
func (s *sharingEpoch) Create(dir string, f transfer.OfferFile) (*transfer.Incoming, error) {
	store, _, e := s.storage()
	if e != nil {
		return nil, e
	}
	return store.Create(dir, f)
}
func (s *sharingEpoch) stage(g sharingGrant) {
	o := s.currentOffer
	if o.TargetKind != transfer.Clipboard {
		return
	}
	saved := s.receiver.SavedFiles()
	if len(saved) != len(o.Files) {
		return
	}
	c := stagedCopy{id: o.TransferID, grant: g, files: o.Files}
	for _, f := range saved {
		if f.TransferID != o.TransferID {
			return
		}
		c.paths = append(c.paths, filepath.Join(f.Directory, f.Name))
	}
	select {
	case s.staged <- c:
	case <-s.ctx.Done():
	}
}
