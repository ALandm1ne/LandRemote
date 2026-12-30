package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"image"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"landremote/internal/clipboardwire"
	diag "landremote/internal/interactiondiag"
	"landremote/internal/rendezvous"
	"landremote/internal/winclipboard"
)

type delayedMock struct {
	installed    chan clipboardwire.Message
	afterInstall func()
	installErr   error
	offer        clipboardwire.Message
	frozen       []byte
	requests     atomic.Uint64
	nextRequest  atomic.Uint64
	stall        chan struct{}
}

func (c *loopClipboard) freeze(item clipboardwire.Item) {
	if !c.options.AllowedKind(item.Kind) {
		return
	}
	hash := sha256.Sum256([]byte(item.Origin))
	m := clipboardwire.Message{Opcode: clipboardwire.OpOffer, Ref: clipboardwire.Ref{Origin: [16]byte(hash[:16]), Generation: c.options.Generation, UpdateID: item.UpdateID}}
	if item.Kind == clipboardwire.KindText {
		m.Format = clipboardwire.FormatUTF8
		m.TextLen = uint32(len(item.Text))
		c.frozen = []byte(item.Text)
	} else {
		m.Format = clipboardwire.FormatPNG
		m.PNGLen = uint32(len(item.ImagePNG))
		c.frozen = bytes.Clone(item.ImagePNG)
	}
	c.offer = m
	if c.options.InvalidateFiles != nil {
		c.options.InvalidateFiles()
	}
	send := c.options.OnOffer
	cleanup := c.options.CommitLocalOffer(m)
	// copy holds the mock watcher lock, just as notify does while freezing.
	c.mu.Unlock()
	defer c.mu.Lock()
	if cleanup != nil {
		cleanup()
	}
	send(m)
}
func (c *loopClipboard) InstallRemoteOffer(m clipboardwire.Message) error {
	c.mu.Lock()
	if c.paused || !c.options.Allowed() {
		c.mu.Unlock()
		return winclipboard.ErrPaused
	}
	if c.echo.SuppressOffer(m.Ref) {
		c.mu.Unlock()
		return nil
	}
	if err := c.installErr; err != nil {
		c.mu.Unlock()
		return err
	}
	c.offer = m
	c.frozen = nil
	c.seq++
	c.baseline = c.seq
	c.echo.RecordOffer(m.Ref, c.seq)
	cleanup := c.options.CommitRemoteOffer(m)
	after := c.afterInstall
	c.mu.Unlock()
	if cleanup != nil {
		cleanup()
	}
	c.installed <- m
	if after != nil {
		after()
	}
	return nil
}
func (c *loopClipboard) SnapshotSender(m clipboardwire.Message) (*clipboardwire.ChunkSender, error) {
	c.mu.Lock()
	if c.offer.Ref != m.Ref || c.paused || !c.options.Allowed() {
		c.mu.Unlock()
		return nil, winclipboard.ErrNoUpdate
	}
	data, stall := c.frozen, c.stall
	c.mu.Unlock()
	c.requests.Add(1)
	if stall != nil {
		<-stall
	}
	return clipboardwire.NewChunkSender(m, data)
}

func requestFor(m clipboardwire.Message) clipboardwire.Message {
	return clipboardwire.Message{Opcode: clipboardwire.OpRequest, Ref: m.Ref, Format: m.Format, RequestID: 1}
}

func (c *loopClipboard) renderer() winclipboard.RenderHandler {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.options.Render
}

func (c *loopClipboard) paste(t *testing.T, ctx context.Context, v2 bool) winclipboard.Content {
	t.Helper()
	if !v2 {
		return simAwait(t, ctx, c.writes)
	}
	return c.pasteOffer(t, ctx, simAwait(t, ctx, c.installed))
}
func (c *loopClipboard) pasteOffer(t *testing.T, ctx context.Context, m clipboardwire.Message) winclipboard.Content {
	t.Helper()
	req := requestFor(m)
	req.RequestID = c.nextRequest.Add(1)
	n := m.TextLen
	if m.Format == clipboardwire.FormatPNG {
		n = m.PNGLen
	}
	v, err := c.renderer()(ctx, req, n)
	if err != nil || v.SHA256 != sha256.Sum256(v.Data) {
		t.Fatal("delayed render", err)
	}
	if m.Format == clipboardwire.FormatPNG {
		return winclipboard.Content{Item: clipboardwire.Item{Kind: clipboardwire.KindImagePNG, ImagePNG: v.Data}}
	}
	return winclipboard.Content{Item: clipboardwire.Item{Kind: clipboardwire.KindText, Text: string(v.Data)}}
}

func TestPairedClipboardV2(t *testing.T) { runClipboardTransfer(t, true) }

func TestClipboardOfferCommitOrder(t *testing.T) {
	for _, scenario := range []string{"text", "png", "reverse", "failed-install", "echo"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			b, c, _ := loopSharing(t)
			c.installed = make(chan clipboardwire.Message, 2)
			sent := make(chan clipboardwire.Message, 8)
			opts := winclipboard.Options{
				Origin: "local", Generation: 1, Allowed: func() bool { return true },
				AllowedKind: func(clipboardwire.Kind) bool { return true },
			}
			w, err := openEndpoint(ctx, b.watch, opts, true, func(_ context.Context, b []byte) error {
				m, err := clipboardwire.DecodeV2(bytes.Clone(b))
				if err == nil {
					sent <- m
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			push := func(m clipboardwire.Message) error {
				raw, err := clipboardwire.EncodeV2(m)
				if err != nil {
					return err
				}
				_, err = w.Push(raw)
				return err
			}
			a := clipboardwire.Message{Opcode: clipboardwire.OpOffer, Format: clipboardwire.FormatUTF8, TextLen: 1,
				Ref: clipboardwire.Ref{Origin: [16]byte{1}, UpdateID: 1, Generation: 1}}
			item := clipboardwire.Item{Kind: clipboardwire.KindText, Text: "local B"}
			data := []byte(item.Text)
			if scenario == "png" {
				var buf bytes.Buffer
				if err := png.Encode(&buf, image.NewNRGBA(image.Rect(0, 0, 1, 1))); err != nil {
					t.Fatal(err)
				}
				data = buf.Bytes()
				item = clipboardwire.Item{Kind: clipboardwire.KindImagePNG, ImagePNG: data}
			}
			release := make(chan struct{})
			pushed := make(chan error, 1)
			switch scenario {
			case "text", "png":
				// Native installation and unlock happened. Push has not returned.
				c.afterInstall = func() {
					select {
					case <-release:
					case <-ctx.Done():
					}
				}
				go func() { pushed <- push(a) }()
				if installed := simAwait(t, ctx, c.installed); installed.Ref != a.Ref {
					t.Fatal("wrong remote install")
				}
			case "echo":
				if err := push(a); err != nil {
					t.Fatal(err)
				}
				simAwait(t, ctx, c.installed)
			case "failed-install":
				c.installErr = errors.New("native install failed")
			}
			c.copy(winclipboard.Content{Item: item})
			local := simAwait(t, ctx, sent)
			if local.Opcode != clipboardwire.OpOffer || local.Ref != c.offer.Ref {
				t.Fatal("wrong local announcement")
			}
			switch scenario {
			case "text", "png":
				close(release)
				if err := simAwait(t, ctx, pushed); err != nil {
					t.Fatal(err)
				}
			case "failed-install", "echo":
				if err := push(a); !errors.Is(err, c.installErr) || len(c.installed) != 0 {
					t.Fatal("unexpected native replacement", err)
				}
			case "reverse":
				if err := push(a); err != nil {
					t.Fatal(err)
				}
			}
			req := requestFor(local)
			if err := push(req); err != nil {
				t.Fatal(err)
			}
			begin := simAwait(t, ctx, sent)
			if scenario == "reverse" {
				if begin.Opcode != clipboardwire.OpError || begin.Code != clipboardwire.CodeStale || begin.Ref != local.Ref || c.offer.Ref != a.Ref {
					t.Fatal("remote replacement did not retire local copy")
				}
				// The later remote offer must be renderable. Its replacement
				// cancels the old waiter exactly once.
				render := c.renderer()
				done := make(chan error, 1)
				go func() {
					_, err := render(ctx, requestFor(a), a.TextLen)
					done <- err
				}()
				if m := simAwait(t, ctx, sent); m.Opcode != clipboardwire.OpRequest || m.Ref != a.Ref {
					t.Fatal("remote offer was not committed")
				}
				next := a
				next.UpdateID++
				if err := push(next); err != nil {
					t.Fatal(err)
				}
				if err := simAwait(t, ctx, done); !errors.Is(err, context.Canceled) {
					t.Fatal("retired render did not cancel", err)
				}
				if m := simAwait(t, ctx, sent); m.Opcode != clipboardwire.OpCancel || m.Ref != a.Ref || m.Code != clipboardwire.CodeStale || len(sent) != 0 {
					t.Fatal("missing or duplicate cancellation")
				}
				return
			}
			if begin.Opcode != clipboardwire.OpBegin || begin.Ref != local.Ref || begin.Format != req.Format ||
				begin.RequestID != req.RequestID || begin.Total != uint32(len(data)) || begin.SHA256 != sha256.Sum256(data) {
				t.Fatalf("missing begin for current local copy: %+v", begin)
			}
			chunk := simAwait(t, ctx, sent)
			if chunk.Opcode != clipboardwire.OpChunk || chunk.Ref != local.Ref || chunk.Format != req.Format ||
				chunk.RequestID != req.RequestID || chunk.Offset != 0 || !bytes.Equal(chunk.Data, data) {
				t.Fatal("wrong bytes or identity for current local copy")
			}
			req.Opcode = clipboardwire.OpComplete
			if err := push(req); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func checkDelayedCopies(t *testing.T, ctx context.Context, s *sharingEpoch, pc *webrtc.PeerConnection, viewer, host *loopClipboard, dir string) {
	t.Helper()
	stats := func() webrtc.DataChannelStats {
		st, ok := pc.GetStats().GetDataChannelStats(s.clipDC)
		if !ok {
			t.Fatal("missing clipboard channel")
		}
		return st
	}
	copyText := func(c *loopClipboard, text string) {
		c.copy(winclipboard.Content{Item: clipboardwire.Item{Kind: clipboardwire.KindText, Text: text}})
	}
	copyText(viewer, "first")
	a := simAwait(t, ctx, host.installed)
	before := stats()
	body := strings.Repeat("abc", 300000)
	copyText(viewer, body)
	b := simAwait(t, ctx, host.installed)
	after := stats()
	if viewer.requests.Load() != 0 || after.MessagesSent-before.MessagesSent != 1 || after.BytesSent-before.BytesSent != clipboardwire.HeaderSize+8 || len(b.Data) != 0 || b.TextLen != uint32(len(body)) {
		t.Fatal("copy sent more than one metadata offer")
	}
	if _, err := host.renderer()(ctx, requestFor(a), a.TextLen); err == nil {
		t.Fatal("stale render")
	}
	if got := host.pasteOffer(t, ctx, b); got.Item.Text != body {
		t.Fatal("large text")
	}
	if viewer.requests.Load() != 1 {
		t.Fatal("expected one snapshot request")
	}
	// A stale request sent by a peer must fail even if its local renderer
	// ignored offer replacement. The only response is a one-byte error code.
	copyText(host, "old")
	old := simAwait(t, ctx, viewer.installed)
	copyText(host, "new")
	simAwait(t, ctx, viewer.installed)
	stale, _ := clipboardwire.EncodeV2(requestFor(old))
	before = stats()
	if err := s.sendClipboard(ctx, s.clipboardGrant(), stale); err != nil {
		t.Fatal(err)
	}
	sharingWait(t, "stale response", func() bool { return stats().MessagesReceived > before.MessagesReceived })
	if stats().BytesReceived-before.BytesReceived != clipboardwire.HeaderSize+1 || host.requests.Load() != 0 {
		t.Fatal("stale request served replacement")
	}
	stall := make(chan struct{})
	host.mu.Lock()
	host.stall = stall
	host.mu.Unlock()
	copyText(host, "timeout")
	m := simAwait(t, ctx, viewer.installed)
	short, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	_, err := viewer.renderer()(short, requestFor(m), m.TextLen)
	cancel()
	close(stall)
	if !errors.Is(err, context.DeadlineExceeded) || host.requests.Load() != 1 {
		t.Fatal("render timeout", err)
	}
	if err = setHostClipboardAllowed(dir, false); err != nil {
		t.Fatal(err)
	}
	sharingWait(t, "host veto", func() bool {
		return s.remotePolicy.Load().Reason == "host_policy_disabled" && !s.clipboardGrant().Clipboard && s.clipboardGrant().Files
	})
	if err = setHostClipboardAllowed(dir, true); err != nil {
		t.Fatal(err)
	}
	sharingWait(t, "host policy resumed", func() bool { return s.clipAllowed(s.clipboardGrant(), clipboardwire.KindText) })
}

func TestClipboardRenderLimits(t *testing.T) {
	if renderLimit(clipboardwire.FormatUTF8) != 3*time.Second || renderLimit(clipboardwire.FormatPNG) != 10*time.Second {
		t.Fatal("render deadlines")
	}
	if _, err := clipboardwire.EncodeItem(clipboardwire.Item{Origin: "test", UpdateID: 1, Kind: clipboardwire.KindImagePNG, ImagePNG: make([]byte, clipboardwire.MaxImageBytes+1)}); err == nil {
		t.Fatal("v1 size limit")
	}
}

func TestClipboardV2RenderIntegrity(t *testing.T) {
	for _, scenario := range []string{"success", "failed-install", "digest", "utf8", "png", "total", "replacement", "disconnect"} {
		t.Run(scenario, func(t *testing.T) {
			b, c, _ := loopSharing(t)
			c.installed = make(chan clipboardwire.Message, 2)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			sent := make(chan clipboardwire.Message, 8)
			w, err := openEndpoint(ctx, b.watch, winclipboard.Options{Allowed: func() bool { return true }, Generation: 1, Origin: "local"}, true, func(ctx context.Context, b []byte) error {
				m, e := clipboardwire.DecodeV2(b)
				if e == nil {
					sent <- m
				}
				return e
			})
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			push := func(m clipboardwire.Message) {
				raw, e := clipboardwire.EncodeV2(m)
				if e != nil {
					t.Fatal(e)
				}
				if _, e = w.Push(raw); e != nil {
					t.Fatal(e)
				}
			}
			offer := clipboardwire.Message{Ref: clipboardwire.Ref{Origin: [16]byte{1}, UpdateID: 1, Generation: 1}, Opcode: clipboardwire.OpOffer, Format: clipboardwire.FormatUTF8, TextLen: 3}
			if scenario == "png" {
				offer.Format = clipboardwire.FormatPNG
				offer.TextLen = 0
				offer.PNGLen = 3
			}
			push(offer)
			if scenario == "failed-install" {
				next := offer
				next.UpdateID++
				raw, err := clipboardwire.EncodeV2(next)
				if err != nil {
					t.Fatal(err)
				}
				c.paused = true
				_, err = w.Push(raw)
				c.paused = false
				if !errors.Is(err, winclipboard.ErrPaused) || c.offer.Ref != offer.Ref {
					t.Fatal("expected failed replacement", err)
				}
			}
			req := requestFor(offer)
			paste := c.renderer()
			result := make(chan error, 1)
			go func() { _, e := paste(ctx, req, 3); result <- e }()
			if m := simAwait(t, ctx, sent); m.Opcode != clipboardwire.OpRequest {
				t.Fatal("missing request")
			}
			if _, e := paste(ctx, req, 3); e == nil {
				t.Fatal("second concurrent render")
			}
			data := []byte("abc")
			if scenario == "utf8" {
				data[0] = 255
			}
			begin := req
			begin.Opcode = clipboardwire.OpBegin
			begin.Total = 3
			begin.SHA256 = sha256.Sum256(data)
			if scenario == "digest" {
				begin.SHA256[0] ^= 1
			}
			if scenario == "total" {
				begin.Total++
			}
			push(begin)
			switch scenario {
			case "replacement":
				offer.UpdateID++
				push(offer)
			case "disconnect":
				cancel()
			case "total":
			default:
				chunk := req
				chunk.Opcode = clipboardwire.OpChunk
				chunk.Data = data
				push(chunk)
			}
			select {
			case err := <-result:
				if (err == nil) != (scenario == "success" || scenario == "failed-install") {
					t.Fatal("render outcome", err)
				}
			case <-time.After(time.Second):
				t.Fatal("render not released")
			}
			if len(sent) != 1 {
				t.Fatal("missing or duplicate render result")
			}
			ack := <-sent
			if (ack.Opcode == clipboardwire.OpComplete) != (scenario == "success" || scenario == "failed-install") || len(sent) != 0 {
				t.Fatal("wrong or duplicate ACK")
			}
		})
	}
}

func checkLazyCopies(t *testing.T, ctx context.Context, s *sharingEpoch, pc *webrtc.PeerConnection, viewer, host *loopClipboard, content winclipboard.Content, body []byte) {
	t.Helper()
	stats := func() webrtc.DataChannelStats {
		v, ok := pc.GetStats().GetDataChannelStats(s.clipDC)
		if !ok {
			t.Fatal("missing ordered clipboard channel")
		}
		return v
	}
	for _, pair := range [][2]*loopClipboard{{viewer, host}, {host, viewer}} {
		before := stats()
		pair[0].copy(content)
		v := simAwait(t, ctx, pair[1].virtual)
		desc, err := v.manager.Descriptor(v.id)
		if err != nil {
			t.Fatal(err)
		}
		files, err := winclipboard.UnmarshalFileGroupDescriptorW(desc)
		if err != nil || len(files) != 2 || files[0].Name != filepath.Base(content.LocalPaths[0]) || files[0].Size != int64(len(body)) || files[1].Size != 0 {
			t.Fatal("wrong file metadata", err)
		}
		stream, err := v.manager.Open(ctx, v.id, 0)
		if err != nil {
			t.Fatal(err)
		}
		empty, err := v.manager.Open(ctx, v.id, 1)
		if err != nil {
			t.Fatal(err)
		}
		if b, err := io.ReadAll(empty); err != nil || len(b) != 0 {
			t.Fatal("empty file", err)
		}
		empty.Close()
		after := stats()
		// One offer and possibly a policy batch marker in the sending
		// direction. Neither metadata inspection nor opening pulls bytes.
		out, in := after.BytesSent-before.BytesSent, after.BytesReceived-before.BytesReceived
		if pair[0] == host {
			out, in = in, out
		}
		if in != 0 || out == 0 || out > 1024 {
			t.Fatalf("copy traffic sent=%d received=%d", out, in)
		}
		got, err := io.ReadAll(stream)
		if err != nil || !bytes.Equal(got, body) {
			t.Fatal("lazy multi-range paste", len(got), err)
		}
		stream.Close()
	}
}

func TestLazyFileNegotiation(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		hello, ready, clip, files bool
		version                   uint8
		lazy                      bool
	}{
		{"both", true, true, true, true, 2, true},
		{"old-host", true, false, true, true, 2, false},
		{"old-viewer", false, true, true, true, 2, false},
		{"clipboard-denied", true, true, false, true, 2, false},
		{"files-denied", true, true, true, false, 2, false},
		{"legacy", true, true, true, true, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := rendezvous.VideoHello{VideoHelloPayload: rendezvous.VideoHelloPayload{Video: true, Clipboard: true, FileTransfer: true, ClipboardVersion: 2}, ClipboardLazyFiles: tc.hello}
			r := rendezvous.VideoReady{VideoReadyPayload: rendezvous.VideoReadyPayload{ControlMode: "desktop", Clipboard: tc.clip, FileTransfer: tc.files, ClipboardVersion: tc.version}, ClipboardLazyFiles: tc.ready}
			v := agreedVideoCapabilities(h, r)
			if v.ClipboardLazyFiles != tc.lazy || v.Clipboard != tc.clip || v.FileTransfer != tc.files {
				t.Fatal("capability intersection", v)
			}
			r.ClipboardLazyFiles = v.ClipboardLazyFiles
			caps := map[string]bool{"clipboard": true, "clipboard_v2": true, "file_transfer": true}
			if !validLazyChannels(r, caps) {
				t.Fatal("signed lazy selection required a redundant SDP flag")
			}
			for channel := range caps {
				caps[channel] = false
				if validLazyChannels(r, caps) == tc.lazy {
					t.Fatal("inconsistent channel selection", channel)
				}
				caps[channel] = true
			}
			if !replacementHelloAllowed(v, h) {
				t.Fatal("denied downgrade")
			}
			if !tc.lazy {
				upgrade := v
				upgrade.ClipboardLazyFiles = true
				if replacementHelloAllowed(upgrade, v) {
					t.Fatal("capability gained on retry")
				}
			}
			s := &sharingEpoch{v2: v.ClipboardVersion == 2, lazyFiles: v.ClipboardLazyFiles}
			for op := clipboardwire.OpFileOffer; op <= clipboardwire.OpFileCancel; op++ {
				if k := s.frameKind([]byte{2, byte(op)}); (k == kindLazyFile) != tc.lazy {
					t.Fatal("ungated opcode", op)
				}
			}
			if k := s.frameKind([]byte{1, byte(clipboardwire.KindFileList)}); (k == clipboardwire.KindFileList) == tc.lazy {
				t.Fatal("Slice 3 selection")
			}
		})
	}
}

func testFileContent(t *testing.T, data []byte) winclipboard.Content {
	t.Helper()
	path := filepath.Join(t.TempDir(), "virtual.txt")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return winclipboard.Content{Item: clipboardwire.Item{Kind: clipboardwire.KindFileList}, LocalPaths: []string{path}}
}

type blockedPaste struct{ started chan struct{} }

func (p blockedPaste) Pull(ctx context.Context, _ clipboardwire.FileContentPullReq) ([]byte, error) {
	close(p.started)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestLazyClipboardRevocation(t *testing.T) {
	for _, reason := range []string{hostLoginScreen, hostDesktopUnknown, hostDesktopSwitching, "UAC", "clipboard", "files", "host-policy", "remote-policy", "local-copy", "disconnect"} {
		t.Run(reason, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			b, c, _ := loopSharing(t)
			b.legacy = false
			var desktop atomic.Value
			desktop.Store(hostOrdinaryDesktop)
			b.desktopState = func() string { return desktop.Load().(string) }
			dir := t.TempDir()
			s := newSharingEpoch(ctx, b, preferencesFor(dir, strings.Repeat("a", 64)), b.controllerGate(), true, true, false)
			s.v2, s.lazyFiles, s.hostDir = true, true, dir
			s.remotePolicy.Store(&clipboardPolicy{Generation: 1, Clipboard: true, Files: true})
			s.activate()
			defer s.close()
			sharingWait(t, "ordinary desktop", func() bool {
				c.mu.Lock()
				defer c.mu.Unlock()
				return c.resets > 0 && c.options.LazyFiles && c.options.Allowed()
			})
			g := s.clipboardGrant()
			offer := clipboardwire.FileOffer{OfferID: clipboardwire.Ref{Origin: [16]byte{9}, Generation: 1, UpdateID: 1}, Entries: []clipboardwire.FileDescriptorEntry{{Name: "read.txt", Size: 4}}}
			frames, err := clipboardwire.EncodeFileOffer(offer)
			if err != nil {
				t.Fatal(err)
			}
			for _, frame := range frames {
				s.clips <- clipboardDelivery{clipFrame{frame, g}, s.latestCopy.Load()}
			}
			virtual := simAwait(t, ctx, c.virtual)
			m := virtual.manager
			// Stall the source so each transition must actively interrupt a
			// read, without relying on its network timeout to fail the test.
			// InstallRemoteFiles publishes c.virtual before pushFile commits the
			// staged offer on the sharing goroutine; wait for CommitRemote to
			// clear m.staged before replacing the offer with the stalled source.
			p := blockedPaste{make(chan struct{})}
			offer.OfferID.UpdateID++
			var installErr error
			sharingWait(t, "commit staged offer", func() bool {
				installErr = m.InstallRemote(ctx, offer, time.Minute, p, nil)
				return !errors.Is(installErr, clipboardwire.ErrFileBusy)
			})
			if installErr != nil {
				t.Fatal(installErr)
			}
			stream, err := m.Open(ctx, offer.OfferID, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			done := make(chan error, 1)
			go func() { _, err := stream.Read(make([]byte, 4)); done <- err }()
			simAwait(t, ctx, p.started)
			switch reason {
			case "clipboard", "files":
				if err := s.prefs.set(reason == "files", false); err != nil {
					t.Fatal(err)
				}
			case "host-policy":
				if err := setHostClipboardAllowed(dir, false); err != nil {
					t.Fatal(err)
				}
			case "remote-policy":
				s.remotePolicy.Store(&clipboardPolicy{Generation: 2, Files: true})
				select {
				case s.policyChanged <- struct{}{}:
				default:
				}
			case "local-copy":
				c.copy(winclipboard.Content{Item: clipboardwire.Item{Kind: clipboardwire.KindText, Text: "new copy"}})
			case "disconnect":
				s.close()
			default:
				desktop.Store(reason)
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("read survived transition")
				}
			case <-time.After(time.Second):
				t.Fatal("blocked read was not cancelled")
			}
			if _, err := m.Open(ctx, offer.OfferID, 0); err == nil {
				t.Fatal("late open accepted")
			}
			if _, err := m.Descriptor(offer.OfferID); err == nil {
				t.Fatal("stale descriptor")
			}
			if reason != "local-copy" && s.clipAllowed(g, kindLazyFile) {
				t.Fatal("old grant still active")
			}
		})
	}
}

func TestLazyFilePullRevokedOnNewCopy(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	b, c, _ := loopSharing(t)
	sent := make(chan []byte, 8)
	opts := winclipboard.Options{Origin: "local", Generation: 1, LazyFiles: true, Allowed: func() bool { return true }, AllowedKind: func(clipboardwire.Kind) bool { return true }}
	w, err := openEndpoint(ctx, b.watch, opts, true, func(ctx context.Context, b []byte) error { sent <- b; return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	content := testFileContent(t, []byte("data"))
	c.copy(content)
	var assembler clipboardwire.FileOfferAssembler
	raw := simAwait(t, ctx, sent)
	offer, err := assembler.Push(raw)
	if err != nil || offer == nil || bytes.Contains(raw, []byte(filepath.Dir(content.LocalPaths[0]))) {
		t.Fatal("invalid metadata", err)
	}
	req := clipboardwire.FileContentPullReq{OfferID: offer.OfferID, FileIndex: 0, Length: 4, RequestID: 2}
	c.copy(content)
	if !clipboardwire.StartsFileOffer(simAwait(t, ctx, sent)) {
		t.Fatal("missing replacement")
	}
	bad, _ := clipboardwire.EncodeFileFrame(req)
	if _, err := w.Push(bad); err != nil {
		t.Fatal(err)
	}
	response, err := clipboardwire.DecodeFileFrame(simAwait(t, ctx, sent))
	if err != nil || response != (clipboardwire.FileContentPullCancel{FileContentPullReq: req, Code: clipboardwire.CodeStale}) {
		t.Fatal("stale request received bytes", response, err)
	}
}

func TestLazyClipboardFallbackEndpoint(t *testing.T) {
	b, c, _ := loopSharing(t)
	events := make(chan winclipboard.Content, 1)
	opts := winclipboard.Options{Origin: "legacy", Generation: 1, Allowed: func() bool { return true }, AllowedKind: func(clipboardwire.Kind) bool { return true }, OnChange: func(c winclipboard.Content) { events <- c }}
	w, err := openEndpoint(t.Context(), b.watch, opts, true, func(context.Context, []byte) error { t.Error("sent a lazy frame to v2-only peer"); return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	c.copy(testFileContent(t, []byte("legacy")))
	if len(events) != 1 {
		t.Fatal("missing Slice 3 callback")
	}
	for op := clipboardwire.OpFileOffer; op <= clipboardwire.OpFileCancel; op++ {
		if _, err := w.Push([]byte{clipboardwire.Version2, byte(op)}); !errors.Is(err, winclipboard.ErrUnsupported) {
			t.Fatal("accepted unnegotiated file opcode", op, err)
		}
	}
}

type failingFileWatcher struct {
	*loopClipboard
	fail   error
	during func()
}

func (w *failingFileWatcher) InstallRemoteFiles(m *winclipboard.DelayedFileOfferManager, id clipboardwire.Ref, seq uint32) error {
	if _, err := m.Descriptor(id); err != nil {
		return err
	}
	if w.during != nil {
		w.during()
	}
	return w.fail
}

func TestLazyFilePublicationRollback(t *testing.T) {
	ctx := t.Context()
	w := &failingFileWatcher{loopClipboard: &loopClipboard{seq: 1}}
	opts := winclipboard.Options{Origin: "local", Generation: 1, Allowed: func() bool { return true }, AllowedKind: func(clipboardwire.Kind) bool { return true }}
	f := newDelayedFiles(ctx, opts, func(context.Context, []byte) error { return nil })
	defer f.disable()
	d := delayedClipboard{ctx: ctx, files: f, delayedWatcher: w}
	offer := clipboardwire.FileOffer{OfferID: clipboardwire.Ref{Origin: [16]byte{2}, Generation: 1, UpdateID: 1}, Entries: []clipboardwire.FileDescriptorEntry{{Name: "item", Size: 1}}}
	push := func() error {
		frames, err := clipboardwire.EncodeFileOffer(offer)
		if err != nil {
			t.Fatal(err)
		}
		return d.pushFile(frames[0])
	}
	if err := push(); err != nil {
		t.Fatal(err)
	}
	original := offer.OfferID
	stream, err := f.manager.Open(ctx, original, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	w.during = func() {
		if _, err := stream.Seek(0, io.SeekCurrent); err != nil {
			t.Fatal("early revocation", err)
		}
	}
	for _, failure := range []error{winclipboard.ErrNoUpdate, winclipboard.ErrPaused, winclipboard.ErrUnsupported} {
		offer.OfferID.UpdateID++
		w.fail = failure
		if err := push(); err != failure {
			t.Fatal(err)
		}
		if _, err := f.manager.Descriptor(original); err != nil {
			t.Fatal("lost previous offer", err)
		}
		if _, err := f.manager.Descriptor(offer.OfferID); err != clipboardwire.ErrFileStale {
			t.Fatal("retained failed offer", err)
		}
	}
	w.fail = nil
	offer.OfferID.UpdateID++
	if err := push(); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Seek(0, io.SeekCurrent); err == nil {
		t.Fatal("old stream survived commit")
	}
	w.during = f.revoke
	offer.OfferID.UpdateID++
	if err := push(); err != clipboardwire.ErrFileStale {
		t.Fatal("local revocation lost", err)
	}
	if _, err := f.manager.Descriptor(offer.OfferID); err == nil {
		t.Fatal("late commit resurrected a revoked offer")
	}
}

// Only the native calls are simulated. Publication, the file lease, range
// protocol and staged text render all run through the paired endpoint.
type publicationClipboard struct {
	*loopClipboard
	installText func(clipboardwire.Message) (winclipboard.InstallResult, error)
	binding     atomic.Pointer[clipboardwire.Message]
}

func (w *publicationClipboard) InstallRemoteOfferResult(m clipboardwire.Message) (winclipboard.InstallResult, error) {
	return w.installText(m)
}

func (w *publicationClipboard) InstallRemoteFilesResult(manager *winclipboard.DelayedFileOfferManager, id clipboardwire.Ref, seq uint32) (winclipboard.InstallResult, error) {
	if err := w.InstallRemoteFiles(manager, id, seq); err != nil {
		return winclipboard.InstallResult{Outcome: winclipboard.InstallUnchanged}, err
	}
	return winclipboard.InstallResult{Outcome: winclipboard.InstallPublished, OwnerCurrent: true, Sequence: w.FileSequence(), PublishEpoch: id.UpdateID}, nil
}

func (w *publicationClipboard) RenderBinding(id clipboardwire.Ref) (clipboardwire.Message, uint64, bool) {
	if m := w.binding.Load(); m != nil && m.Ref == id {
		return *m, id.UpdateID, true
	}
	return clipboardwire.Message{}, 0, false
}

func TestClipboardLeaseRevalidationDuringPublication(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	b, c, _ := loopSharing(t)
	c.installed = make(chan clipboardwire.Message, 1)
	native := &publicationClipboard{loopClipboard: c}
	entered, release := make(chan struct{}), make(chan struct{})
	rendered := make(chan winclipboard.Rendered, 1)
	native.installText = func(m clipboardwire.Message) (winclipboard.InstallResult, error) {
		result := winclipboard.InstallResult{PublishEpoch: m.UpdateID, Outcome: winclipboard.InstallUnchanged}
		if m.UpdateID == 2 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
			}
			return result, clipboardwire.ErrFileBusy
		}
		// Emulate WM_RENDERFORMAT before the STA returns to commit.
		native.binding.Store(&m)
		out, err := c.renderer()(ctx, requestFor(m), m.TextLen)
		if err != nil {
			return result, err
		}
		rendered <- out
		if err = c.InstallRemoteOffer(m); err != nil {
			return result, err
		}
		result.Outcome, result.OwnerCurrent, result.Sequence = winclipboard.InstallPublished, true, c.FileSequence()
		return result, nil
	}
	watch := func(o winclipboard.Options) (sessionWatcher, error) {
		_, err := b.watch(o)
		return native, err
	}
	sent := make(chan []byte, 8)
	opts := winclipboard.Options{Origin: "local", Generation: 1, LazyFiles: true,
		Allowed: func() bool { return ctx.Err() == nil }, AllowedKind: func(clipboardwire.Kind) bool { return true }}
	w, err := openEndpoint(ctx, watch, opts, true, func(_ context.Context, raw []byte) error {
		sent <- bytes.Clone(raw)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = w.Close() }()
	push := func(raw []byte, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Push(raw); err != nil {
			t.Fatal(err)
		}
	}
	data := []byte("file")
	id := clipboardwire.Ref{Origin: [16]byte{27}, Generation: diag.NewTrace(), UpdateID: 1}
	frames, err := clipboardwire.EncodeFileOffer(clipboardwire.FileOffer{OfferID: id,
		Entries: []clipboardwire.FileDescriptorEntry{{Name: "old.txt", Size: int64(len(data))}}})
	if err != nil {
		t.Fatal(err)
	}
	push(frames[0], nil)
	v := simAwait(t, ctx, c.virtual)
	f := w.(*delayedClipboard).files
	sharingWait(t, "native file publication", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.published == id
	})
	stream, err := v.manager.Open(ctx, id, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	revoke, _ := clipboardwire.EncodeFileRevoke(clipboardwire.FileRevoke{OfferID: id, Reason: clipboardwire.RevokeReplaced})
	if _, err := w.Push(revoke); !errors.Is(err, winclipboard.ErrUnsupported) {
		t.Fatal("unnegotiated group revocation", err)
	}
	text := clipboardwire.Message{Ref: id, Opcode: clipboardwire.OpOffer, Format: clipboardwire.FormatUTF8, TextLen: 3}
	text.UpdateID++
	push(clipboardwire.EncodeV2(text))
	simAwait(t, ctx, entered)
	// A busy range and a contended native install must both be recoverable.
	// The ordered reader must remain available throughout the contention.
	result := make(chan error, 1)
	got := make([]byte, len(data))
	for attempt := range 2 {
		go func() { _, e := stream.Read(got); result <- e }()
		frame, err := clipboardwire.DecodeFileFrame(simAwait(t, ctx, sent))
		if err != nil || frame.Request().OfferID != id {
			t.Fatal("lost active stream", err)
		}
		req := frame.Request()
		if attempt == 0 {
			busy, err := clipboardwire.EncodeFileFrame(clipboardwire.FileContentPullCancel{FileContentPullReq: req, Code: clipboardwire.CodeBusy})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.Push(busy); !errors.Is(err, clipboardwire.ErrFileBusy) {
				t.Fatal("reader lost the busy response", err)
			}
			if err := simAwait(t, ctx, result); !errors.Is(err, clipboardwire.ErrFileBusy) {
				t.Fatal("transient range failure", err)
			}
			close(release)
			sharingWait(t, "publication reconciliation", func() bool {
				for _, e := range diag.Default.Snapshot().Events {
					if e.Stage == diag.PublicationReconciled && e.GrantRev == id.Generation && e.Operation == text.UpdateID && e.Cause == uint16(winclipboard.InstallUnchanged) {
						return true
					}
				}
				return false
			})
			continue
		}
		push(clipboardwire.EncodeFileFrame(clipboardwire.FileContentPullResp{FileContentPullReq: req, SHA256: sha256.Sum256(data)}))
		push(clipboardwire.EncodeFileFrame(clipboardwire.FileContentPullChunk{FileContentPullReq: req, Data: data}))
		if err := simAwait(t, ctx, result); err != nil || !bytes.Equal(got, data) {
			t.Fatal("same lease did not resume", err)
		}
	}
	text.UpdateID++
	push(clipboardwire.EncodeV2(text))
	req, err := clipboardwire.DecodeV2(simAwait(t, ctx, sent))
	if err != nil || req.Ref != text.Ref || req.Opcode != clipboardwire.OpRequest || req.Format != text.Format {
		t.Fatal("missing staged render request", err)
	}
	sender, err := clipboardwire.NewChunkSender(req, []byte("new"))
	if err != nil {
		t.Fatal(err)
	}
	push(clipboardwire.EncodeV2(sender.Begin()))
	push(sender.NextChunk(nil))
	if ack, err := clipboardwire.DecodeV2(simAwait(t, ctx, sent)); err != nil || ack.Opcode != clipboardwire.OpComplete || ack.Ref != text.Ref {
		t.Fatal("invalid staged ACK", err)
	}
	if string(simAwait(t, ctx, rendered).Data) != "new" || simAwait(t, ctx, c.installed).Ref != text.Ref {
		t.Fatal("staged render mismatch")
	}
	if _, err := stream.ReadAt(got, 0); err == nil {
		t.Fatal("cached stream survived confirmed replacement")
	}
}

func TestClipboardFileFirstFragmentPinsSequenceAndWatermark(t *testing.T) {
	ctx := t.Context()
	f := newDelayedFiles(ctx, winclipboard.Options{Origin: "local", Generation: 1,
		Allowed: func() bool { return true }, AllowedKind: func(clipboardwire.Kind) bool { return true }}, nil)
	defer f.disable()
	o := clipboardwire.FileOffer{OfferID: clipboardwire.Ref{Origin: [16]byte{7}, Generation: 1, UpdateID: 1}}
	for i := range 100 {
		o.Entries = append(o.Entries, clipboardwire.FileDescriptorEntry{Name: strings.Repeat("x", 150) + string(rune('一'+i))})
	}
	frames, err := clipboardwire.EncodeFileOffer(o)
	if err != nil || len(frames) != 2 {
		t.Fatal("invalid fragmented offer", err)
	}
	if got, err := f.receiveOffer(frames[0], 10); err != nil || got != nil {
		t.Fatal("premature stage", err)
	}
	if _, err := f.receiveOffer(frames[1], 11); !errors.Is(err, winclipboard.ErrNoUpdate) {
		t.Fatal("sequence change allowed a stale publication", err)
	}
	if _, err := f.manager.Descriptor(o.OfferID); !errors.Is(err, clipboardwire.ErrFileStale) {
		t.Fatal("sequence change retained a staged lease", err)
	}
	if _, err := f.receiveOffer(frames[0], 11); !errors.Is(err, clipboardwire.ErrFileStale) {
		t.Fatal("a late fragment reset the watermark", err)
	}
	o.OfferID.UpdateID++
	frames, err = clipboardwire.EncodeFileOffer(o)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range frames {
		if _, err := f.receiveOffer(b, 11); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.manager.Descriptor(o.OfferID); err != nil {
		t.Fatal("next valid copy failed", err)
	}
}
