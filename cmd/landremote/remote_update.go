package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strconv"
	"time"

	"github.com/pion/webrtc/v4"

	"landremote/internal/rendezvous"
	"landremote/internal/winupdate"
)

// Only the trusted host service constructs candidates. Neither the viewer nor
// the session protocol supplies a source, installer, signature or command line.
type remoteUpdateCandidate struct {
	TargetVersion, ReleaseID string
	SecurityCritical         bool
}

type remoteUpdateHostService struct {
	// Candidate reads a verified, policy-eligible snapshot. Never download on HELLO.
	Candidate func(context.Context) (remoteUpdateCandidate, error)
	// Request prepares under a live grant. It must not drain or commit. The
	// service owns the independent revocation observer until Commit or Abort.
	Request func(ctx context.Context, candidate remoteUpdateCandidate, peerID, sessionID string, authorize func() bool) (operationID string, err error)
	Commit  func(ctx context.Context, operationID string) error
	Abort   func(operationID string)
}

type remoteHostUpdateStatus struct {
	Eligible         bool   `json:"eligible"`
	HostVersion      string `json:"hostVersion"`
	TargetVersion    string `json:"targetVersion"`
	SecurityCritical bool   `json:"securityCritical"`
	State            string `json:"state"`
	Message          string `json:"message"`
}

func remoteUpdateNewer(target, current string) bool {
	return winupdate.CheckServiceUpgrade(current, target) == nil
}

// A reconnect hint grants no authority. It only suppresses automatic
// display changes and transfer features on a fresh, signed session.
func validUpdateHello(h rendezvous.VideoHello) bool {
	return h.ResumeUpdateID == "" || validMaintenanceID(h.ResumeUpdateID) && !h.HasMobileFields() &&
		h.HostUpdate == 0 && !h.Display && !h.Clipboard && !h.FileTransfer && !h.ClipboardLazyFiles &&
		h.ClipboardVersion == 0 && h.FileTransferVersion == 0
}

func (c remoteUpdateCandidate) id() string {
	sum := sha256.Sum256([]byte(c.ReleaseID))
	return hex.EncodeToString(sum[:])
}

func (s *remoteUpdateHostService) candidate(ctx context.Context) (remoteUpdateCandidate, bool) {
	if s == nil || s.Candidate == nil || s.Request == nil || s.Abort == nil || s.Commit == nil {
		return remoteUpdateCandidate{}, false
	}
	c, err := s.Candidate(ctx)
	if err != nil || ctx.Err() != nil || c.ReleaseID == "" || !remoteUpdateNewer(c.TargetVersion, string(localAppVersion())) {
		return remoteUpdateCandidate{}, false
	}
	return c, true
}

const (
	updateChannelLabel          = "landremote.host-update.v1"
	remoteUpdateMaxMessage      = 8 << 10
	remoteUpdateChallengeTTL    = time.Minute
	remoteUpdateAckTimeout      = 5 * time.Second
	remoteUpdateTerminalTimeout = 30 * time.Second
)

var errRemoteUpdateUnavailable = errors.New("当前会话无法请求宿主更新")

// Every step has its own closed schema and a per-direction sequence. Even a
// peer with full control cannot submit a path, URL or installer argument.
type updateHeader struct {
	Version   uint16 `json:"v"`
	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	Epoch     uint64 `json:"transport_epoch,string"`
	Sequence  uint64 `json:"seq,string"`
}
type updateInspect struct {
	updateHeader
	RequestID string `json:"request_id"`
}
type updateOffer struct {
	updateInspect
	CandidateID   string `json:"candidate_id"`
	TargetVersion string `json:"target_version"`
	Critical      bool   `json:"critical"`
	Challenge     string `json:"challenge"`
	ExpiresInMS   int    `json:"expires_in_ms"`
}
type updateProbe struct {
	updateInspect
	CandidateID string `json:"candidate_id"`
	Challenge   string `json:"challenge"`
}
type updateConfirmed struct {
	updateInspect
	CandidateID    string `json:"candidate_id"`
	ConfirmationID string `json:"confirmation_id"`
}
type updateRequestHost struct {
	updateProbe
	TargetVersion  string `json:"target_version"`
	ConfirmationID string `json:"confirmation_id"`
}
type updateAccepted struct {
	updateInspect
	OperationID   string `json:"operation_id"`
	TargetVersion string `json:"target_version"`
}
type updateRestart struct {
	updateHeader
	OperationID   string `json:"operation_id"`
	TargetVersion string `json:"target_version"`
}
type updateRejected struct {
	updateInspect
	Code string `json:"code"`
}

// Single owner for sequence numbers and I/O. Pion callbacks only perform
// bounded admission; channel failure never terminates the media epoch.
type remoteDataChannel interface {
	Transport() *webrtc.SCTPTransport
	ReadyState() webrtc.DataChannelState
	OnOpen(func())
	SendText(string) error
	Close() error
}

type remoteUpdateWire struct {
	sid                   string
	epoch, sent, received uint64
	dc                    remoteDataChannel
	incoming              chan []byte
	ctx                   context.Context
	cancel                context.CancelFunc
}

func bindRemoteUpdate(ctx context.Context, sid string, epoch uint64, dc *webrtc.DataChannel, authorized func() bool) *remoteUpdateWire {
	ctx, cancel := context.WithCancel(ctx)
	w := &remoteUpdateWire{sid: sid, epoch: epoch, dc: dc, incoming: make(chan []byte, 2), ctx: ctx, cancel: cancel}
	dc.OnClose(cancel)
	dc.OnMessage(func(m webrtc.DataChannelMessage) {
		if ctx.Err() != nil || !m.IsString || len(m.Data) == 0 || len(m.Data) > remoteUpdateMaxMessage || !authorized() {
			cancel()
			return
		}
		select {
		case w.incoming <- m.Data:
		default:
			cancel()
		}
	})
	return w
}

func (w *remoteUpdateWire) header(kind string) updateHeader {
	w.sent++
	return updateHeader{1, kind, w.sid, w.epoch, w.sent}
}
func (w *remoteUpdateWire) send(payload any) bool {
	data, err := json.Marshal(payload)
	return w.ctx.Err() == nil && err == nil && len(data) <= remoteUpdateMaxMessage && w.dc.SendText(string(data)) == nil
}

func (w *remoteUpdateWire) decode(raw []byte, kind string, dst any) bool {
	if len(raw) > remoteUpdateMaxMessage {
		return false
	}
	// A missing or null target must not silently become the explicit
	// empty-string request for the latest host-verified candidate.
	var fields map[string]jsontext.Value
	if json.Unmarshal(raw, &fields) != nil {
		return false
	}
	for _, value := range fields {
		if value.Kind() == 'n' {
			return false
		}
	}
	var h updateHeader
	if json.Unmarshal(raw, &h) != nil || h.Version != 1 || h.Type != kind || h.SessionID != w.sid || h.Epoch != w.epoch || h.Sequence == 0 || h.Sequence != w.received+1 ||
		string(fields["transport_epoch"]) != strconv.Quote(strconv.FormatUint(h.Epoch, 10)) ||
		string(fields["seq"]) != strconv.Quote(strconv.FormatUint(h.Sequence, 10)) ||
		kind == "request_host_update" && fields["target_version"] == nil || kind == "offer" && fields["critical"] == nil ||
		json.Unmarshal(raw, dst, json.RejectUnknownMembers(true)) != nil {
		return false
	}
	w.received++
	return true
}

func (w *remoteUpdateWire) receive(timeout time.Duration) []byte {
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-w.ctx.Done():
		return nil
	case <-t.C:
		return nil
	case b := <-w.incoming:
		return b
	}
}
func (w *remoteUpdateWire) close() {
	w.cancel()
	_ = w.dc.Close()
}
