package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"landremote/internal/clipboardwire"
	"landremote/internal/winclipboard"
	"landremote/internal/winservice"
)

func agentPair(t *testing.T) (*agentPipe, *agentPipe) {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })
	_ = a.SetDeadline(time.Now().Add(4 * time.Second))
	_ = b.SetDeadline(time.Now().Add(4 * time.Second))
	return &agentPipe{agentStream: a}, &agentPipe{agentStream: b}
}

// A private test-only pipe exercises the Win32 access mask, overlapped
// handles and deadlines. No SCM, process launch or desktop APIs are used.
func TestClipboardAgentLocalPipe(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sid := user.User.Sid.String()
	name := agentPipePrefix + rand.Text()
	desc := "O:" + sid + "D:P(A;;GA;;;" + sid + ")"
	h, err := createLocalClipboardPipe(name, desc)
	if err != nil {
		t.Fatal(err)
	}
	if dup, e := createLocalClipboardPipe(name, desc); e == nil {
		windows.CloseHandle(dup)
		t.Fatal("second server allowed")
	}
	client, err := dialClipboardPipe(name)
	if err != nil {
		windows.CloseHandle(h)
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err = connectAgent(ctx, h, windows.CurrentProcess()); err != nil {
		windows.CloseHandle(client)
		windows.CloseHandle(h)
		t.Fatal(err)
	}
	server := &agentPipe{agentStream: os.NewFile(uintptr(h), "server")}
	child := &agentPipe{agentStream: os.NewFile(uintptr(client), "client")}
	defer server.Close()
	defer child.Close()
	sd, err := windows.GetSecurityInfo(client, windows.SE_KERNEL_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	owner, _, err := sd.Owner()
	if err != nil || owner.String() != sid {
		t.Fatal("pipe identity")
	}
	var pid uint32
	if windows.GetNamedPipeClientProcessId(h, &pid) != nil || pid != uint32(os.Getpid()) || windows.GetNamedPipeServerProcessId(client, &pid) != nil || pid != uint32(os.Getpid()) {
		t.Fatal("pipe PID")
	}
	until, _ := ctx.Deadline()
	if server.SetReadDeadline(until) != nil || child.SetReadDeadline(until) != nil {
		t.Fatal("missing pipe deadline support")
	}
	go func() {
		b, err := child.expect(agentChallenge)
		if err == nil {
			_ = child.write(agentHello, b)
		}
	}()
	if err = server.challenge(); err != nil {
		t.Fatal(err)
	}
}

func TestClipboardAgentFramingAndChallenge(t *testing.T) {
	for _, kind := range []byte{0, agentFrame, agentHello, agentShutdown, 255} {
		var h [5]byte
		h[0] = kind
		binary.LittleEndian.PutUint32(h[1:], ^uint32(0))
		if _, err := readAgentMessage(bytes.NewReader(h[:])); err != errAgent {
			t.Fatal("unbounded read")
		}
	}
	for _, wrong := range []bool{true, false} {
		p, child := agentPair(t)
		go func() {
			b, err := child.expect(agentChallenge)
			if err != nil {
				return
			}
			if wrong {
				b[0] ^= 1
			}
			_ = child.write(agentHello, b)
		}()
		if (p.challenge() != nil) != wrong {
			t.Fatal("challenge validation")
		}
	}
}

func TestClipboardAgentTokenAndClientBinding(t *testing.T) {
	a := winservice.ClipboardAgent{UserSID: "user", PID: 24, SessionID: 3}
	for _, tc := range []struct {
		pid, session uint32
		user         string
		il           winservice.IntegrityLevel
		ok           bool
	}{
		{24, 3, "user", winservice.IntegrityMedium, true},
		{23, 3, "user", winservice.IntegrityMedium, false},
		{24, 4, "user", winservice.IntegrityMedium, false},
		{24, 3, "other", winservice.IntegrityMedium, false},
		{24, 3, "user", winservice.IntegrityHigh, false},
		{24, 3, systemUserSID, winservice.IntegritySystem, false},
	} {
		token := winservice.ClipboardTokenInfo{UserSID: tc.user, SessionID: tc.session, Primary: true, Interactive: true, Integrity: tc.il}
		check := func() error {
			if !token.IsInteractiveMedium() {
				return errAgent
			}
			return nil
		}
		err := authenticateAgent(&a, tc.user, tc.session, tc.pid, func(uint32) error { return check() })
		if (err == nil) != tc.ok {
			t.Fatal("client identity mismatch")
		}
		if tc.il != winservice.IntegrityMedium {
			checked := false
			if runClipboardAgent(t.Context(), []string{"--pipe", agentPipePrefix + strings.Repeat("0", 48)}, func() error { checked = true; return check() }) == nil || !checked {
				t.Fatal("self check bypassed")
			}
		}
	}
}

func TestClipboardAgentLease(t *testing.T) {
	for _, exit := range []string{"shutdown", "parent", "eof"} {
		t.Run(exit, func(t *testing.T) {
			b, c, _ := loopSharing(t)
			c.installed = make(chan clipboardwire.Message, 2)
			p, child := agentPair(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- serveClipboardAgent(ctx, child, agentConfig{Origin: "agent", Generation: 1, V2: true, Clipboard: true}, b.watch, func() bool { return true })
			}()
			if _, err := p.expect(agentReady); err != nil {
				t.Fatal(err)
			}
			go c.copy(winclipboard.Content{Item: clipboardwire.Item{Kind: clipboardwire.KindText, Text: "agent text"}})
			data, err := p.expect(agentFrame)
			offer, e := clipboardwire.DecodeV2(data)
			if err != nil || e != nil || offer.Opcode != clipboardwire.OpOffer {
				t.Fatal("agent offer")
			}
			request := requestFor(offer)
			raw, _ := clipboardwire.EncodeV2(request)
			if p.write(agentFrame, raw) != nil {
				t.Fatal("agent request")
			}
			var assembly clipboardwire.StreamAssembler
			for {
				raw, e := p.expect(agentFrame)
				m, err := clipboardwire.DecodeV2(raw)
				if e != nil || err != nil {
					t.Fatal("agent frame")
				}
				result, err := assembly.Push(m)
				if err != nil {
					t.Fatal(err)
				}
				if result != nil {
					if string(result) != "agent text" {
						t.Fatal("render data")
					}
					break
				}
			}
			request.Opcode = clipboardwire.OpComplete
			raw, _ = clipboardwire.EncodeV2(request)
			if p.write(agentFrame, raw) != nil {
				t.Fatal("agent ACK")
			}
			switch exit {
			case "shutdown":
				_ = p.write(agentShutdown, nil)
			case "parent":
				cancel()
			case "eof":
				_ = p.Close()
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("orphaned agent")
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			if !c.paused || c.options.Allowed() {
				t.Fatal("listener survived parent")
			}
		})
	}
}

func TestClipboardPolicyMachineDirectory(t *testing.T) {
	token, err := winservice.CurrentClipboardToken()
	if err != nil || token.UserSID == systemUserSID {
		t.Skip("requires a user process with isolated environment")
	}
	shared, local := t.TempDir(), t.TempDir()
	t.Setenv("ProgramData", shared)
	t.Setenv("LOCALAPPDATA", local)
	dir := filepath.Join(shared, "LandRemote")
	if err := setHostClipboardAllowed(dir, false); err != nil {
		t.Fatal(err)
	}
	dir = filepath.Dir(openPeerStore(dir).path)
	if allowed, err := readHostClipboardAllowed(dir); err != nil || allowed {
		t.Fatal("host veto ignored")
	}
	if _, err := os.Stat(filepath.Join(dir, hostClipboardPolicyName)); !os.IsNotExist(err) {
		t.Fatal("policy in shared directory")
	}
	if _, err := os.Stat(filepath.Join(local, "LandRemote", hostClipboardPolicyName)); err != nil {
		t.Fatal("missing user policy")
	}
}

func TestAgentV1CopySequence(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	b, c, _ := loopSharing(t)
	s := newSharingEpoch(ctx, b, preferencesFor(t.TempDir(), "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), func() uint64 { return 1 }, true, true, false)
	defer s.close()
	s.active.Store(true)
	s.remotePolicy.Store(&clipboardPolicy{Generation: 1, Clipboard: true, Files: true})
	g := s.clipboardGrant()
	s.applied.Store(&g)
	received := make(chan clipboardwire.Item, 2)
	var assembly clipboardwire.Reassembler
	o, send := s.watcherCallbacks(ctx, g, func(_ context.Context, frame []byte) error {
		item, err := assembly.Push(frame)
		if item != nil {
			received <- *item
		}
		return err
	})
	p, child := agentPair(t)
	done := make(chan error, 1)
	go func() {
		done <- serveClipboardAgent(ctx, child, agentConfig{Origin: o.Origin, Generation: 1, Clipboard: true, Files: true}, b.watch, func() bool { return true })
	}()
	if _, err := p.expect(agentReady); err != nil {
		t.Fatal(err)
	}
	proxy := &agentProxy{agentPipe: p, ctx: ctx, done: make(chan struct{})}
	go proxy.receive(o, false, send)
	defer proxy.Close()
	var echo clipboardwire.EchoFilter
	for i, kind := range []clipboardwire.Kind{clipboardwire.KindText, clipboardwire.KindFileList, clipboardwire.KindText} {
		content := winclipboard.Content{Item: clipboardwire.Item{Kind: kind}}
		if kind == clipboardwire.KindText {
			content.Item.Text = strings.Repeat("a", clipboardwire.MaxChunkPayload+1+i)
		} else {
			content.Item.Files = []clipboardwire.FileEntry{{Name: "test.txt", Size: 1}}
			content.LocalPaths = []string{"test.txt"}
		}
		c.copy(content)
		var item clipboardwire.Item
		if kind == clipboardwire.KindFileList {
			item = simAwait(t, ctx, s.copies).Item
		} else {
			item = simAwait(t, ctx, received)
		}
		if item.Origin != o.Origin || item.UpdateID != uint64(i+1) || echo.Suppress(item, 0) {
			t.Fatalf("copy %d got id %d or was suppressed", i, item.UpdateID)
		}
		echo.Record(item, uint32(i+1))
	}
	proxy.SetPaused(true)
	if err := simAwait(t, ctx, done); err != nil {
		t.Fatal(err)
	}
}

// Exercise both directions through the actual bounded agentFrame reader and
// writer. The SYSTEM-side proxy must never receive a local source path.
func TestClipboardAgentLazyFileFrames(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	b, c, _ := loopSharing(t)
	parent, child := agentPair(t)
	cfg := clipboardAgentStart{agentConfig: agentConfig{Origin: "agent", Generation: 1, V2: true, Clipboard: true, Files: true}, LazyFiles: true}
	raw, err := json.Marshal(cfg)
	var started clipboardAgentStart
	if err != nil || json.Unmarshal(raw, &started) != nil || started != cfg || !validAgentSize(agentStart, len(raw)) {
		t.Fatal("invalid agent-start capability", err)
	}
	done := make(chan error, 1)
	go func() { done <- started.serve(ctx, child, b.watch, func() bool { return true }) }()
	if _, err := parent.expect(agentReady); err != nil {
		t.Fatal(err)
	}
	proxy := &agentProxy{agentPipe: parent, ctx: ctx, done: make(chan struct{})}
	sent := make(chan []byte, 16)
	g := sharingGrant{peerFeatures: peerFeatures{true, true}}
	go proxy.receive(winclipboard.Options{AllowedKind: g.permits, OnChange: func(winclipboard.Content) {
		t.Error("agent leaked local HDROP paths")
	}}, true, func(_ context.Context, frame []byte) error { sent <- frame; return nil })
	defer proxy.Close()
	push := func(raw []byte) {
		t.Helper()
		if _, err := proxy.Push(raw); err != nil {
			t.Fatal(err)
		}
	}
	send := func(m clipboardwire.FileFrame) {
		t.Helper()
		b, err := clipboardwire.EncodeFileFrame(m)
		if err != nil {
			t.Fatal(err)
		}
		push(b)
	}
	next := func(op clipboardwire.Opcode) []byte {
		t.Helper()
		b := simAwait(t, ctx, sent)
		if !clipboardwire.IsFileFrame(b) || clipboardwire.Opcode(b[1]) != op || !validAgentSize(agentFrame, len(b)) {
			t.Fatalf("expected file opcode %#x, got %x", op, b[:2])
		}
		return b
	}
	data := []byte("file bytes")
	content := testFileContent(t, data)
	c.copy(content)
	var assembler clipboardwire.FileOfferAssembler
	bits := next(clipboardwire.OpFileOffer)
	offer, err := assembler.Push(bits)
	if err != nil || offer == nil || len(offer.Entries) != 1 || offer.Entries[0].Name != "virtual.txt" ||
		bytes.Contains(bits, []byte(filepath.Dir(content.LocalPaths[0]))) || bytes.Contains(bits, data) || len(sent) != 0 {
		t.Fatal("agent sent more than metadata", err)
	}
	req := clipboardwire.FileContentPullReq{OfferID: offer.OfferID, RequestID: 1, Length: uint32(len(data))}
	send(req)
	resp, err := clipboardwire.DecodeFileFrame(next(clipboardwire.OpFileResp))
	if err != nil || resp != (clipboardwire.FileContentPullResp{FileContentPullReq: req, SHA256: sha256.Sum256(data)}) {
		t.Fatal("bad response", err)
	}
	chunk, err := clipboardwire.DecodeFileFrame(next(clipboardwire.OpFileChunk))
	if err != nil || chunk.Request() != req || !bytes.Equal(chunk.(clipboardwire.FileContentPullChunk).Data, data) {
		t.Fatal("bad range", err)
	}

	// Remote offer and local paste. No application data crosses the pipe
	// until the stream is actually read.
	offer.OfferID.Origin = [16]byte{42}
	frames, err := clipboardwire.EncodeFileOffer(*offer)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range frames {
		push(b)
	}
	virtual := simAwait(t, ctx, c.virtual)
	s, err := virtual.manager.Open(ctx, virtual.id, 0)
	if err != nil || len(sent) != 0 {
		t.Fatal("eager agent pull", err)
	}
	defer s.Close()
	result := make(chan []byte, 1)
	go func() { data, _ := io.ReadAll(s); result <- data }()
	pull, err := clipboardwire.DecodeFileFrame(next(clipboardwire.OpFilePull))
	if err != nil || pull.Request().OfferID != virtual.id {
		t.Fatal("bad paste request", err)
	}
	r := pull.Request()
	send(clipboardwire.FileContentPullResp{FileContentPullReq: r, SHA256: sha256.Sum256(data)})
	send(clipboardwire.FileContentPullChunk{FileContentPullReq: r, Data: data})
	if !bytes.Equal(simAwait(t, ctx, result), data) {
		t.Fatal("paste mismatch")
	}
	// A cancelled read sends the complete old request. A peer cannot
	// resurrect the now-replaced source with its old pull either.
	second, err := virtual.manager.Open(ctx, virtual.id, 0)
	if err != nil {
		t.Fatal(err)
	}
	go func() { data, _ := io.ReadAll(second); result <- data }()
	waiting, err := clipboardwire.DecodeFileFrame(next(clipboardwire.OpFilePull))
	if err != nil {
		t.Fatal(err)
	}
	second.Close()
	cancelled, err := clipboardwire.DecodeFileFrame(next(clipboardwire.OpFileCancel))
	if err != nil || cancelled.Request() != waiting.Request() || len(simAwait(t, ctx, result)) != 0 {
		t.Fatal("agent failed to cancel", err)
	}
	send(req)
	rejected, err := clipboardwire.DecodeFileFrame(next(clipboardwire.OpFileCancel))
	if err != nil || rejected != (clipboardwire.FileContentPullCancel{FileContentPullReq: req, Code: clipboardwire.CodeStale}) {
		t.Fatal("stale source read", err)
	}
	proxy.SetPaused(true)
	if err := simAwait(t, ctx, done); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadAt(make([]byte, 1), 0); err == nil {
		t.Fatal("cached stream survived agent exit")
	}
}

type deadlineAgentStream struct {
	agentStream
	deadline time.Time
}

func (s *deadlineAgentStream) SetWriteDeadline(t time.Time) error { s.deadline = t; return nil }
func (s *deadlineAgentStream) Write(b []byte) (int, error)        { return len(b), nil }

func TestClipboardAgentWriteBudget(t *testing.T) {
	s := &deadlineAgentStream{}
	p := agentPipe{agentStream: s}
	for _, tc := range []struct {
		kind   byte
		size   int
		budget time.Duration
	}{
		{agentChallenge, 32, 2 * time.Second}, {agentStart, 1, 2 * time.Second},
		{agentFrame, 100, clipboardwire.FileRequestTimeout}, {agentShutdown, 0, 2 * time.Second},
	} {
		start := time.Now()
		if err := p.write(tc.kind, make([]byte, tc.size)); err != nil {
			t.Fatal(err)
		}
		if s.deadline.Before(start.Add(tc.budget)) || s.deadline.After(time.Now().Add(tc.budget)) {
			t.Fatal("wrong write budget", tc.kind)
		}
	}
}
