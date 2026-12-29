// Package clientcore owns portable, single-viewer session state. Platform
// adapters supply authenticated storage, policy, transport and rendering.
package clientcore

import (
	"context"
	"crypto/ed25519"
	"net/netip"
	"time"

	"landremote/internal/inputwire"
	"landremote/internal/media"
	"landremote/internal/rendezvous"
	"landremote/internal/viewerwire"
)

type PeerRepository interface {
	CheckAllowed(string) (rendezvous.PeerRecord, ed25519.PublicKey, error)
	List() ([]rendezvous.PeerRecord, error)
	Upsert(rendezvous.PeerRecord) error
	SetRevoked(string, bool, uint64) (rendezvous.PeerRecord, error)
	UpdateHint(rendezvous.PeerRecord, string) error
}

type NetworkPolicyResolver interface {
	Resolve(context.Context, string) (NetworkPolicySnapshot, error)
}

type PolicyMode uint8

const (
	LegacyLAN PolicyMode = iota + 1
	Configured
)

type NetworkPolicySnapshot struct {
	Mode          PolicyMode
	ProfileID     string
	Interface     string
	LocalEndpoint netip.Addr
	// CandidateFilter is an immutable, compiled profile for both directions.
	CandidateFilter func(netip.AddrPort) bool
}

type ApprovedConnectionContext struct {
	Control bool
	Audio   bool
	// These optional channels may be offered after Ready. Bind only after
	// the signed Answer and reciprocal input path have both been verified.
	Display           bool
	FileTransfer      bool
	PeerID, SessionID string
	Epoch             uint64
	Policy            NetworkPolicySnapshot
	LocalEndpoint     netip.Addr
	SelectedFormat    rendezvous.VideoFormat
}

// The transport adapter owns the concrete PeerConnection and its ICE
// sockets. Open returns their idempotent release even on partial failure.
type PeerFactory interface {
	Open(context.Context, ApprovedConnectionContext) (Peer, func(), error)
}

// Peer offers recvonly H.264. ApplyAnswer verifies the remote codec, DTLS
// and ICE candidates under the approved policy. It returns the observed
// LAN pair. A path change ends the stream and requires a new session.
type Peer interface {
	Offer(context.Context) (string, error)
	ApplyAnswer(context.Context, string) (rendezvous.PathPayload, error)
	// Units transfers ownership of complete Annex B buffers in decode order.
	// The adapter reports packet loss with a nil Data unit.
	Units() <-chan media.AccessUnit
	RequestPLI(context.Context) error
}

// InputPeer is implemented only by a desktop connection. WaitInput must
// check the open DCEP channel against the already authenticated media DTLS.
// InputBound and SendInput must not wait for a peer or invoke callbacks.
// SendInput copies the borrowed record before returning.
type InputPeer interface {
	WaitInput(context.Context) error
	InputBound() bool
	SendInput([]byte) error
	Guards() <-chan inputwire.MobileGuard
	Leases() <-chan media.SourceLease
	Probe(media.SourceLease) error
}

// FileTransferPeer opens the optional v2 channel on the authenticated control
// connection. A binding failure leaves transfer unavailable for this session.
type FileTransferPeer interface {
	BindFileTransfer() error
}

type SignalTransport interface {
	Incoming() <-chan rendezvous.RelayMessage
	Events() <-chan rendezvous.ClientEvent
	Watch(string)
	WaitConnected(context.Context) error
	SendRelayContext(context.Context, string, rendezvous.Envelope) error
	Connected() bool
	PeerOnline(string) bool
}

type SecretStore interface {
	Available() bool
	Get(context.Context, string) ([]byte, error)
	Put(context.Context, string, []byte) error
	Delete(context.Context, string) error
}

type VideoConfig = viewerwire.VideoConfig

type ViewerEvent struct {
	Present3 *viewerwire.Present3
	Ack      *viewerwire.ConfigAck
	Present  *viewerwire.PresentReceipt
}

type VideoSink interface {
	Capabilities(context.Context) (media.DecodeCaps, media.PresentAttestationCaps, error)
	Configure(context.Context, VideoConfig, DecodeBudget) error
	// Submit transfers Data on success. Tag.Proof stays in the session.
	Submit(media.AccessUnit) error
	Events() <-chan ViewerEvent
	Reset(uint64)
	Close() error
}

type Clock interface{ Now() time.Time }
type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

type Ports struct {
	Repository PeerRepository
	Policy     NetworkPolicyResolver
	Factory    PeerFactory
	Signal     SignalTransport
	Secrets    SecretStore
	Identity   *rendezvous.Identity
	Clock      Clock
}
