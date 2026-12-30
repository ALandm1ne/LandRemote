package rendezvous

import (
	"bytes"
	"encoding/base64"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

// Four data frames plus a frame being written stay under 256 KiB even
// after base64url encoding. Control messages have separate headroom.
const (
	assistWriteFrames = 4
	assistReadBytes   = 256 << 10
	assistChunkSize   = 32768
)

// An assistStream belongs to exactly one reservation. The client's mutex
// protects its state, deadlines and queues, but is never held for socket I/O.
type assistStream struct {
	client *assistClient
	id     [16]byte
	key    string

	writeMu sync.Mutex // keep multi-frame Writes contiguous
	input   bytes.Buffer
	readBy  time.Time
	writeBy time.Time

	accepted bool
	command  string
	consumed bool
	released bool
	closing  bool
}

func newAssistStream(c *assistClient, key string) *assistStream {
	// parseAssist has already checked the canonical 16-byte encoding.
	raw, _ := base64.RawURLEncoding.DecodeString(key)
	return &assistStream{client: c, key: key, id: [16]byte(raw)}
}

func (s *assistStream) LocalAddr() net.Addr  { return s.client.ws.conn.LocalAddr() }
func (s *assistStream) RemoteAddr() net.Addr { return s.client.ws.conn.RemoteAddr() }

func (s *assistStream) checkLocked(deadline time.Time) error {
	if s.released || s.closing || s.command == "release" {
		return net.ErrClosed
	}
	if !deadline.IsZero() && !time.Now().Before(deadline) {
		return os.ErrDeadlineExceeded
	}
	return s.client.err
}

// Capture the notification under the same lock as the deadline and queue.
// Always recheck on wake, since the deadline may have moved or been cleared.
func (s *assistStream) waitLocked(deadline time.Time) {
	c := s.client
	changed := c.changed
	c.mu.Unlock()
	if deadline.IsZero() {
		<-changed
	} else {
		select {
		case <-changed:
		case <-time.After(time.Until(deadline)):
		}
	}
	c.mu.Lock()
}

func (s *assistStream) Read(p []byte) (int, error) {
	c := s.client
	c.mu.Lock()
	defer c.mu.Unlock()
	for {
		// A reset or truncated outer record does not invalidate earlier,
		// fully received WS messages. Local release and deadlines still win.
		err := s.checkLocked(s.readBy)
		_, networkErr := err.(*net.OpError)
		if s.input.Len() > 0 && (err == nil || err == io.EOF || err == io.ErrUnexpectedEOF || networkErr) {
			return s.input.Read(p)
		}
		if err != nil || len(p) == 0 {
			return 0, err
		}
		s.waitLocked(s.readBy)
	}
}

func (s *assistStream) Write(p []byte) (int, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	c := s.client
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for {
		if err := s.checkLocked(s.writeBy); err != nil {
			return n, err
		}
		if n == len(p) {
			return n, nil
		}
		if len(c.out) >= assistWriteFrames {
			s.waitLocked(s.writeBy)
			continue
		}
		end := n + min(len(p)-n, assistChunkSize)
		c.enqueueLocked(assistMessage{Type: "data", Attempt: s.key, Data: base64.RawURLEncoding.EncodeToString(p[n:end])})
		n = end
	}
}

func (s *assistStream) SetDeadline(t time.Time) error      { return s.setDeadline(t, true, true) }
func (s *assistStream) SetReadDeadline(t time.Time) error  { return s.setDeadline(t, true, false) }
func (s *assistStream) SetWriteDeadline(t time.Time) error { return s.setDeadline(t, false, true) }

func (s *assistStream) setDeadline(t time.Time, read, write bool) error {
	c := s.client
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := s.checkLocked(time.Time{}); err != nil {
		return err
	}
	if read {
		s.readBy = t
	}
	if write {
		s.writeBy = t
	}
	c.notifyLocked()
	return nil
}

// Closing an unconsumed host stream releases only its reservation. The
// owner can still call Release to wait for the server's verdict.
func (s *assistStream) Close() error {
	c := s.client
	c.mu.Lock()
	if s.released || s.closing || c.err != nil {
		c.mu.Unlock()
		return nil
	}
	if c.host && s.command != "consume" {
		s.requestLocked("release")
		c.mu.Unlock()
		return nil
	}
	if s.consumed {
		// Let the writer finish queued frames (notably FrameBye) before
		// closing. A stalled WebSocket must not hold up teardown.
		s.closing = true
		c.enqueueLocked(assistMessage{Type: "close"})
		c.mu.Unlock()
		select {
		case <-c.done:
			return nil
		case <-time.After(250 * time.Millisecond):
		}
	} else {
		c.mu.Unlock()
	}
	c.shutdown(net.ErrClosed)
	return nil
}
