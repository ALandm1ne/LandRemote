package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"landremote/internal/clipboardwire"
	"landremote/internal/winclipboard"
)

// AgentMessage is one local record, never a network envelope. Only file
// staging metadata carries paths. Text/image frames stay opaque in SYSTEM.
type AgentMessage struct {
	Kind byte
	Data []byte
}

const (
	agentChallenge byte = iota + 1
	agentHello
	agentStart
	agentReady
	agentFrame
	agentFiles
	agentStage
	agentShutdown
)

var errAgent = errors.New("clipboard agent unavailable")
var errAgentExit = errors.New("无法确认剪贴板代理进程已退出")

type clipboardAgentExitKey struct{}

// The sharing worker joins each watcher but treats clipboard failures as
// nonfatal. Keep unverified exits across all grants and reconnects so the
// host can still refuse maintenance after the worker has returned.
func trackClipboardAgentExits(ctx context.Context) (context.Context, func() error) {
	var failed atomic.Bool
	return context.WithValue(ctx, clipboardAgentExitKey{}, &failed), func() error {
		if failed.Load() {
			return errAgentExit
		}
		return nil
	}
}

func recordClipboardAgentExit(ctx context.Context, err error) error {
	if err != nil {
		if failed, ok := ctx.Value(clipboardAgentExitKey{}).(*atomic.Bool); ok {
			failed.Store(true)
		}
	}
	return err
}

func validAgentSize(kind byte, n int) bool {
	switch kind {
	case agentChallenge, agentHello:
		return n == 32
	case agentStart:
		return n > 0 && n <= 1024
	case agentFrame:
		return n >= 2 && n <= clipboardwire.MaxWireMessageBytes
	case agentFiles, agentStage:
		return n > 0 && n <= 2<<20
	case agentShutdown, agentReady:
		return n == 0
	}
	return false
}
func readAgentMessage(r io.Reader) (AgentMessage, error) {
	var h [5]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return AgentMessage{}, err
	}
	n := int(binary.LittleEndian.Uint32(h[1:]))
	if !validAgentSize(h[0], n) {
		return AgentMessage{}, errAgent
	}
	m := AgentMessage{h[0], make([]byte, n)}
	_, err := io.ReadFull(r, m.Data)
	return m, err
}

type agentStream interface {
	io.ReadWriteCloser
	SetWriteDeadline(time.Time) error
	SetReadDeadline(time.Time) error
}
type agentPipe struct {
	agentStream
	mu sync.Mutex
}

func (p *agentPipe) write(kind byte, data []byte) error {
	if !validAgentSize(kind, len(data)) {
		return errAgent
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var h [5]byte
	h[0] = kind
	binary.LittleEndian.PutUint32(h[1:], uint32(len(data)))
	timeout := 2 * time.Second
	if kind == agentFrame {
		timeout = clipboardwire.FileRequestTimeout
	}
	if p.SetWriteDeadline(time.Now().Add(timeout)) != nil {
		return errAgent
	}
	for _, b := range [][]byte{h[:], data} {
		if len(b) == 0 {
			continue
		}
		if n, err := p.Write(b); err != nil || n != len(b) {
			_ = p.Close()
			return errAgent
		}
	}
	return nil
}
func (p *agentPipe) expect(kind byte) ([]byte, error) {
	m, err := readAgentMessage(p)
	if err != nil || m.Kind != kind {
		return nil, errAgent
	}
	return m.Data, nil
}
func (p *agentPipe) challenge() error {
	var nonce [32]byte
	rand.Read(nonce[:])
	if p.write(agentChallenge, nonce[:]) != nil {
		return errAgent
	}
	reply, err := p.expect(agentHello)
	if err != nil || subtle.ConstantTimeCompare(reply, nonce[:]) != 1 {
		return errAgent
	}
	return nil
}

type agentConfig struct {
	Origin               string
	Generation           uint64
	V2, Clipboard, Files bool
	ParentHandle         uintptr
}
type agentFileList struct {
	Item  clipboardwire.Item
	Paths []string
}

func (p *agentPipe) files(kind byte, i clipboardwire.Item, paths []string) error {
	if i.Kind != clipboardwire.KindFileList || len(paths) != len(i.Files) {
		return errAgent
	}
	b, err := json.Marshal(agentFileList{i, paths})
	if err != nil {
		return errAgent
	}
	return p.write(kind, b)
}
func parseAgentFiles(b []byte) (agentFileList, error) {
	var f agentFileList
	if json.Unmarshal(b, &f) != nil || f.Item.Kind != clipboardwire.KindFileList || len(f.Paths) != len(f.Item.Files) || len(f.Paths) == 0 || len(f.Paths) > clipboardwire.MaxFileEntries || len(f.Item.ImagePNG) != 0 || f.Item.Text != "" {
		return agentFileList{}, errAgent
	}
	if _, err := clipboardwire.Digest(f.Item); err != nil {
		return agentFileList{}, errAgent
	}
	return f, nil
}

type agentProxy struct {
	*agentPipe
	ctx      context.Context
	done     chan struct{}
	waitExit func() error
	exitErr  error                     // published by closing done
	assembly clipboardwire.Reassembler // v1 file announcements only
}

func (a *agentProxy) Done() <-chan struct{} { return a.done }
func (a *agentProxy) SetPaused(paused bool) {
	// The parent creates a new agent for each desktop/policy generation.
	if paused {
		_ = a.write(agentShutdown, nil)
	}
}
func (a *agentProxy) Close() error {
	err := a.agentPipe.Close()
	<-a.done
	if errors.Is(err, os.ErrClosed) {
		return a.exitErr
	}
	return errors.Join(err, a.exitErr)
}
func (a *agentProxy) Push(b []byte) (*clipboardwire.Item, error) {
	if err := a.write(agentFrame, b); err != nil {
		return nil, err
	}
	if b[0] == 1 && clipboardwire.Kind(b[1]) == clipboardwire.KindFileList {
		return a.assembly.Push(b)
	}
	return nil, nil
}
func (a *agentProxy) WriteStaged(i clipboardwire.Item, paths []string) error {
	return a.files(agentStage, i, paths)
}
func (a *agentProxy) receive(o winclipboard.Options, v2 bool, send clipboardSend) {
	// The reader is the sole owner of the process handle, including on
	// unexpected EOF. Concurrent Close callers all wait for the same exit.
	defer func() {
		_ = a.agentPipe.Close()
		if a.waitExit != nil {
			a.exitErr = recordClipboardAgentExit(a.ctx, a.waitExit())
		}
		close(a.done)
	}()
	for a.ctx.Err() == nil {
		m, err := readAgentMessage(a)
		if err != nil {
			return
		}
		switch m.Kind {
		case agentFrame:
			k := clipboardFrameKind(m.Data, v2)
			if k == 0 || k == clipboardwire.KindFileList || !o.AllowedKind(k) || send(a.ctx, m.Data) != nil {
				return
			}
		case agentFiles:
			f, err := parseAgentFiles(m.Data)
			if err != nil || !o.AllowedKind(clipboardwire.KindFileList) {
				return
			}
			o.OnChange(winclipboard.Content{Item: f.Item, LocalPaths: f.Paths})
		default:
			return
		}
	}
}

// The agent owns the listener, v1 codec and all delayed rendering. Closing
// the parent lease, the IPC stream, or Shutdown revokes the entire grant.
func serveClipboardAgent(parent context.Context, p *agentPipe, c agentConfig, watch clipboardWatch, desktop func() bool) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	interrupt := context.AfterFunc(ctx, func() { _ = p.Close() })
	defer interrupt()
	allowed := func() bool { return ctx.Err() == nil && desktop() }
	grant := sharingGrant{peerFeatures: peerFeatures{c.Clipboard, c.Files}}
	send := func(call context.Context, b []byte) error {
		if call.Err() != nil || !allowed() {
			return winclipboard.ErrPaused
		}
		return p.write(agentFrame, b)
	}
	o := winclipboard.Options{Origin: c.Origin, Generation: c.Generation, Allowed: allowed, AllowedKind: grant.permits}
	o.OnChange = func(v winclipboard.Content) {
		if !allowed() || !grant.permits(v.Item.Kind) {
			return
		}
		if v.Item.Kind == clipboardwire.KindFileList {
			_ = p.files(agentFiles, v.Item, v.LocalPaths)
			return
		}
		if !c.V2 {
			frames, err := clipboardwire.EncodeItem(v.Item)
			if err != nil {
				return
			}
			for _, b := range frames {
				if send(ctx, b) != nil {
					return
				}
			}
		}
	}
	w, err := openEndpoint(ctx, watch, o, c.V2, send)
	if err != nil {
		return errAgent
	}
	defer func() { cancel(); w.SetPaused(true); _ = w.Close() }()
	if p.write(agentReady, nil) != nil {
		return errAgent
	}
	for {
		m, err := readAgentMessage(p)
		if err != nil {
			return nil
		}
		switch m.Kind {
		case agentShutdown:
			return nil
		case agentFrame:
			if !grant.permits(clipboardFrameKind(m.Data, c.V2)) {
				return errAgent
			}
			if allowed() {
				_, _ = w.Push(m.Data)
			}
		case agentStage:
			f, err := parseAgentFiles(m.Data)
			if err != nil || !c.Files {
				return errAgent
			}
			if allowed() {
				_ = w.WriteStaged(f.Item, f.Paths)
			}
		default:
			return errAgent
		}
	}
}

// The agent reader delivers v1 chunks serially. Rewrite only the envelope
// (ID at byte 3, offset at byte 15), keeping the payload opaque in SYSTEM.
func sequenceAgentFrames(send clipboardSend, next func() uint64) clipboardSend {
	var id uint64
	return func(ctx context.Context, frame []byte) error {
		if len(frame) < 19 || frame[0] != 1 {
			return errAgent
		}
		if binary.BigEndian.Uint32(frame[15:]) == 0 {
			id = next()
		}
		if id == 0 {
			return errAgent
		}
		binary.BigEndian.PutUint64(frame[3:], id)
		return send(ctx, frame)
	}
}
