// Package winupdate hands a verified Windows update to a detached pair of
// supervisors. Only the desktop bridge decides when it is safe to drain.
package winupdate

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// TransactionRequest is a snapshot of the verified release and the initiating
// desktop. Paths must be absolute. WatchPIDs should include Qt and its bridge.
type TransactionRequest struct {
	InstallerPath    string
	ExpectedSHA256   string
	TargetVersion    string
	InstallDir       string
	StateDir         string
	CustomStateDir   bool
	HelperSourcePath string
	QtExeName        string // empty selects landremote-qt.exe
	WatchPIDs        []uint32
}

// ErrElevationCancelled indicates that Windows authorization was declined.
var ErrElevationCancelled = errors.New("update elevation cancelled")

// ErrUnsupported is returned on non-Windows platforms.
var ErrUnsupported = errors.New("Windows update helper unavailable on this platform")

// TransactionHandle owns the bridge end of a single transaction. Call
// WaitElevationReady before draining, then Commit or Abort. A failed operation
// closes the pipe and abandons the transaction. Abort is safe to defer.
type TransactionHandle struct {
	mu      sync.Mutex
	conn    net.Conn
	waiting bool
	ready   bool
}

type ticket struct {
	Pipe      string
	ServerPID uint32
	OpID      string
	AuthToken string
}

type message struct {
	Kind           string
	OpID           string              `json:",omitempty"`
	AuthToken      string              `json:",omitempty"`
	Request        *TransactionRequest `json:",omitempty"`
	WatchPIDs      []uint32            `json:",omitempty"`
	StateDir       string              `json:",omitempty"`
	TimeoutMS      int64               `json:",omitempty"`
	Success        bool                `json:",omitempty"`
	RebootRequired bool                `json:",omitempty"`
	ExitCode       *uint32             `json:",omitempty"`
	Detail         string              `json:",omitempty"`
}

func randomHex(n int) string {
	buf := make([]byte, n)
	rand.Read(buf)
	return hex.EncodeToString(buf)
}

func (t ticket) authenticate(m message) error {
	if m.Kind != "hello" || len(t.OpID) != 32 || len(t.AuthToken) != 64 ||
		m.OpID != t.OpID || subtle.ConstantTimeCompare([]byte(m.AuthToken), []byte(t.AuthToken)) != 1 {
		return errors.New("update peer authentication failed")
	}
	return nil
}

// Bound the frame before allocating or decoding any data from a peer.
const maxFrame = 128 << 10

func send(w io.Writer, m message) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if len(b) > maxFrame {
		return errors.New("oversized update frame")
	}
	frame := binary.LittleEndian.AppendUint32(nil, uint32(len(b)))
	frame = append(frame, b...)
	if n, err := w.Write(frame); err != nil {
		return err
	} else if n != len(frame) {
		return io.ErrShortWrite
	}
	return nil
}

func receive(r io.Reader) (message, error) {
	var m message
	var size uint32
	if err := binary.Read(r, binary.LittleEndian, &size); err != nil {
		return m, err
	}
	if size == 0 || size > maxFrame {
		return m, errors.New("invalid update frame size")
	}
	b := make([]byte, size)
	if _, err := io.ReadFull(r, b); err != nil {
		return m, err
	}
	err := json.Unmarshal(b, &m)
	return m, err
}

func failure(err error) message {
	if errors.Is(err, ErrElevationCancelled) {
		return message{Kind: "cancelled"}
	}
	return message{Kind: "error", Detail: err.Error()}
}

func (m message) expect(kind string) error {
	switch m.Kind {
	case kind:
		return nil
	case "cancelled":
		return ErrElevationCancelled
	case "error":
		return errors.New(m.Detail)
	default:
		return fmt.Errorf("expected %s, received %q", kind, m.Kind)
	}
}

// WaitElevationReady succeeds only after UAC, protected staging, verification
// and the exclusive maintenance lock. No sessions should be drained before it.
func (h *TransactionHandle) WaitElevationReady(ctx context.Context) error {
	h.mu.Lock()
	c := h.conn
	if c == nil || h.waiting {
		h.mu.Unlock()
		return errors.New("update transaction closed or already waiting")
	}
	if h.ready {
		h.mu.Unlock()
		return nil
	}
	h.waiting = true
	h.mu.Unlock()

	// Allow Abort to close c while the UAC prompt is pending.
	err := exchange(ctx, c, message{}, "elevation_ready", 5*time.Minute)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.waiting = false
	if h.conn == nil {
		return context.Canceled
	}
	if err != nil {
		c.Close()
		h.conn = nil
		return err
	}
	h.ready = true
	return nil
}

// Commit waits for the exclusive zero-session lease and process-handle
// capture. On success the bridge must now tell Qt to exit and exit itself.
// It does not wait for Setup, which depends on those exits.
func (h *TransactionHandle) Commit(ctx context.Context, extraWatchPIDs []uint32) error {
	h.mu.Lock()
	if !h.ready || h.conn == nil {
		h.mu.Unlock()
		return errors.New("update is not ready for commit")
	}
	c := h.conn
	h.conn = nil
	h.mu.Unlock()
	defer c.Close()
	return exchange(ctx, c, message{Kind: "commit", WatchPIDs: extraWatchPIDs}, "handoff_committed", 15*time.Second)
}

// Abort abandons the update. After readiness, it waits for confirmation that
// the elevated helper has released maintenance and removed the staged file.
func (h *TransactionHandle) Abort(ctx context.Context) error {
	h.mu.Lock()
	c, ready := h.conn, h.ready
	h.conn = nil
	h.mu.Unlock()
	if c == nil {
		return nil
	}
	if !ready {
		return c.Close()
	}
	defer c.Close()
	return exchange(ctx, c, message{Kind: "abort"}, "aborted", 15*time.Second)
}

func exchange(ctx context.Context, c net.Conn, out message, expected string, timeout time.Duration) (err error) {
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer func() {
		if !stop() && (err != nil || out.Kind == "") {
			err = ctx.Err()
		}
	}()
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = c.SetDeadline(time.Now().Add(timeout)); err != nil {
		return err
	}
	if out.Kind != "" {
		if err = send(c, out); err != nil {
			return err
		}
	}
	reply, err := receive(c)
	if err != nil {
		return err
	}
	return reply.expect(expected)
}
