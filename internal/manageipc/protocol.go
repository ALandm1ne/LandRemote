// Package manageipc implements the local B2 management protocol. The transport
// authenticates both endpoints independently of all fields in these messages.
package manageipc

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json/jsontext"
	"strings"

	"landremote/internal/rendezvous"
)

const Version = 2

type Channel string

const (
	Control   Channel = "control-v2"
	Emergency Channel = "emergency-v2"
	Admin     Channel = "admin-v2"
	Worker    Channel = "worker-v2"
	View      Channel = "view-v2"
	Maint     Channel = "maint-v2"
)

func (c Channel) Valid() bool {
	switch c {
	case Control, Emergency, Admin, Worker, View, Maint:
		return true
	}
	return false
}

type Direction uint8

const (
	ToServer Direction = iota + 1
	ToClient
)

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func validHex(s string, n int) bool {
	return len(s) == n*2 && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f')
	}) == -1
}

func NewID() string            { return randomHex(16) }
func ValidID(id string) bool   { return validHex(id, 16) && strings.Trim(id, "0") != "" }
func NewNonce() string         { return randomHex(32) }
func ValidNonce(n string) bool { return validHex(n, 32) && strings.Trim(n, "0") != "" }

type Hello struct {
	Version        uint16  `json:"v"`
	Kind           string  `json:"kind"`
	Channel        Channel `json:"channel"`
	InstallationID string  `json:"installation_id"`
	ClientNonce    string  `json:"client_nonce"`
	RouteToken     string  `json:"route_token,omitempty"`
}

type Welcome struct {
	Version        uint16   `json:"v"`
	Kind           string   `json:"kind"`
	Channel        Channel  `json:"channel"`
	InstallationID string   `json:"installation_id"`
	ClientNonce    string   `json:"client_nonce"`
	ServerNonce    string   `json:"server_nonce"`
	ConnectionID   string   `json:"connection_id"`
	ServiceEpoch   string   `json:"service_epoch"`
	WorkerEpoch    string   `json:"worker_epoch,omitempty"`
	Capabilities   []string `json:"capabilities,omitempty"`
}

func NewHello(c Channel, install, token string) Hello {
	return Hello{Version: Version, Kind: "HELLO", Channel: c, InstallationID: install, ClientNonce: NewNonce(), RouteToken: token}
}

func NewWelcome(h Hello, serviceEpoch, workerEpoch string) Welcome {
	return Welcome{Version: Version, Kind: "WELCOME", Channel: h.Channel, InstallationID: h.InstallationID, ClientNonce: h.ClientNonce,
		ServerNonce: NewNonce(), ConnectionID: NewID(), ServiceEpoch: serviceEpoch, WorkerEpoch: workerEpoch}
}

func (h Hello) valid() bool {
	return h.Version == Version && h.Kind == "HELLO" && h.Channel.Valid() && ValidID(h.InstallationID) &&
		ValidNonce(h.ClientNonce) && ((h.Channel == View && ValidNonce(h.RouteToken)) || (h.Channel != View && h.RouteToken == ""))
}

func (w Welcome) valid() bool {
	if w.Version != Version || w.Kind != "WELCOME" || !w.Channel.Valid() || !ValidID(w.InstallationID) ||
		!ValidNonce(w.ClientNonce) || !ValidNonce(w.ServerNonce) || w.ClientNonce == w.ServerNonce ||
		!ValidID(w.ConnectionID) || !ValidID(w.ServiceEpoch) {
		return false
	}
	if w.WorkerEpoch != "" || w.Channel == Worker || w.Channel == View {
		if !ValidID(w.WorkerEpoch) {
			return false
		}
	}
	seen := make(map[string]bool)
	for _, op := range w.Capabilities {
		if _, ok := Lookup(w.Channel, ToServer, op); !ok || seen[op] {
			return false
		}
		seen[op] = true
	}
	return true
}

// Request holds raw JSON only at the wire boundary. A decoded Command always
// has Request.Body cleared and a concrete value in Command.Body.
type Request struct {
	Version       uint16         `json:"v"`
	Operation     string         `json:"op"`
	ConnectionID  string         `json:"connection_id"`
	ServiceEpoch  string         `json:"service_epoch"`
	Sequence      uint64         `json:"seq,string"`
	OperationID   string         `json:"operation_id,omitempty"`
	IfRevision    *uint64        `json:"if_revision,string,omitempty"`
	WorkerEpoch   string         `json:"worker_epoch,omitempty"`
	TargetSession string         `json:"target_session,omitempty"`
	Body          jsontext.Value `json:"body"`
}

type Reply struct {
	Version      uint16    `json:"v"`
	Operation    string    `json:"op"`
	ConnectionID string    `json:"connection_id"`
	ServiceEpoch string    `json:"service_epoch"`
	Sequence     uint64    `json:"seq,string"`
	OperationID  string    `json:"operation_id,omitempty"`
	Code         string    `json:"code"`
	Generation   uint64    `json:"generation,string"`
	Revision     uint64    `json:"revision,string"`
	Phase        string    `json:"phase"`
	Committed    bool      `json:"committed"`
	Applied      bool      `json:"applied"`
	RuntimeReady bool      `json:"runtime_ready"`
	Body         ReplyBody `json:"body,omitzero"`
}

// Replies carry only projections. A route credential is confined to the
// authorized viewer.open response, and is never copied to a receipt.
type ReplyBody struct {
	Page       []Projection `json:"page,omitempty"`
	Next       string       `json:"next,omitempty"`
	RouteID    string       `json:"route_id,omitempty"`
	RouteToken string       `json:"route_token,omitempty"`
	ApprovalID string       `json:"approval_id,omitempty"`
	Digest     string       `json:"digest,omitempty"`
}

type Projection struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	Revision uint64 `json:"revision,string"`
}

type Empty struct{}
type Page struct {
	Cursor string `json:"cursor,omitempty"`
}
type Reference struct {
	ID string `json:"id"`
}
type PeerTarget struct {
	DeviceID     string  `json:"device_id"`
	PublicKey    string  `json:"public_key"`
	Role         string  `json:"role"`
	PairedAt     string  `json:"paired_at"`
	RevokedEpoch *uint64 `json:"revoked_epoch,string"`
}
type ViewerTarget struct {
	Host           string `json:"host"`
	Kind           string `json:"kind"`
	CapabilityHash string `json:"capability_hash"`
}
type Restriction struct {
	Clipboard bool `json:"clipboard,omitempty"`
	Files     bool `json:"files,omitempty"`
	Audio     bool `json:"audio,omitempty"`
	Input     bool `json:"input,omitempty"`
}
type ApprovalRequest struct {
	Operation string `json:"operation"`
	Target    string `json:"target"`
}
type Approval struct {
	ApprovalID string `json:"approval_id"`
	Digest     string `json:"digest"`
}

// Uploads are opaque candidates until validated by the profile reader.
// The administrator process, connection and expiry are bound server-side.
type Upload struct {
	Approval
	UploadID string  `json:"upload_id"`
	Total    uint32  `json:"total"`
	Index    *uint32 `json:"index"`
	SHA256   string  `json:"sha256"`
	Data     []byte  `json:"data"`
}
type Lease struct {
	GrantRevision *uint64 `json:"grant_revision,string"`
	DenyRevision  *uint64 `json:"deny_revision,string"`
}
type Acknowledgment struct {
	Lease
	SnapshotID string `json:"snapshot_id"`
	Clean      *bool  `json:"clean"`
}
type Snapshot struct {
	Lease
	SnapshotID string  `json:"snapshot_id"`
	Index      *uint32 `json:"index"`
	Count      uint32  `json:"count"`
	Data       []byte  `json:"data"`
}
type HelloIntent struct {
	RouteID string                `json:"route_id"`
	Hello   rendezvous.VideoHello `json:"hello"`
}
type SDPIntent struct {
	RouteID string                 `json:"route_id"`
	SDP     string                 `json:"sdp"`
	Video   *rendezvous.VideoSDPV2 `json:"video,omitempty"`
}
type ReadyIntent struct {
	RouteID string                `json:"route_id"`
	Ready   rendezvous.VideoReady `json:"ready"`
}
type PathIntent struct {
	RouteID string                 `json:"route_id"`
	Path    rendezvous.PathPayload `json:"path"`
}
type ByeIntent struct {
	RouteID string `json:"route_id"`
	Reason  string `json:"reason"`
}
type StaleIntent struct {
	RouteID string `json:"route_id"`
	Epoch   uint64 `json:"epoch,string"`
}
