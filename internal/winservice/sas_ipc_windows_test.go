//go:build windows

package winservice

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestSASIPCProductionSecurity(t *testing.T) {
	if sasPipeSDDL != "D:P(A;;GA;;;SY)" {
		t.Fatalf("production pipe ACL = %q", sasPipeSDDL)
	}
	if sasPipeMode != windows.PIPE_TYPE_MESSAGE|windows.PIPE_READMODE_MESSAGE|windows.PIPE_WAIT|0x00000008 {
		t.Fatalf("production pipe mode = %#x", sasPipeMode)
	}
}

func testSASPipe(t *testing.T, ctx context.Context, send func() error, now func() time.Time) *SASIPCServer {
	t.Helper()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	pipe, err := startSASIPCServer(ctx, send, "D:P(A;;GA;;;"+user.User.Sid.String()+")", now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := pipe.Close(); err != nil {
			t.Error(err)
		}
	})
	return pipe
}

func TestSASIPCRoundTripAndRateLimit(t *testing.T) {
	var calls atomic.Int32
	var now atomic.Int64
	now.Store(time.Unix(100, 0).UnixNano())
	pipe := testSASPipe(t, context.Background(), func() error {
		if calls.Add(1) == 2 {
			return errors.New("backend detail kept in service")
		}
		return nil
	}, func() time.Time { return time.Unix(0, now.Load()) })
	if err := RequestSAS(context.Background(), pipe.Name()); err != nil || calls.Load() != 1 {
		t.Fatalf("round trip = %v, calls = %d", err, calls.Load())
	}
	now.Add(int64(sasPipeCooldown - time.Millisecond))
	if err := RequestSAS(context.Background(), pipe.Name()); err == nil || !strings.Contains(err.Error(), "rate limited") || calls.Load() != 1 {
		t.Fatalf("cooldown round trip = %v, calls = %d", err, calls.Load())
	}
	now.Add(int64(time.Millisecond))
	if err := RequestSAS(context.Background(), pipe.Name()); err == nil || !strings.Contains(err.Error(), "SAS failed") ||
		strings.Contains(err.Error(), "backend detail") || calls.Load() != 2 {
		t.Fatalf("failure round trip = %v, calls = %d", err, calls.Load())
	}
}

func TestSASIPCRejectsMalformedRequest(t *testing.T) {
	var calls atomic.Int32
	pipe := testSASPipe(t, context.Background(), func() error { calls.Add(1); return nil }, time.Now)
	for _, request := range [][]byte{[]byte("SAS"), []byte("SAS1extra"), []byte("SAS2"), bytes.Repeat([]byte("x"), sasPipeBuffer+1)} {
		func() {
			ctx, cancel := context.WithTimeout(context.Background(), sasPipeTimeout)
			defer cancel()
			h := testOpenSASPipe(t, ctx, pipe)
			defer windows.CloseHandle(h)
			if err := writeSASPipe(ctx, h, request); err != nil {
				t.Fatal(err)
			}
			var buf [sasPipeBuffer]byte
			n, err := readSASPipe(ctx, h, buf[:])
			if err != nil || string(buf[:n]) != "ERR:invalid request" || calls.Load() != 0 {
				t.Fatalf("malformed %d-byte request reply = %q, %v, calls %d", len(request), buf[:n], err, calls.Load())
			}
		}()
	}
	if err := RequestSAS(context.Background(), pipe.Name()); err != nil || calls.Load() != 1 {
		t.Fatalf("valid request after invalid requests = %v, calls %d", err, calls.Load())
	}
}

func testOpenSASPipe(t *testing.T, ctx context.Context, server *SASIPCServer) windows.Handle {
	t.Helper()
	path, err := windows.UTF16PtrFromString(server.Name())
	if err != nil {
		t.Fatal(err)
	}
	h, err := openSASPipe(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	mode := uint32(windows.PIPE_READMODE_MESSAGE)
	if err := windows.SetNamedPipeHandleState(h, &mode, nil, nil); err != nil {
		windows.CloseHandle(h)
		t.Fatal(err)
	}
	return h
}

func TestSASIPCCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pipe := testSASPipe(t, ctx, func() error { t.Error("idle client sent SAS"); return nil }, time.Now)
	h := testOpenSASPipe(t, ctx, pipe)
	defer windows.CloseHandle(h)
	waiting, stopWaiting := context.WithTimeout(ctx, 50*time.Millisecond)
	defer stopWaiting()
	if err := RequestSAS(waiting, pipe.Name()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("busy pipe cancellation = %v", err)
	}
	cancel()
	select {
	case <-pipe.done:
	case <-time.After(time.Second):
		t.Fatal("cancellation left server waiting on idle client")
	}
	if err := RequestSAS(ctx, pipe.Name()); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-cancelled request = %v", err)
	}
	if err := RequestSAS(ctx, "remote pipe"); err == nil {
		t.Fatal("invalid pipe name accepted")
	}
}

func TestSASIPCClientReadDeadline(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	pipe := testSASPipe(t, context.Background(), func() error {
		close(started)
		<-release
		return nil
	}, time.Now)
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := RequestSAS(ctx, pipe.Name()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("pending reply returned %v", err)
	}
	select {
	case <-started:
	default:
		t.Fatal("the handler never received the request")
	}
}

func TestSASIPCCloseWhileListening(t *testing.T) {
	pipe := testSASPipe(t, context.Background(), func() error { t.Error("no client sent SAS"); return nil }, time.Now)
	done := make(chan error, 1)
	go func() { done <- pipe.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close left server waiting for a connection")
	}
}
