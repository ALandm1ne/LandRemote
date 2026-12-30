package rendezvous

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"testing/synctest"
	"time"
)

// Deliberately start without a writer so the send queue can be filled
// deterministically, independently of TCP socket buffer sizes.
func isolatedAssistClient(t *testing.T) *assistClient {
	left, right := net.Pipe()
	c := &assistClient{
		host: true, ws: newWSConn(left, nil, true, defaultMaxWSMessage),
		route: base64.RawURLEncoding.EncodeToString(make([]byte, 32)), ttl: 60,
		changed: make(chan struct{}), done: make(chan struct{}),
	}
	c.current = newAssistStream(c, base64.RawURLEncoding.EncodeToString(make([]byte, 16)))
	t.Cleanup(func() {
		c.shutdown(net.ErrClosed)
		right.Close()
	})
	return c
}

func TestAssistStreamDeadlineChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := isolatedAssistClient(t)
		s := c.current
		if err := s.SetDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		read, write := make(chan error, 1), make(chan error, 1)
		go func() {
			_, err := s.Read(make([]byte, 1))
			read <- err
		}()
		go func() {
			n, err := s.Write(make([]byte, assistChunkSize*assistWriteFrames+1))
			if n != assistChunkSize*assistWriteFrames {
				t.Errorf("incorrect partial write: %d bytes", n)
			}
			write <- err
		}()
		synctest.Wait()
		if len(c.out) != assistWriteFrames {
			t.Fatal("write did not fill the queue")
		}
		if err := s.SetDeadline(time.Time{}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if len(read)+len(write) != 0 {
			t.Fatal("cleared deadline interrupted I/O")
		}
		if err := s.SetReadDeadline(time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := <-read; !errors.Is(err, os.ErrDeadlineExceeded) || len(write) != 0 {
			t.Fatalf("read deadline: %v, writer signaled: %v", err, len(write) != 0)
		}
		if err := s.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if err := <-write; !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("write deadline: %v", err)
		}
		if err := s.SetDeadline(time.Time{}); err != nil {
			t.Fatal(err)
		}
		if err := c.dispatch(assistMessage{Type: "data", Attempt: s.key, Data: "YQ"}); err != nil {
			t.Fatal(err)
		}
		var b [1]byte
		if n, err := s.Read(b[:]); n != 1 || err != nil || b[0] != 'a' {
			t.Fatalf("read after timeout: %q %v", b, err)
		}
	})
}

func TestAssistStreamReleaseAndReuse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := isolatedAssistClient(t)
		s := c.current
		read := make(chan error, 1)
		go func() {
			_, err := s.Read(make([]byte, 1))
			read <- err
		}()
		synctest.Wait()
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if err := <-read; !errors.Is(err, net.ErrClosed) {
			t.Fatal(err)
		}
		ack := make(chan error, 1)
		go func() { ack <- (&AssistAttempt{s}).Release(context.Background()) }()
		synctest.Wait()
		if len(ack) != 0 || len(c.out) != 1 || c.out[0].Type != "release" {
			t.Fatal("expected one pending release")
		}
		if err := c.dispatch(assistMessage{Type: "released", Attempt: s.key}); err != nil {
			t.Fatal(err)
		}
		next := [16]byte{3}
		if err := c.dispatch(assistMessage{Type: "reserved", Attempt: base64.RawURLEncoding.EncodeToString(next[:])}); err != nil {
			t.Fatal(err)
		}
		if err := <-ack; err != nil {
			t.Fatal(err)
		}
		if _, err := s.Write([]byte("late")); !errors.Is(err, net.ErrClosed) {
			t.Fatal("stale stream accepted a write")
		}
		s.Close()
		a, err := (&AssistHostClient{c}).AcceptAttempt(t.Context())
		if err != nil || a.Attempt() != next || len(c.out) != 0 {
			t.Fatalf("stale close affected next reservation: %v", err)
		}
	})
}

func TestAssistStreamReceiveOverflow(t *testing.T) {
	c := isolatedAssistClient(t)
	m := assistMessage{Type: "data", Attempt: c.current.key, Data: base64.RawURLEncoding.EncodeToString(make([]byte, assistChunkSize))}
	for range assistReadBytes/assistChunkSize + 1 {
		if err := c.dispatch(m); err != nil {
			t.Fatal(err)
		}
	}
	if c.current.input.Len() != assistReadBytes || len(c.out) != 1 || c.out[0].Type != "release" {
		t.Fatal("overflow must decline only the unconsumed reservation")
	}
}

func TestAssistStreamDrainsCompleteMessagesOnReadError(t *testing.T) {
	for _, failure := range []error{io.ErrUnexpectedEOF, &net.OpError{Op: "read", Err: errors.New("connection reset")}} {
		c := isolatedAssistClient(t)
		s := c.current
		if err := c.dispatch(assistMessage{Type: "data", Attempt: s.key, Data: "YQ"}); err != nil {
			t.Fatal(err)
		}
		c.shutdown(failure)
		got, err := io.ReadAll(s)
		if string(got) != "a" || !errors.Is(err, failure) {
			t.Fatalf("read = %q, %v", got, err)
		}
	}
}
