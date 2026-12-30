package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"landremote/internal/clipboardwire"
	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"landremote/internal/inputwire"
	"landremote/internal/rendezvous"
	"landremote/internal/transfer"
	"landremote/internal/winclipboard"
	"landremote/internal/winmedia"
)

// Replace the OS notification, sequence and clipboard contents. Exercise real
// wire reassembly and echo filtering, including notification after a write.
type virtualClipboard struct {
	manager *winclipboard.DelayedFileOfferManager
	id      clipboardwire.Ref
}

type loopClipboard struct {
	virtual chan virtualClipboard
	delayedMock
	mu            sync.Mutex
	options       winclipboard.Options
	seq, baseline uint32
	next          uint64
	paused        bool
	resets        int
	content       winclipboard.Content
	assembly      clipboardwire.Reassembler
	echo          clipboardwire.EchoFilter
	writes        chan winclipboard.Content
}

func (c *loopClipboard) FileSequence() uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.seq
}
func (c *loopClipboard) InstallRemoteFiles(m *winclipboard.DelayedFileOfferManager, id clipboardwire.Ref, expected uint32) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.paused || !c.options.Allowed() || c.seq != expected || !c.options.AllowedKind(clipboardwire.KindFileList) {
		return winclipboard.ErrPaused
	}
	if _, err := m.Descriptor(id); err != nil {
		return err
	}
	c.seq++
	c.baseline = c.seq
	c.virtual <- virtualClipboard{m, id}
	return nil
}

func (c *loopClipboard) SetPaused(p bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.paused = p
	c.assembly.Reset()
	c.frozen = nil
	c.offer = clipboardwire.Message{}
	if !p {
		c.baseline = c.seq
		c.resets++
	}
}
func (c *loopClipboard) Close() error { c.SetPaused(true); return nil }
func (c *loopClipboard) notify() {
	if c.paused || c.options.Allowed == nil || !c.options.Allowed() || c.seq == c.baseline {
		return
	}
	c.baseline = c.seq
	v := c.content
	if c.echo.Suppress(v.Item, c.seq) {
		return
	}
	c.next++
	v.Item.Origin = c.options.Origin
	v.Item.UpdateID = c.next
	if c.options.OnOffer != nil && v.Item.Kind != clipboardwire.KindFileList {
		c.freeze(v.Item)
		return
	}
	c.options.OnChange(v)
}
func (c *loopClipboard) copy(v winclipboard.Content) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	c.content = v
	c.notify()
}
func (c *loopClipboard) apply(v winclipboard.Content) {
	c.seq++
	c.content = v
	c.echo.Record(v.Item, c.seq)
	c.writes <- v
	c.notify()
}
func (c *loopClipboard) Push(b []byte) (*clipboardwire.Item, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.paused || !c.options.Allowed() {
		return nil, winclipboard.ErrPaused
	}
	i, e := c.assembly.Push(b)
	if e != nil || i == nil || i.Kind == clipboardwire.KindFileList {
		return i, e
	}
	c.apply(winclipboard.Content{Item: *i})
	return nil, nil
}
func (c *loopClipboard) WriteStaged(i clipboardwire.Item, p []string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.paused || !c.options.Allowed() {
		return winclipboard.ErrPaused
	}
	c.apply(winclipboard.Content{Item: i, LocalPaths: p})
	return nil
}

type loopFileStore struct {
	dir     string
	offers  chan transfer.Offer
	slow    atomic.Bool
	wrote   chan struct{}
	release chan struct{}
}

func (s *loopFileStore) Resolve(o transfer.Offer) (string, error) {
	s.offers <- o
	if o.TargetKind == transfer.Explicit && o.DestDir != s.dir {
		return "", errors.New("outside fixture")
	}
	return s.dir, nil
}

type loopTemp struct {
	*os.File
	store *loopFileStore
	name  string
}

func (f *loopTemp) Write(b []byte) (int, error) {
	if f.store.slow.Load() {
		select {
		case f.store.wrote <- struct{}{}:
		default:
		}
		<-f.store.release
	}
	return f.File.Write(b)
}
func (f *loopTemp) Abort() error { _ = f.File.Close(); return os.Remove(f.File.Name()) }
func (f *loopTemp) Publish() (string, error) {
	if e := f.File.Close(); e != nil {
		return "", e
	}
	name := f.name
	for {
		e := os.Link(f.File.Name(), filepath.Join(f.store.dir, name))
		if errors.Is(e, os.ErrExist) {
			name = "copy-" + name
			continue
		}
		if e != nil {
			return "", e
		}
		break
	}
	return name, os.Remove(f.File.Name())
}
func (s *loopFileStore) Create(_ string, f transfer.OfferFile) (*transfer.Incoming, error) {
	tmp, e := os.CreateTemp(s.dir, ".partial-*")
	if e != nil {
		return nil, e
	}
	return transfer.NewIncoming(&loopTemp{tmp, s, f.Name}, f.Size), nil
}
func loopSharing(t *testing.T) (*sharingBackend, *loopClipboard, *loopFileStore) {
	c := &loopClipboard{seq: 1, virtual: make(chan virtualClipboard, 8), writes: make(chan winclipboard.Content, 32)}
	store := &loopFileStore{dir: t.TempDir(), offers: make(chan transfer.Offer, 32), wrote: make(chan struct{}, 1), release: make(chan struct{})}
	return &sharingBackend{legacy: true, interactiveStation: func() bool { return true }, desktopState: func() string { return hostOrdinaryDesktop }, watch: func(o winclipboard.Options) (sessionWatcher, error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.options = o
		c.baseline = c.seq
		return c, nil
	}, storage: func() (transfer.FileStore, func(func() error) error, func() error, error) {
		return store, func(fn func() error) error { return fn() }, func() error { return nil }, nil
	}}, c, store
}
func sharingWait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for until := time.Now().Add(5 * time.Second); time.Now().Before(until); {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out waiting for " + what)
}

func TestPairedClipboardTransfer(t *testing.T) {
	runClipboardTransfer(t, false)
}

func runClipboardTransfer(t *testing.T, v2 bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	url, pin, _, stop := startLocalRendezvous(t, "sharing")
	defer stop()
	hid, _ := rendezvous.NewEphemeralIdentity()
	vid, _ := rendezvous.NewEphemeralIdentity()
	hs, vs := pairStores(t, hid, vid)
	client := func(id *rendezvous.Identity) *rendezvous.Client {
		c, e := rendezvous.StartClient(ctx, rendezvous.ClientConfig{URL: url, CertPin: pin, Token: "sharing", Identity: id})
		if e != nil {
			t.Fatal(e)
		}
		if e = c.WaitConnected(ctx); e != nil {
			t.Fatal(e)
		}
		return c
	}
	hc, vc := client(hid), client(vid)
	defer hc.Close()
	defer vc.Close()
	ep := loopEndpoint(t)
	sample := func(context.Context) (endpoint, error) { return ep, nil }
	hb, hclip, hstore := loopSharing(t)
	vb, vclip, vstore := loopSharing(t)
	// Exercise signed fallback against a legacy host, and v2 with both peers.
	vb.legacy = false
	hb.legacy = !v2
	hclip.installed = make(chan clipboardwire.Message, 16)
	vclip.installed = make(chan clipboardwire.Message, 16)

	var locked atomic.Bool
	var viewer atomic.Pointer[sharingEpoch]
	var peer atomic.Pointer[webrtc.PeerConnection]
	var controls atomic.Pointer[pairedViewerInput]
	inputEdges := make(chan error, 8)
	fixture := &videoFixture{testRect: &input.Rect{Width: 640, Height: 480}, testDevice: new(inputtest.Memory), observed: func(k byte, e error) {
		if k == inputwire.MsgView {
			inputEdges <- e
		}
	}}
	var wg sync.WaitGroup
	release := sync.OnceFunc(func() { close(hstore.release) })
	releaseViewer := sync.OnceFunc(func() { close(vstore.release) })
	defer func() { releaseViewer(); release(); cancel(); wg.Wait() }()
	policy := tempPolicy(t)
	wg.Add(2)
	go func() {
		defer wg.Done()
		e := RunPairedVideoHost(ctx, PairedVideoHostConfig{Identity: hid, Store: hs, Client: hc, SampleEndpoint: sample, NewPeer: loopbackVideoPeerFactory(), Source: "pattern", Fixture: fixture, ControlMode: "sim", Policy: policy, AllowLoopback: true, DisableAudio: true, Sharing: hb,
			OnHostInput: func(h *pairedHostInput) {
				h.access.desktop = func() string {
					if locked.Load() {
						return hostLoginScreen
					}
					return hostOrdinaryDesktop
				}

			},
			RunSource: func(c context.Context, _ string, _ *atomic.Bool, _ func(winmedia.Sample) error, _ winmedia.LogFunc, ctl winmedia.SourceControl) error {
				tick := time.NewTicker(15 * time.Millisecond)
				defer tick.Stop()
				for {
					select {
					case <-c.Done():
						return c.Err()
					case <-tick.C:
						if !locked.Load() {
							ctl.Issue()
						}
					}
				}
			}})
		if e != nil && ctx.Err() == nil {
			t.Errorf("host: %v", e)
		}
	}()
	go func() {
		defer wg.Done()
		e := RunPairedVideoController(ctx, PairedVideoControllerConfig{Identity: vid, Store: vs, PeerID: hid.DeviceID, Client: vc, SampleEndpoint: sample, NewPeer: loopbackVideoPeerFactory(), AllowLoopback: true, DisableAudio: true, Sharing: vb, OnSharing: viewer.Store, OnViewerInput: controls.Store, OnEpochPeer: func(_ uint64, pc *webrtc.PeerConnection) { peer.Store(pc) },
			RunSink: func(c context.Context, _ bool, _ <-chan winmedia.Sample, _ winmedia.SinkControl, _ winmedia.LogFunc) error {
				<-c.Done()
				return c.Err()
			}})
		if e != nil && ctx.Err() == nil {
			t.Errorf("viewer: %v", e)
		}
	}()
	ready := func(c *loopClipboard) bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return !c.paused && c.resets > 0 && c.options.Allowed()
	}
	sharingWait(t, "verified clipboards", func() bool { return viewer.Load() != nil && ready(vclip) && ready(hclip) })
	if viewer.Load().v2 != v2 || viewer.Load().lazyFiles != v2 {
		t.Fatal("clipboard version mismatch")
	}
	if v2 {
		checkDelayedCopies(t, ctx, viewer.Load(), peer.Load(), vclip, hclip, filepath.Dir(hs.path))
	}
	for _, label := range []string{inputwire.Label, clipboardwire.ChannelLabel, transfer.ChannelLabel, "unsupported"} {
		d, err := peer.Load().CreateDataChannel(label, nil)
		if err != nil {
			t.Fatal(err)
		}
		sharingWait(t, "host closing duplicate or unknown "+label, func() bool { return d.ReadyState() == webrtc.DataChannelStateClosed })
	}
	var pngData bytes.Buffer
	if e := png.Encode(&pngData, image.NewRGBA(image.Rect(0, 0, 12, 4))); e != nil {
		t.Fatal(e)
	}
	for _, pair := range [][2]*loopClipboard{{vclip, hclip}, {hclip, vclip}} {
		for _, item := range []clipboardwire.Item{{Kind: clipboardwire.KindText, Text: "你好 · café"}, {Kind: clipboardwire.KindImagePNG, ImagePNG: pngData.Bytes()}} {
			pair[0].copy(winclipboard.Content{Item: item})
			got := pair[1].paste(t, ctx, v2)
			if got.Item.Text != item.Text || !bytes.Equal(got.Item.ImagePNG, item.ImagePNG) {
				t.Fatal("clipboard mismatch")
			}
		}
	}
	locked.Store(true)
	sharingWait(t, "host pause", func() bool { hclip.mu.Lock(); defer hclip.mu.Unlock(); return hclip.paused })
	textItem := func(s string) winclipboard.Content {
		return winclipboard.Content{Item: clipboardwire.Item{Kind: clipboardwire.KindText, Text: s}}
	}
	hclip.copy(textItem("locked"))
	vclip.copy(textItem("blocked"))
	s := viewer.Load()
	model := &trayModel{ctx: ctx, id: vid, o: residentOptions{dir: filepath.Dir(vs.path)}, viewer: &localViewer{peer: hid.DeviceID, verified: true, sharing: s, reveal: func(context.Context) bool { return true }},
		r: &residentRun{client: vc, host: newHostDaemon(vid, vs, vc), tracker: &PeerStatusTracker{rows: map[string]PeerStatus{hid.DeviceID: {ID: hid.DeviceID}}}}}
	bridge := desktopBridge{model: model}
	op := func(q desktopRequest) desktopReply {
		t.Helper()
		reply := bridge.handle(ctx, q)
		if !reply.OK {
			t.Fatal(q.Op, reply.Code)
		}
		return reply
	}
	body := bytes.Repeat([]byte("a多chunk"), 180000)
	source := filepath.Join(t.TempDir(), "example.txt")
	if e := os.WriteFile(source, body, 0600); e != nil {
		t.Fatal(e)
	}
	if e := s.SendFiles([]string{source}, transfer.Downloads, "", false, 0, 0); e != nil {
		t.Fatal(e)
	}
	sharingWait(t, "locked offer rejection", func() bool { p := s.status(); return p != nil && p.State == "failed" })
	locked.Store(false)
	sharingWait(t, "fresh host baseline", func() bool { return ready(hclip) && ready(vclip) })
	hclip.mu.Lock()
	hclip.notify()
	hclip.mu.Unlock()
	hclip.copy(textItem("after unlock"))
	if got := vclip.paste(t, ctx, v2); got.Item.Text != "after unlock" {
		t.Fatal("replayed lock clipboard")
	}
	reply := op(desktopRequest{Op: "set-clipboard-sync", DeviceID: hid.DeviceID, Mode: "off"})
	if len(reply.Devices) != 1 || reply.Devices[0].ClipboardSync || !reply.Devices[0].FileTransfer {
		t.Fatal(reply)
	}
	sharingWait(t, "text paused", func() bool {
		if !v2 {
			return ready(vclip)
		}
		return s.applied.Load() == nil && !ready(hclip)
	})
	vclip.copy(textItem("disabled"))
	hclip.copy(textItem("disabled reverse"))
	for _, kind := range []transfer.TargetKind{transfer.Drop, transfer.Explicit} {
		dir := ""
		if kind == transfer.Explicit {
			dir = hstore.dir
		}
		if kind == transfer.Explicit {
			op(desktopRequest{Op: "send-files", DeviceID: hid.DeviceID, Paths: []string{source}, DestDir: dir})
		} else {
			sharingWait(t, "remote pixel geometry", func() bool {
				g := s.remoteGeometry.Load()
				return g != nil && g.Width > 0 && g.Height > 0 && g.Video.Width > 0 && g.Video.Height > 0
			})
			s.viewerFiles([]string{source}, true, 23, 45)
		}
		o := simAwait(t, ctx, hstore.offers)
		if o.TargetKind != kind || o.DestDir != dir || o.HasDropPoint != (kind == transfer.Drop) || (kind == transfer.Drop && (o.DropX != 23 || o.DropY != 45)) {
			t.Fatal(o)
		}
		sharingWait(t, "completed send", func() bool { p := s.status(); return p != nil && p.TransferID == o.TransferID && p.State == "complete" })
	}
	check := func(path string) {
		t.Helper()
		b, e := os.ReadFile(path)
		if e != nil || sha256.Sum256(b) != sha256.Sum256(body) {
			t.Fatal("file SHA-256 mismatch", path, e)
		}
	}
	check(filepath.Join(hstore.dir, "example.txt"))
	check(filepath.Join(hstore.dir, "copy-example.txt"))
	entry := clipboardwire.FileEntry{Name: "example.txt", Size: int64(len(body))}
	second := filepath.Join(t.TempDir(), "空文件.txt")
	if err := os.WriteFile(second, nil, 0600); err != nil {
		t.Fatal(err)
	}
	fileCopy := winclipboard.Content{Item: clipboardwire.Item{Kind: clipboardwire.KindFileList, Files: []clipboardwire.FileEntry{entry, {Name: filepath.Base(second)}}}, LocalPaths: []string{source, second}}
	if v2 {
		// Explicit transfers above remain independent of clipboard policy.
		vclip.copy(fileCopy)
		hclip.copy(fileCopy)
		if len(hstore.offers)+len(vstore.offers)+len(hclip.virtual)+len(vclip.virtual) != 0 {
			t.Fatal("clipboard file shared with clipboard off")
		}
		op(desktopRequest{Op: "set-clipboard-sync", DeviceID: hid.DeviceID, Mode: "on"})
		sharingWait(t, "lazy clipboard enabled", func() bool { return ready(hclip) && ready(vclip) })
		checkLazyCopies(t, ctx, s, peer.Load(), vclip, hclip, fileCopy, body)
		if len(hstore.offers)+len(vstore.offers) != 0 {
			t.Fatal("virtual clipboard staged an eager transfer")
		}
	} else {
		for _, pair := range [][2]*loopClipboard{{hclip, vclip}, {vclip, hclip}} {
			pair[0].copy(fileCopy)
			got := simAwait(t, ctx, pair[1].writes)
			if got.Item.Kind != clipboardwire.KindFileList || len(got.LocalPaths) != 2 || got.LocalPaths[0] == source || got.LocalPaths[1] == second {
				t.Fatal("staged clipboard", got.Item.Kind, got.LocalPaths)
			}
			check(got.LocalPaths[0])
			if b, err := os.ReadFile(got.LocalPaths[1]); err != nil || len(b) != 0 {
				t.Fatal("missing staged empty file", err)
			}
		}
		if o := simAwait(t, ctx, vstore.offers); o.TargetKind != transfer.Clipboard || o.TransferID%2 != 0 {
			t.Fatal(o)
		}
		if o := simAwait(t, ctx, hstore.offers); o.TargetKind != transfer.Clipboard || o.TransferID%2 != 1 {
			t.Fatal(o)
		}
	}
	hstore.slow.Store(true)
	if e := s.SendFiles([]string{source}, transfer.Downloads, "", false, 0, 0); e != nil {
		t.Fatal(e)
	}
	simAwait(t, ctx, hstore.wrote)
	if e := controls.Load().event(winmedia.ViewerEvent{Focused: true}); e != nil {
		t.Fatal(e)
	}
	if e := simAwait(t, ctx, inputEdges); e != nil {
		t.Fatal("input stalled during write", e)
	}
	vstore.slow.Store(true)
	if v2 {
		// Exercise the independent transfer receiver using a manual send.
		// Lazy clipboard data never reaches the transfer store.
		var hostSharing *sharingEpoch
		hostClipboardEpochs.Range(func(key, _ any) bool {
			if e := key.(*sharingEpoch); e.backend == hb {
				hostSharing = e
				return false
			}
			return true
		})
		if hostSharing == nil {
			t.Fatal("host sharing epoch unavailable")
		}
		if err := hostSharing.SendFiles([]string{source}, transfer.Downloads, "", false, 0, 0); err != nil {
			t.Fatal(err)
		}
	} else {
		hclip.copy(fileCopy)
	}
	simAwait(t, ctx, vstore.wrote)
	if p := op(desktopRequest{Op: "snapshot"}).Transfer; p == nil || !p.Active || p.Direction != "receive" {
		t.Fatal("missing reverse transfer", p)
	}
	op(desktopRequest{Op: "cancel-transfer"})
	releaseViewer()
	sharingWait(t, "independent receive cancellation", func() bool {
		p := s.status()
		return p != nil && p.Active && p.Direction == "send" && s.receiver.Snapshot().State == "failed"
	})
	if p := op(desktopRequest{Op: "snapshot"}).Transfer; p == nil || !p.Active {
		t.Fatal("missing active transfer")
	}
	op(desktopRequest{Op: "cancel-transfer"})
	release()
	sharingWait(t, "cancelled send and cleaned temporary file", func() bool {
		files, _ := filepath.Glob(filepath.Join(hstore.dir, ".partial-*"))
		p := s.status()
		return len(files) == 0 && p != nil && p.State == "failed"
	})
	if _, e := os.Stat(filepath.Join(hstore.dir, "copy-copy-copy-example.txt")); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("cancel published a file", e)
	}
	wantTarget := transfer.Clipboard
	if v2 {
		wantTarget = transfer.Downloads
	}
	if o := simAwait(t, ctx, vstore.offers); o.TargetKind != wantTarget {
		t.Fatal(o)
	}
	if _, e := os.Stat(filepath.Join(vstore.dir, "copy-example.txt")); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("cancelled receive published", e)
	}
	if e := s.prefs.set(false, true); e != nil {
		t.Fatal(e)
	}
	op(desktopRequest{Op: "set-file-transfer", DeviceID: hid.DeviceID, Mode: "off"})
	sharingWait(t, "file switch disabled", func() bool {
		if !ready(vclip) || !ready(hclip) {
			return false
		}
		hclip.mu.Lock()
		defer hclip.mu.Unlock()
		return !hclip.options.AllowedKind(clipboardwire.KindFileList)
	})
	if e := s.SendFiles([]string{source}, transfer.Downloads, "", false, 0, 0); e == nil {
		t.Fatal("disabled send")
	}
	vclip.copy(textItem("text only"))
	if got := hclip.paste(t, ctx, v2); got.Item.Text != "text only" {
		t.Fatal("switch coupling or echo")
	}
	hclip.copy(fileCopy)
	select {
	case <-vstore.offers:
		t.Fatal("disabled receive")
	case <-time.After(100 * time.Millisecond):
	}
	if e := s.prefs.set(true, true); e != nil {
		t.Fatal(e)
	}
	if v2 {
		sharingWait(t, "last grant", func() bool {
			if !ready(vclip) || !ready(hclip) {
				return false
			}
			hclip.mu.Lock()
			defer hclip.mu.Unlock()
			return hclip.options.AllowedKind(clipboardwire.KindFileList)
		})
		hclip.copy(textItem("disconnect before paste"))
		offer := simAwait(t, ctx, vclip.installed)
		render := vclip.renderer()
		s.close()
		if _, err := render(ctx, requestFor(offer), offer.TextLen); err == nil {
			t.Fatal("render after disconnect")
		}
	}
	select {
	case <-hclip.writes:
		t.Fatal("host echoed clipboard")
	case <-vclip.writes:
		t.Fatal("viewer echoed clipboard")
	default:
	}
}
