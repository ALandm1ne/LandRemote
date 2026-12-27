package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const viewerWait = 2 * time.Minute

// Interactive viewer is the pipe server (no elevated SSH process creates UI).
// The immutable executable path also separates concurrently deployed builds.
func pipeIdentity() (string, string, error) {
	u, e := windows.GetCurrentProcessToken().GetTokenUser()
	if e != nil {
		return "", "", e
	}
	p, e := os.Executable()
	if e != nil {
		return "", "", e
	}
	sid := u.User.Sid.String()
	h := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(p))))
	return fmt.Sprintf(`\\.\pipe\landremote-p1-%s-%x`, sid, h[:12]), sid, nil
}
func listenViewer(path, sid string) (net.Listener, error) {
	return winio.ListenPipe(path, &winio.PipeConfig{SecurityDescriptor: "D:P(A;;GA;;;" + sid + ")", InputBufferSize: 64 << 10, OutputBufferSize: 64 << 10})
}

// The Qt parent shares this logon, unlike the interactive SSH bridge. Do not
// grant access to another session of the same Windows account.
func qtViewerLogonSID() (string, error) {
	return viewerLogonSID(windows.GetCurrentProcessToken())
}

func viewerLogonSID(token windows.Token) (string, error) {
	groups, err := token.GetTokenGroups()
	if err != nil {
		return "", err
	}
	for _, group := range groups.AllGroups() {
		if group.Attributes&windows.SE_GROUP_LOGON_ID == windows.SE_GROUP_LOGON_ID &&
			group.Attributes&windows.SE_GROUP_ENABLED != 0 && group.Sid != nil && group.Sid.IsValid() {
			return group.Sid.String(), nil
		}
	}
	return "", errors.New("Qt viewer: no enabled logon SID")
}

// Even a pre-created, same-name pipe must not receive the SSH negotiation.
func checkPipeServer(c net.Conn, wantSID string) error {
	return checkPipePeer(c, wantSID, windows.GetNamedPipeServerProcessId)
}
func checkPipeClient(c net.Conn, wantSID string) error {
	return checkPipePeer(c, wantSID, windows.GetNamedPipeClientProcessId)
}
func checkPipePeer(c net.Conn, wantSID string, identity func(windows.Handle, *uint32) error) error {
	pid, err := viewerPipePID(c, identity)
	if err != nil {
		return err
	}
	proc, e := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if e != nil {
		return e
	}
	defer windows.CloseHandle(proc)
	user, path, e := viewerProcessUserAndPath(proc)
	if e != nil {
		return e
	}
	if user != wantSID {
		return errors.New("IPC: different Windows user")
	}
	self, e := os.Executable()
	if e != nil {
		return e
	}
	if !strings.EqualFold(filepath.Clean(self), path) {
		return errors.New("IPC: different local executable")
	}
	return nil
}

func viewerPipePID(c net.Conn, identity func(windows.Handle, *uint32) error) (uint32, error) {
	f, ok := c.(interface{ Fd() uintptr })
	if !ok {
		return 0, errors.New("IPC: unavailable pipe identity")
	}
	var pid uint32
	if e := identity(windows.Handle(f.Fd()), &pid); e != nil {
		return 0, e
	}
	return pid, nil
}

func viewerProcessUserAndPath(proc windows.Handle) (string, string, error) {
	var token windows.Token
	if e := windows.OpenProcessToken(proc, windows.TOKEN_QUERY, &token); e != nil {
		return "", "", e
	}
	defer token.Close()
	user, e := token.GetTokenUser()
	if e != nil {
		return "", "", e
	}
	buf := make([]uint16, 32768)
	n := uint32(len(buf))
	if e = windows.QueryFullProcessImageName(proc, 0, &buf[0], &n); e != nil {
		return "", "", e
	}
	return user.User.Sid.String(), filepath.Clean(windows.UTF16ToString(buf[:n])), nil
}
func dialViewer(ctx context.Context, path, sid string) (net.Conn, error) {
	for {
		c, e := winio.DialPipeContext(ctx, path)
		if e == nil {
			if e = checkPipeServer(c, sid); e != nil {
				c.Close()
				return nil, e
			}
			return c, nil
		}
		if !errors.Is(e, windows.ERROR_FILE_NOT_FOUND) {
			return nil, e
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// Only typed negotiation/lifecycle records cross this bridge. There is no byte
// forwarding, media stream, clipboard, input handler or TCP listener.
func relay(ctx context.Context, from, to Signaling, viewerToHost bool, ips videoEndpoints) error {
	for {
		m, e := from.Receive(ctx)
		if e != nil {
			return e
		}
		terminal := false
		switch m.Kind {
		case "connect":
			if !viewerToHost {
				return errors.New("IPC: unexpected connect")
			}
		case "offer", "answer":
			if (m.Kind == "offer") != viewerToHost {
				return errors.New("IPC: unexpected SDP direction")
			}
			addr := ips.Peer
			if viewerToHost {
				addr = ips.Local
			}
			if e = checkCandidates(m.SDP, addr); e != nil {
				return e
			}
		case "input-path", "video-path":
			if m.Kind == "input-path" && ips.ControlMode == "" {
				return errors.New("IPC: no input path in read-only session")
			}
			if m.Path == nil {
				return errors.New("IPC: missing selected path")
			}
		default:
			if _, terminal = endReason(m.Kind).peerCause(); !terminal {
				return errors.New("IPC: unknown signaling kind")
			}
		}
		if m.Endpoints != nil || (m.Kind != "offer" && m.Kind != "answer" && m.SDP != "") || (m.Kind != "video-path" && m.Kind != "input-path" && m.Path != nil) {
			return errors.New("IPC: unexpected signaling payload")
		}
		if e = to.Send(m); e != nil {
			return e
		}
		if terminal {
			return nil
		}
	}
}
func bridge(parent context.Context, ips videoEndpoints, in io.Reader, out io.Writer) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	if !validControlMode(ips.ControlMode) {
		return errControlMode
	}
	host := newWire(ctx, in, out)
	path, sid, e := pipeIdentity()
	if e != nil {
		return e
	}
	if e = host.Send(signal{Kind: "bridge-ready"}); e != nil {
		return e
	}
	wait, end := context.WithTimeout(ctx, viewerWait)
	defer end()
	type dial struct {
		c net.Conn
		e error
	}
	ready := make(chan dial)
	go func() {
		c, e := dialViewer(wait, path, sid)
		select {
		case ready <- dial{c, e}:
		case <-wait.Done():
			if c != nil {
				c.Close()
			}
		}
	}()
	var c net.Conn
	select {
	case <-wait.Done():
		return fmt.Errorf("waiting for interactive viewer: %w", wait.Err())
	case <-host.in:
		return errors.New("host left before viewer opened")
	case d := <-ready:
		if d.e != nil {
			return d.e
		}
		c = d.c
	}
	end()
	defer c.Close()
	viewer := newWire(ctx, c, c)
	if e = viewer.Send(signal{Kind: "endpoints", Endpoints: &ips}); e != nil {
		return e
	}
	if e = host.Send(signal{Kind: "viewer-ready"}); e != nil {
		return e
	}
	done := make(chan error, 2)
	go func() { done <- relay(ctx, host, viewer, false, ips) }()
	go func() { done <- relay(ctx, viewer, host, true, ips) }()
	select {
	case e = <-done:
		return e
	case <-ctx.Done():
		return ctx.Err()
	}
}
func interactiveView(parent context.Context, bitrate uint32) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	path, sid, e := pipeIdentity()
	if e != nil {
		return e
	}
	ln, e := listenViewer(path, sid)
	if e != nil {
		return fmt.Errorf("open local viewer (another viewer already open?): %w", e)
	}
	defer ln.Close()
	wait, end := context.WithTimeout(ctx, viewerWait)
	defer end()
	abort := context.AfterFunc(wait, func() { ln.Close() })
	defer abort()
	fmt.Fprintln(os.Stderr, "Waiting for the SSH signaling helper (two minutes).")
	c, e := ln.Accept()
	if e != nil {
		return fmt.Errorf("wait for signaling helper: %w", e)
	}
	defer c.Close()
	if err := checkPipeClient(c, sid); err != nil {
		return err
	}
	ln.Close()
	w := newWire(ctx, c, c)
	m, e := expect(wait, w, "endpoints")
	if e != nil {
		return e
	}
	abort()
	end()
	if m.Endpoints == nil {
		return errors.New("IPC: no addresses")
	}
	if !validControlMode(m.Endpoints.ControlMode) {
		return errControlMode
	}
	a, b := m.Endpoints.Local, m.Endpoints.Peer
	if _, e = parseLAN(a.String()); e != nil {
		return e
	}
	if _, e = parseLAN(b.String()); e != nil || a == b {
		return errors.New("IPC: invalid peer address")
	}
	ep, e := adapter(ctx, a)
	if e != nil {
		return e
	}
	return runVideo(ctx, w, ep, b, videoOptions{bitrate: bitrate, captureKeyboard: true, viewer: true, ControlMode: m.Endpoints.ControlMode, visible: true, redact: true, log: printVideo})
}
