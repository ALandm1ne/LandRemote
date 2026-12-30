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
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"sync"
	"time"

	"landremote/internal/managedstate"
)

const ProtocolVersionV2 uint32 = 2

// InstallResult is returned even on errors. A nil ExitCode means no Setup
// exit was observed. Detail is transient and never part of the disk schema.
type InstallResult struct {
	ExitCode                                                      *uint32
	RebootRequired, ServiceRequired, ServiceRestored, WorkerReady bool
	Outcome, Detail                                               string
}

// ResultRecord is deliberately separate from both the transaction request
// and the wire reply. Only these fields may be persisted by user-watch.
type ResultRecord struct {
	SchemaVersion   int       `json:"schema_version"`
	TransactionID   string    `json:"transaction_id"`
	ReleaseID       string    `json:"release_id"`
	TargetVersion   string    `json:"target_version"`
	Phase           string    `json:"phase"`
	Outcome         string    `json:"outcome"`
	SetupExitCode   *uint32   `json:"setup_exit_code"`
	RebootRequired  bool      `json:"reboot_required"`
	ServiceRequired bool      `json:"service_required"`
	ServiceRestored bool      `json:"service_restored"`
	WorkerReady     bool      `json:"worker_ready"`
	CompletedAt     time.Time `json:"completed_at"`
}

var resultDirectory func() (string, error)
var readResultFiles func(string) ([]ResultRecord, error)

func ResultPath(transactionID string) (string, error) {
	if resultDirectory == nil {
		return "", ErrUnsupported
	}
	if !validHex(transactionID, 16) {
		return "", errors.New("invalid transaction ID")
	}
	dir, err := resultDirectory()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, transactionID+".bin"), nil
}

// ReadResults returns newest first. A damaged record is never interpreted
// as success or absence of pending work.
func ReadResults() ([]ResultRecord, error) {
	if resultDirectory == nil {
		return nil, nil
	}
	dir, err := resultDirectory()
	if err != nil {
		return nil, err
	}
	return readResultFiles(dir)
}

func validHex(s string, n int) bool {
	if len(s) != 2*n {
		return false
	}
	b, err := hex.DecodeString(s)
	return err == nil && hex.EncodeToString(b) == s
}

// TransactionRequest is a snapshot of the verified release and the initiating
// desktop. Paths must be absolute. WatchPIDs should include Qt and its bridge.
type TransactionRequest struct {
	Managed          *ManagedUpdateRequest `json:",omitempty"`
	B2Evidence       *B2Evidence           `json:",omitempty"`
	ProtocolVersion  uint32                `json:",omitempty"`
	TransactionID    string                `json:",omitempty"`
	ReleaseID        string                `json:",omitempty"`
	MaintenanceID    string                `json:",omitempty"`
	ResultPath       string                `json:",omitempty"`
	StateDirs        []string              `json:",omitempty"`
	LockIDs          []LockIdentity        `json:",omitempty"`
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

// ErrCommitUnknown means the commit may have reached its owner. Only
// reconciliation can resolve it. Never issue a compensating abort.
var ErrCommitUnknown = errors.New("update commit outcome unknown")

// ErrUnsupported is returned on non-Windows platforms.
var ErrUnsupported = errors.New("Windows update helper unavailable on this platform")

// TransactionHandle owns the bridge end of a single transaction. Call
// WaitElevationReady before draining, then Commit or Abort. Once commit is
// sent the watcher owns the decision, including when its reply is lost.
type TransactionHandle struct {
	version uint32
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

// Keep the outer "error" envelope for explicit commit rejections. Only this
// bounded discriminator can convey recovery across the two supervisor hops.
const failureRecovery uint8 = 1

type message struct {
	Kind            string
	FailureKind     uint8               `json:",omitempty"`
	ProtocolVersion uint32              `json:",omitempty"`
	ExitDeadline    int64               `json:",omitempty"`
	Outcome         string              `json:",omitempty"`
	RemoteOperation string              `json:",omitempty"`
	RemoteSubject   string              `json:",omitempty"`
	ServiceRequired bool                `json:",omitempty"`
	ServiceRestored bool                `json:",omitempty"`
	WorkerReady     bool                `json:",omitempty"`
	OpID            string              `json:",omitempty"`
	AuthToken       string              `json:",omitempty"`
	Request         *TransactionRequest `json:",omitempty"`
	WatchPIDs       []uint32            `json:",omitempty"`
	StateDir        string              `json:",omitempty"`
	TimeoutMS       int64               `json:",omitempty"`
	Success         bool                `json:",omitempty"`
	RebootRequired  bool                `json:",omitempty"`
	ExitCode        *uint32             `json:",omitempty"`
	Detail          string              `json:",omitempty"`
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
// A B2 start frame includes base64-encoded signed evidence. Bound both
// the outer frame and the individual decoded documents.
const maxFrame = 512 << 10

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
		if m.Kind == "commit" && n == len(frame) {
			return errors.Join(ErrCommitUnknown, err)
		}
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
	// A second spelling of a field must not switch a B2 start into a
	// legacy transaction or substitute its target after validation.
	if err := jsonv2.Unmarshal(b, &m, jsonv2.RejectUnknownMembers(true)); err != nil {
		return message{}, err
	}
	if m.Kind != "prepare" && (m.RemoteOperation != "" || m.RemoteSubject != "") {
		return message{}, errors.New("unexpected update subject")
	}
	if m.FailureKind != 0 && (m.FailureKind != failureRecovery || m.Kind != "error" || m.Detail != "") {
		return message{}, errors.New("invalid update failure kind")
	}
	return m, nil
}

func failure(err error) message {
	if errors.Is(err, ErrElevationCancelled) {
		return message{Kind: "cancelled"}
	}
	if errors.Is(err, managedstate.ErrRecovery) {
		return message{Kind: "error", FailureKind: failureRecovery}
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
		if m.FailureKind == failureRecovery {
			return managedstate.ErrRecovery
		}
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
	err := exchange(ctx, c, message{ProtocolVersion: h.version}, "elevation_ready", 5*time.Minute)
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
	return exchange(ctx, c, message{Kind: "commit", ProtocolVersion: h.version, WatchPIDs: extraWatchPIDs}, "handoff_committed", 15*time.Second)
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
	return exchange(ctx, c, message{Kind: "abort", ProtocolVersion: h.version}, "aborted", 15*time.Second)
}

func exchange(ctx context.Context, c net.Conn, out message, expected string, timeout time.Duration) (err error) {
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer func() {
		if !stop() && (err != nil || out.Kind == "") && out.Kind != "commit" {
			err = ctx.Err()
		}
	}()
	if err = ctx.Err(); err != nil {
		if out.Kind == "commit" {
			return errors.New("transaction cancelled before commit")
		}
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
	if err == nil && reply.Kind == expected && reply.ProtocolVersion != out.ProtocolVersion {
		err = errors.New("update protocol version mismatch")
	}
	if out.Kind == "commit" && (err != nil || reply.Kind != expected && reply.Kind != "error") {
		return errors.Join(ErrCommitUnknown, err)
	}
	if err != nil {
		return err
	}
	return reply.expect(expected)
}
