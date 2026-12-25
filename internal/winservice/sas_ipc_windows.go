//go:build windows

package winservice

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

const (
	sasPipePrefix   = "\\\\.\\pipe\\LandRemote-SAS-"
	sasPipeSDDL     = localSystemOnlySDDL
	sasPipeMode     = windows.PIPE_TYPE_MESSAGE | windows.PIPE_READMODE_MESSAGE | windows.PIPE_WAIT | windows.PIPE_REJECT_REMOTE_CLIENTS
	sasPipeBuffer   = 256
	sasPipeTimeout  = 3 * time.Second
	sasPipeCooldown = 2 * time.Second
	sasRequest      = "SAS1"
)

// SASIPCServer owns one local message pipe for the lifetime of the service.
type SASIPCServer struct {
	name   string
	cancel context.CancelFunc
	done   chan struct{}
	err    error // read after done closes
}

func StartSASIPCServer(ctx context.Context, handler func() error) (*SASIPCServer, error) {
	return startSASIPCServer(ctx, handler, sasPipeSDDL, time.Now)
}

func startSASIPCServer(ctx context.Context, handler func() error, sddl string, now func() time.Time) (*SASIPCServer, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if handler == nil {
		return nil, errors.New("missing SAS pipe handler")
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	name := sasPipePrefix + hex.EncodeToString(nonce[:])
	path, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	sa, err := securityAttributesFromSDDL(sddl)
	if err != nil {
		return nil, fmt.Errorf("SAS pipe security descriptor: %w", err)
	}
	pipe, err := windows.CreateNamedPipe(path,
		windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_OVERLAPPED|windows.FILE_FLAG_FIRST_PIPE_INSTANCE,
		sasPipeMode, 1, sasPipeBuffer, sasPipeBuffer, 0, sa)
	if err != nil {
		return nil, fmt.Errorf("create SAS pipe: %w", err)
	}

	ctx, cancel := context.WithCancel(ctx)
	s := &SASIPCServer{name: name, cancel: cancel, done: make(chan struct{})}
	go func() {
		s.err = errors.Join(serveSASPipe(ctx, pipe, handler, now), windows.CloseHandle(pipe))
		close(s.done)
	}()
	return s, nil
}

func (s *SASIPCServer) Name() string { return s.name }

func (s *SASIPCServer) Close() error {
	s.cancel()
	<-s.done
	return s.err
}

func serveSASPipe(ctx context.Context, pipe windows.Handle, handler func() error, now func() time.Time) error {
	var last time.Time
	attempted := false
	for ctx.Err() == nil {
		_, err := sasPipeIO(ctx, pipe, func(ov *windows.Overlapped, _ *uint32) error {
			return windows.ConnectNamedPipe(pipe, ov)
		})
		if ctx.Err() != nil {
			break
		}
		switch err {
		case nil, windows.ERROR_PIPE_CONNECTED:
			conn, cancel := context.WithTimeout(ctx, sasPipeTimeout)
			handleSASPipe(conn, pipe, func() string {
				t := now()
				if attempted && t.Before(last.Add(sasPipeCooldown)) {
					return "ERR:rate limited"
				}
				last, attempted = t, true
				if err := handler(); err != nil {
					return "ERR:SAS failed"
				}
				return "OK"
			})
			cancel()
		case windows.ERROR_NO_DATA:
			// Client closed before ConnectNamedPipe observed the connection.
		default:
			return fmt.Errorf("accept SAS pipe: %w", err)
		}
		if err := windows.DisconnectNamedPipe(pipe); err != nil && err != windows.ERROR_PIPE_NOT_CONNECTED {
			return fmt.Errorf("disconnect SAS pipe: %w", err)
		}
	}
	return nil
}

func handleSASPipe(ctx context.Context, pipe windows.Handle, send func() string) {
	buf := make([]byte, sasPipeBuffer)
	n, err := readSASPipe(ctx, pipe, buf)
	if err != nil && err != windows.ERROR_MORE_DATA {
		return
	}
	reply := "ERR:invalid request"
	if err == nil && string(buf[:n]) == sasRequest && ctx.Err() == nil {
		reply = send()
	}
	if writeSASPipe(ctx, pipe, []byte(reply)) == nil {
		// DisconnectNamedPipe discards unread output. The client closes after
		// reading the response, and this wait shares the connection deadline.
		for {
			if _, err := readSASPipe(ctx, pipe, buf); err != nil && err != windows.ERROR_MORE_DATA {
				break
			}
		}
	}
}

func RequestSAS(ctx context.Context, pipeName string) error {
	suffix, ok := strings.CutPrefix(pipeName, sasPipePrefix)
	if !ok || len(suffix) != 32 {
		return errors.New("invalid local SAS pipe name")
	}
	if _, err := hex.DecodeString(suffix); err != nil {
		return errors.New("invalid local SAS pipe name")
	}
	path, err := windows.UTF16PtrFromString(pipeName)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, sasPipeTimeout)
	defer cancel()
	pipe, err := openSASPipe(ctx, path)
	if err != nil {
		return fmt.Errorf("open SAS pipe: %w", err)
	}
	defer windows.CloseHandle(pipe)
	mode := uint32(windows.PIPE_READMODE_MESSAGE)
	if err := windows.SetNamedPipeHandleState(pipe, &mode, nil, nil); err != nil {
		return fmt.Errorf("set SAS pipe message mode: %w", err)
	}
	if err := writeSASPipe(ctx, pipe, []byte(sasRequest)); err != nil {
		return fmt.Errorf("write SAS request: %w", err)
	}
	buf := make([]byte, sasPipeBuffer)
	n, err := readSASPipe(ctx, pipe, buf)
	if err != nil {
		return fmt.Errorf("read SAS response: %w", err)
	}
	reply := string(buf[:n])
	if reply == "OK" {
		return nil
	}
	if reason, ok := strings.CutPrefix(reply, "ERR:"); ok && reason != "" {
		return fmt.Errorf("SAS service rejected request: %q", reason)
	}
	return errors.New("invalid SAS response")
}

func openSASPipe(ctx context.Context, path *uint16) (windows.Handle, error) {
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		pipe, err := windows.CreateFile(path, windows.GENERIC_READ|windows.GENERIC_WRITE,
			0, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OVERLAPPED|
				windows.SECURITY_SQOS_PRESENT|windows.SECURITY_ANONYMOUS, 0)
		if err != windows.ERROR_PIPE_BUSY {
			return pipe, err
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-ticker.C:
		}
	}
}

func readSASPipe(ctx context.Context, pipe windows.Handle, b []byte) (uint32, error) {
	return sasPipeIO(ctx, pipe, func(ov *windows.Overlapped, n *uint32) error {
		return windows.ReadFile(pipe, b, n, ov)
	})
}

func writeSASPipe(ctx context.Context, pipe windows.Handle, b []byte) error {
	n, err := sasPipeIO(ctx, pipe, func(ov *windows.Overlapped, n *uint32) error {
		return windows.WriteFile(pipe, b, n, ov)
	})
	if err == nil && int(n) != len(b) {
		return io.ErrShortWrite
	}
	return err
}

func sasPipeIO(ctx context.Context, pipe windows.Handle, start func(*windows.Overlapped, *uint32) error) (uint32, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(event)
	ov := &windows.Overlapped{HEvent: event}
	var n uint32
	if err := start(ov, &n); err != windows.ERROR_IO_PENDING {
		return n, err
	}
	cancelled := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = windows.CancelIoEx(pipe, ov)
		close(cancelled)
	})
	err = windows.GetOverlappedResult(pipe, ov, &n, true)
	if !stop() {
		<-cancelled
	}
	runtime.KeepAlive(start) // retains the I/O buffer through completion
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	return n, err
}
