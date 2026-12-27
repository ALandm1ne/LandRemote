package winupdate

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

const pipePrefix = `\\.\pipe\LandRemote-update-v1-`

func listenUpdate(opID, sid string) (net.Listener, ticket, error) {
	t := ticket{Pipe: pipePrefix + randomHex(16), ServerPID: windows.GetCurrentProcessId(), OpID: opID, AuthToken: randomHex(32)}
	ln, err := winio.ListenPipe(t.Pipe, &winio.PipeConfig{
		SecurityDescriptor: "D:P(D;;GA;;;NU)(A;;GA;;;SY)(A;;GA;;;BA)(A;;GA;;;" + sid + ")",
		InputBufferSize:    64 << 10, OutputBufferSize: 64 << 10,
	})
	return ln, t, err
}

func pipePeer(c net.Conn, server bool, want uint32) error {
	fd, ok := c.(interface{ Fd() uintptr })
	if !ok || want == 0 {
		return errors.New("missing update pipe identity")
	}
	query := windows.GetNamedPipeClientProcessId
	if server {
		query = windows.GetNamedPipeServerProcessId
	}
	var pid, session, local uint32
	if err := query(windows.Handle(fd.Fd()), &pid); err != nil {
		return err
	}
	if pid != want || windows.ProcessIdToSessionId(pid, &session) != nil ||
		windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &local) != nil || session != local || session == 0 {
		return errors.New("unexpected update peer process or session")
	}
	return nil
}

// The server knows the exact child created by CreateProcess or ShellExecuteEx.
// Keep the process handle alive until it exits. A same-SID pipe client still
// needs both that PID and the ticket delivered outside the command line.
func acceptChild(parent context.Context, ln net.Listener, t ticket, pid uint32, exited <-chan struct{}, bootstrap ...bool) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
		case <-exited:
		case <-done:
			return
		}
		ln.Close()
	}()
	c, err := ln.Accept()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("update child exited before handshake: %w", err)
	}
	if err = pipePeer(c, false, pid); err == nil {
		deadline, _ := ctx.Deadline()
		c.SetDeadline(deadline)
		if len(bootstrap) == 1 && bootstrap[0] {
			if err = send(c, message{Kind: "bootstrap_b2", OpID: t.OpID, AuthToken: t.AuthToken}); err != nil {
				c.Close()
				return nil, err
			}
		}
		var hello message
		hello, err = receive(c)
		if err == nil {
			err = t.authenticate(hello)
		}
	}
	if err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// A protected B2 image cannot use a ticket in the installation directory.
// Exchange it over the pipe after checking both OS endpoints. The parent
// retains the ShellExecuteEx process handle throughout this handshake.
func dialB2Watcher(pipe string) (net.Conn, string, error) {
	if !strings.HasPrefix(pipe, pipePrefix) || !validHex(strings.TrimPrefix(pipe, pipePrefix), 16) {
		return nil, "", errors.New("invalid B2 pipe name")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	c, err := winio.DialPipeAccess(ctx, pipe, windows.FILE_GENERIC_READ|windows.FILE_WRITE_DATA)
	if err != nil {
		return nil, "", err
	}
	fd, ok := c.(interface{ Fd() uintptr })
	var pid uint32
	if !ok || windows.GetNamedPipeServerProcessId(windows.Handle(fd.Fd()), &pid) != nil ||
		pipePeer(c, true, pid) != nil || verifyWatcher(pid) != nil {
		c.Close()
		return nil, "", errors.New("invalid B2 watcher")
	}
	deadline, _ := ctx.Deadline()
	c.SetDeadline(deadline)
	m, err := receive(c)
	if err != nil || m.Kind != "bootstrap_b2" || !validHex(m.OpID, 16) || !validHex(m.AuthToken, 32) {
		c.Close()
		return nil, "", errors.New("invalid B2 bootstrap")
	}
	if err = send(c, message{Kind: "hello", OpID: m.OpID, AuthToken: m.AuthToken}); err != nil {
		c.Close()
		return nil, "", err
	}
	return c, m.OpID, nil
}

func dialParent(t ticket, elevated bool) (net.Conn, error) {
	if !strings.HasPrefix(t.Pipe, pipePrefix) || !validHex(strings.TrimPrefix(t.Pipe, pipePrefix), 16) ||
		!validHex(t.OpID, 16) || !validHex(t.AuthToken, 32) {
		return nil, errors.New("invalid update ticket")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	// Anonymous SQOS prevents the medium server from impersonating the
	// elevated client. FILE_WRITE_DATA omits FILE_CREATE_PIPE_INSTANCE.
	c, err := winio.DialPipeAccess(ctx, t.Pipe, windows.FILE_GENERIC_READ|windows.FILE_WRITE_DATA)
	if err != nil {
		return nil, err
	}
	if err = pipePeer(c, true, t.ServerPID); err == nil {
		if elevated {
			err = verifyWatcher(t.ServerPID)
		} else if t.ServerPID != uint32(os.Getppid()) {
			err = errors.New("unexpected desktop bridge parent")
		}
	}
	if err == nil {
		c.SetDeadline(time.Now().Add(15 * time.Second))
		err = send(c, message{Kind: "hello", OpID: t.OpID, AuthToken: t.AuthToken})
	}
	if err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// The elevated helper accepts an instruction only from the unelevated copy
// of its own image, even when UAC was authorized with another account.
func verifyWatcher(pid uint32) error {
	proc, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(proc)
	var token windows.Token
	if err = windows.OpenProcessToken(proc, windows.TOKEN_QUERY, &token); err != nil {
		return err
	}
	defer token.Close()
	var name [32768]uint16
	n := uint32(len(name))
	if err = windows.QueryFullProcessImageName(proc, 0, &name[0], &n); err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if !mediumToken(token) {
		return errors.New("unexpected user-watch token")
	}
	// The same image may have short and long DOS path spellings.
	own, err := os.Stat(self)
	if err != nil {
		return err
	}
	watcher, err := os.Stat(windows.UTF16ToString(name[:n]))
	if err != nil {
		return err
	}
	if !os.SameFile(own, watcher) {
		return errors.New("untrusted user-watch process")
	}
	return nil
}
