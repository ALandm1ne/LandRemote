package rendezvous

import (
	"bytes"
	"container/heap"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

const (
	EnvelopeVersion = 1

	KindStatusReq  = "status_req"
	KindHostStatus = "host_status"
	KindOffer      = "offer"
	KindAnswer     = "answer"
	KindStale      = "stale"
	KindBye        = "bye"
	KindHello      = "hello"
	KindReady      = "ready"
	KindVideoPath  = "video-path"
	KindInputPath  = "input-path"
	KindGroupSync  = "group_sync"

	KindVideoFormatLost = "video-format-lost"
	KindVideoResume     = "video-resume"

	GroupSyncState   = "state"
	GroupSyncAck     = "ack"
	GroupSyncRequest = "request"

	ByeLocalClose       = "local_close"
	ByeReconnectTimeout = "reconnect_timeout"
	ByeRevoked          = "revoked"
	ByeFailedAuth       = "failed_auth"
	ByeModeMismatch     = "mode_mismatch"
	ByeHostUpdating     = "host_updating"

	MaxClockSkew = 120 * time.Second
)

var (
	ErrBadSignature   = errors.New("e2e: invalid Ed25519 signature")
	ErrClockSkew      = errors.New("e2e: timestamp outside replay window")
	ErrReplayedNonce  = errors.New("e2e: replayed nonce")
	ErrReplayFull     = errors.New("e2e: replay history full")
	ErrStaleEpoch     = errors.New("e2e: stale epoch")
	ErrSessionClosed  = errors.New("e2e: session already terminated")
	ErrWrongRecipient = errors.New("e2e: recipient mismatch")
)

// Envelope is an end-to-end Ed25519-signed signaling message forwarded opaquely
// through the untrusted rendezvous server.
type Envelope struct {
	Version   int             `json:"v"`
	Kind      string          `json:"kind"`
	From      string          `json:"from"`
	To        string          `json:"to"`
	SessionID string          `json:"session_id"`
	Epoch     uint64          `json:"epoch"`
	Attempt   uint32          `json:"attempt,omitempty"`
	Nonce     string          `json:"nonce"`
	Timestamp int64           `json:"ts"`
	Payload   json.RawMessage `json:"payload,omitempty"`
	Sig       string          `json:"sig"`
}

// SDPPayload carries the full gathered SDP (including UDP4 host candidates and
// DTLS certificate fingerprint) inside the signed envelope.
type SDPPayload struct {
	AppVersion  AppVersion      `json:"app_version,omitempty"`
	SDP         string          `json:"sdp"`
	ControlMode string          `json:"control_mode,omitempty"`
	Caps        map[string]bool `json:"caps,omitempty"`
	Reason      string          `json:"reason,omitempty"`
	VideoV2     *VideoSDPV2     `json:"video_v2,omitempty"`
}

// VideoHelloPayload requests the host's authoritative video/control session mode.
type VideoHelloPayload struct {
	ReadOnly            bool          `json:"read_only,omitempty"`
	Display             bool          `json:"display,omitempty"`
	Clipboard           bool          `json:"clipboard,omitempty"`
	ClipboardVersion    uint8         `json:"clipboard_version,omitempty"`
	FileTransfer        bool          `json:"file_transfer,omitempty"`
	FileTransferVersion int           `json:"file_transfer_version,omitempty"`
	Video               bool          `json:"video"`
	Audio               bool          `json:"audio,omitempty"`
	VideoV2             *VideoHelloV2 `json:"video_v2,omitempty"`
	FrameGeometryV1     bool          `json:"frame_geometry_v1,omitempty"`
	SourceLeaseV1       bool          `json:"source_lease_v1,omitempty"`
	VideoColorEvents    uint8         `json:"video_color_events,omitempty"`
}

// VideoReadyPayload carries the host's authoritative control mode ("" | "sim" | "desktop").
type VideoReadyPayload struct {
	Display             bool          `json:"display,omitempty"`
	Clipboard           bool          `json:"clipboard,omitempty"`
	ClipboardVersion    uint8         `json:"clipboard_version,omitempty"`
	FileTransfer        bool          `json:"file_transfer,omitempty"`
	FileTransferVersion int           `json:"file_transfer_version,omitempty"`
	Audio               bool          `json:"audio,omitempty"`
	ControlMode         string        `json:"control_mode,omitempty"`
	VideoV2             *VideoReadyV2 `json:"video_v2,omitempty"`
	FrameGeometryV1     bool          `json:"frame_geometry_v1,omitempty"`
	SourceLeaseV1       bool          `json:"source_lease_v1,omitempty"`
	VideoColorEvents    uint8         `json:"video_color_events,omitempty"`
}

// PathPayload carries the observed ICE endpoints (legacy host pairs omit all v2 fields) for
// reciprocal RTP and input DataChannel path verification.
type PathPayload struct {
	Version    int    `json:"version,omitempty"`
	LocalType  string `json:"local_type,omitempty"`
	RemoteType string `json:"remote_type,omitempty"`
	Transport  string `json:"transport,omitempty"`
	Local      string `json:"local"`
	Remote     string `json:"remote"`
}

// StalePayload informs an authenticated peer of the current epoch.
type StalePayload struct {
	CurrentEpoch uint64 `json:"current_epoch"`
}

// GroupSyncPayload travels in a signed KindGroupSync envelope over WireRelay.
// StateJSON is the signed public group state. A receipt refers to its canonical
// digest. The recipient must independently check the group signatures and revisions.
type GroupSyncPayload struct {
	GroupID       string          `json:"group_id"`
	Revision      uint64          `json:"revision"`
	AdminRevision uint64          `json:"admin_revision"`
	Kind          string          `json:"kind"` // state, ack or request
	StateJSON     json.RawMessage `json:"state_json,omitempty"`
	Digest        string          `json:"digest,omitempty"`
}

// ByePayload always terminates this session ID. A planned update is only
// reconnectable when bound to a separately acknowledged operation.
type ByePayload struct {
	Reason        string `json:"reason"`
	UpdateID      string `json:"update_id,omitempty"`
	TargetVersion string `json:"target_version,omitempty"`
	RetryAfterMS  uint32 `json:"retry_after_ms,omitempty"`
}

func RandomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func writeLenPrefixed(buf *bytes.Buffer, s []byte) {
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(s)))
	buf.Write(lenBuf[:])
	buf.Write(s)
}

func canonicalEnvelopeBytes(env Envelope) []byte {
	var buf bytes.Buffer
	buf.WriteString("landremote-e2e-v1\x00")
	var num [8]byte
	binary.BigEndian.PutUint32(num[:4], uint32(env.Version))
	buf.Write(num[:4])
	writeLenPrefixed(&buf, []byte(env.Kind))
	writeLenPrefixed(&buf, []byte(env.From))
	writeLenPrefixed(&buf, []byte(env.To))
	writeLenPrefixed(&buf, []byte(env.SessionID))
	binary.BigEndian.PutUint64(num[:], env.Epoch)
	buf.Write(num[:])
	binary.BigEndian.PutUint32(num[:4], env.Attempt)
	buf.Write(num[:4])
	writeLenPrefixed(&buf, []byte(env.Nonce))
	binary.BigEndian.PutUint64(num[:], uint64(env.Timestamp))
	buf.Write(num[:])
	// Hash exact payload bytes so any candidate/DTLS/field mutation invalidates sig.
	payloadHash := sha256.Sum256(env.Payload)
	buf.Write(payloadHash[:])
	return buf.Bytes()
}

// SignEnvelope populates Version, From, Nonce, Timestamp (if zero), marshals payload,
// and attaches an Ed25519 signature over canonical bytes.
func SignEnvelope(id *Identity, to, kind, sessionID string, epoch uint64, attempt uint32, payload any, now time.Time) (Envelope, error) {
	if id == nil || len(id.Private) != ed25519.PrivateKeySize {
		return Envelope{}, errors.New("e2e: missing signing identity")
	}
	nonce, err := RandomHex(12)
	if err != nil {
		return Envelope{}, err
	}
	var rawPayload json.RawMessage
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return Envelope{}, err
		}
		rawPayload = b
	}
	if now.IsZero() {
		now = time.Now()
	}
	env := Envelope{
		Version:   EnvelopeVersion,
		Kind:      kind,
		From:      id.DeviceID,
		To:        to,
		SessionID: sessionID,
		Epoch:     epoch,
		Attempt:   attempt,
		Nonce:     nonce,
		Timestamp: now.Unix(),
		Payload:   rawPayload,
	}
	sig := ed25519.Sign(id.Private, canonicalEnvelopeBytes(env))
	env.Sig = base64.StdEncoding.EncodeToString(sig)
	return env, nil
}

// VerifyEnvelope checks addressing, timestamp, Ed25519 signature and the
// signed Hello/Ready color capability version before session-specific checks.
func VerifyEnvelope(env Envelope, peerPub ed25519.PublicKey, expectedFrom, expectedTo string, now time.Time) error {
	if env.Version != EnvelopeVersion {
		return ErrBadSignature
	}
	if env.From == "" || env.From != expectedFrom || env.To != expectedTo {
		return ErrWrongRecipient
	}
	if env.SessionID == "" || len(env.Nonce) < 16 || env.Epoch == 0 {
		return ErrBadSignature
	}
	if now.IsZero() {
		now = time.Now()
	}
	skew := now.Sub(time.Unix(env.Timestamp, 0))
	if skew < -MaxClockSkew || skew > MaxClockSkew {
		return ErrClockSkew
	}
	sig, err := base64.StdEncoding.DecodeString(env.Sig)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return ErrBadSignature
	}
	if len(peerPub) != ed25519.PublicKeySize || !ed25519.Verify(peerPub, canonicalEnvelopeBytes(env), sig) {
		return ErrBadSignature
	}
	if env.Kind == KindHello || env.Kind == KindReady {
		return checkVideoColorCapability(env.Payload)
	}
	return nil
}

type sessionTrack struct {
	currentEpoch  uint64
	terminalEpoch uint64
	terminal      bool
}

// The nonce window and the lifetime epoch/terminal history have independent
// bounds. Never evict a live nonce or a session floor to admit a new key.
// Fixed-size fingerprints also bound space for variable-length wire fields.
const (
	maxReplayNonces   = 1 << 16
	maxReplaySessions = 1 << 16
)

type replayKey [sha256.Size]byte

type nonceEntry struct {
	key replayKey
	at  time.Time
}

// A single expiry queue covers every SID, including those never seen again.
// Callers can supply times out of order.
type nonceHeap []nonceEntry

func (h nonceHeap) Len() int           { return len(h) }
func (h nonceHeap) Less(i, j int) bool { return h[i].at.Before(h[j].at) }
func (h nonceHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *nonceHeap) Push(x any)        { *h = append(*h, x.(nonceEntry)) }
func (h *nonceHeap) Pop() any {
	last := len(*h) - 1
	e := (*h)[last]
	(*h)[last] = nonceEntry{}
	*h = (*h)[:last]
	return e
}

// ReplayGuard enforces monotonic epochs, nonce uniqueness, and terminal state
// per (peer_device, session_id). Only offers and terminal marks need durable
// state for the guard's lifetime. HELLO and status traffic use just the window.
type ReplayGuard struct {
	mu       sync.Mutex
	sessions map[replayKey]sessionTrack
	nonces   map[replayKey]struct{}
	expiry   nonceHeap
}

func NewReplayGuard() *ReplayGuard {
	return &ReplayGuard{sessions: make(map[replayKey]sessionTrack), nonces: make(map[replayKey]struct{})}
}

func (g *ReplayGuard) key(peerID, sessionID string) replayKey {
	// Device IDs are fixed-length hexadecimal strings.
	return sha256.Sum256([]byte(peerID + "\x00" + sessionID))
}

func (g *ReplayGuard) checkLocked(session replayKey, nonce string, now time.Time) (nonceEntry, error) {
	if now.IsZero() {
		now = time.Now()
	}
	cutoff := now.Add(-2 * MaxClockSkew)
	for len(g.expiry) > 0 && g.expiry[0].at.Before(cutoff) {
		delete(g.nonces, heap.Pop(&g.expiry).(nonceEntry).key)
		if len(g.expiry) == 0 {
			// Release the backing storage after an idle window, even
			// when a previous burst filled the entire cache.
			g.expiry = nil
			g.nonces = make(map[replayKey]struct{})
		}
	}
	key := sha256.Sum256(append(session[:], nonce...))
	if _, seen := g.nonces[key]; seen {
		return nonceEntry{}, ErrReplayedNonce
	}
	return nonceEntry{key: key, at: now}, nil
}

func (g *ReplayGuard) recordLocked(e nonceEntry) error {
	if len(g.nonces) >= maxReplayNonces {
		return ErrReplayFull
	}
	g.nonces[e.key] = struct{}{}
	heap.Push(&g.expiry, e)
	return nil
}

// CheckNonce records a fresh nonce and rejects duplicates within the replay window.
func (g *ReplayGuard) CheckNonce(peerID, sessionID, nonce string, now time.Time) error {
	return g.checkNonce(peerID, sessionID, nonce, now, false)
}

// Active-session controls must check terminal state and consume their nonce
// atomically without advancing the highest consumed Offer.
func (g *ReplayGuard) checkNonce(peerID, sessionID, nonce string, now time.Time, requireOpen bool) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	key := g.key(peerID, sessionID)
	if requireOpen && g.terminalLocked(key) {
		return ErrSessionClosed
	}
	e, err := g.checkLocked(key, nonce, now)
	if err != nil {
		return err
	}
	return g.recordLocked(e)
}

// AcceptOffer checks that an incoming OFFER has a strictly newer epoch than the
// current epoch and that the session has not entered a terminal state.
func (g *ReplayGuard) AcceptOffer(peerID, sessionID string, epoch uint64, nonce string, now time.Time) (currentEpoch uint64, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	k := g.key(peerID, sessionID)
	st, exists := g.sessions[k]
	e, err := g.checkLocked(k, nonce, now)
	if err != nil {
		return st.currentEpoch, err
	}
	if st.terminal {
		return st.terminalEpoch, ErrSessionClosed
	}
	if epoch <= st.currentEpoch {
		return st.currentEpoch, ErrStaleEpoch
	}
	if !exists && len(g.sessions) >= maxReplaySessions {
		return 0, ErrReplayFull
	}
	if err := g.recordLocked(e); err != nil {
		return st.currentEpoch, err
	}
	st.currentEpoch = epoch
	g.sessions[k] = st
	return st.currentEpoch, nil
}

// CurrentEpoch returns the active epoch for (peerID, sessionID).
func (g *ReplayGuard) CurrentEpoch(peerID, sessionID string) uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.sessions[g.key(peerID, sessionID)].currentEpoch
}

// MarkTerminal locks a session in a terminal state so lower or subsequent offers
// for that session cannot revive it.
func (g *ReplayGuard) MarkTerminal(peerID, sessionID string, epoch uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	k := g.key(peerID, sessionID)
	st, exists := g.sessions[k]
	if !exists && len(g.sessions) >= maxReplaySessions {
		// The table never shrinks. All unseen SIDs are now closed for
		// this guard's lifetime, including this one.
		return
	}
	st.terminal = true
	st.terminalEpoch = max(st.terminalEpoch, epoch)
	st.currentEpoch = max(st.currentEpoch, epoch)
	g.sessions[k] = st
}

// IsTerminal also closes unknown SIDs when no more lifetime records fit.
func (g *ReplayGuard) IsTerminal(peerID, sessionID string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.terminalLocked(g.key(peerID, sessionID))
}

func (g *ReplayGuard) terminalLocked(key replayKey) bool {
	st, exists := g.sessions[key]
	return st.terminal || (!exists && len(g.sessions) >= maxReplaySessions)
}

// --- Zero-trust one-time pairing crypto ---

var pairBase32 = base32.NewEncoding("ABCDEFGHJKLMNPQRSTUVWXYZ23456789").WithPadding(base32.NoPadding)

// GeneratePairCode generates an 80-bit one-time pairing code formatted XXXX-XXXX-XXXX-XXXX.
func GeneratePairCode() (string, error) {
	var raw [10]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	enc := pairBase32.EncodeToString(raw[:]) // 16 chars
	return fmt.Sprintf("%s-%s-%s-%s", enc[0:4], enc[4:8], enc[8:12], enc[12:16]), nil
}

// NormalizePairCode strips hyphens/spaces and uppercases the pairing code.
func NormalizePairCode(code string) (string, error) {
	s := strings.ToUpper(strings.TrimSpace(code))
	s = strings.ReplaceAll(s, "-", "")
	s = strings.ReplaceAll(s, " ", "")
	if len(s) != 16 {
		return "", errors.New("pair code: expected 16 characters (XXXX-XXXX-XXXX-XXXX)")
	}
	if _, err := pairBase32.DecodeString(s); err != nil {
		return "", errors.New("pair code: invalid characters")
	}
	return s, nil
}

// PairSlotHash derives the rendezvous slot identifier sent to the VPS.
// Because SHA-256 is one-way, the VPS cannot recover the code or forge PairMessage MACs.
func PairSlotHash(code string) (string, error) {
	norm, err := NormalizePairCode(code)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte("landremote-pair-slot-v1\x00" + norm))
	return hex.EncodeToString(sum[:]), nil
}

func pairMACKey(normCode string) []byte {
	sum := sha256.Sum256([]byte("landremote-pair-mac-v1\x00" + normCode))
	return sum[:]
}

// PairMessage is exchanged once during pairing and authenticated by BOTH the
// sender's Ed25519 private key and an HMAC keyed by the out-of-band pairing code.
type PairMessage struct {
	DeviceID  string `json:"device_id"`
	PubKey    string `json:"pubkey"`
	Role      string `json:"role"`
	Label     string `json:"label,omitempty"`
	Nonce     string `json:"nonce"`
	Timestamp int64  `json:"ts"`
	Sig       string `json:"sig"`
	MAC       string `json:"mac"`
}

func canonicalPairBytes(m PairMessage) []byte {
	var buf bytes.Buffer
	buf.WriteString("landremote-pair-msg-v1\x00")
	writeLenPrefixed(&buf, []byte(m.DeviceID))
	writeLenPrefixed(&buf, []byte(m.PubKey))
	writeLenPrefixed(&buf, []byte(m.Role))
	writeLenPrefixed(&buf, []byte(m.Label))
	writeLenPrefixed(&buf, []byte(m.Nonce))
	var ts [8]byte
	binary.BigEndian.PutUint64(ts[:], uint64(m.Timestamp))
	buf.Write(ts[:])
	return buf.Bytes()
}

func SignPairMessage(code string, id *Identity, role, label string, now time.Time) (PairMessage, error) {
	if !ValidPeerRole(role) {
		return PairMessage{}, errors.New("pair: invalid local role")
	}
	if id == nil || len(id.Private) != ed25519.PrivateKeySize || !id.Private.Public().(ed25519.PublicKey).Equal(id.Public) ||
		DeviceIDFromPublic(id.Public) != id.DeviceID {
		return PairMessage{}, errors.New("pair: invalid identity")
	}
	norm, err := NormalizePairCode(code)
	if err != nil {
		return PairMessage{}, err
	}
	nonce, err := RandomHex(12)
	if err != nil {
		return PairMessage{}, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	msg := PairMessage{
		DeviceID:  id.DeviceID,
		PubKey:    base64.StdEncoding.EncodeToString(id.Public),
		Role:      role,
		Label:     label,
		Nonce:     nonce,
		Timestamp: now.Unix(),
	}
	canon := canonicalPairBytes(msg)
	msg.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(id.Private, canon))
	mac := hmac.New(sha256.New, pairMACKey(norm))
	mac.Write(canon)
	msg.MAC = base64.StdEncoding.EncodeToString(mac.Sum(nil))
	return msg, nil
}

func VerifyPairMessage(code string, msg PairMessage, expectedRole string, now time.Time) (ed25519.PublicKey, error) {
	norm, err := NormalizePairCode(code)
	if err != nil {
		return nil, err
	}
	if !ValidPeerRole(expectedRole) || msg.Role != expectedRole {
		return nil, errors.New("pair: unexpected peer role")
	}
	if now.IsZero() {
		now = time.Now()
	}
	skew := now.Sub(time.Unix(msg.Timestamp, 0))
	if skew < -MaxClockSkew || skew > MaxClockSkew {
		return nil, ErrClockSkew
	}
	pubBytes, err := base64.StdEncoding.DecodeString(msg.PubKey)
	if err != nil || len(pubBytes) != ed25519.PublicKeySize {
		return nil, errors.New("pair: invalid peer public key")
	}
	pub := ed25519.PublicKey(pubBytes)
	if DeviceIDFromPublic(pub) != msg.DeviceID {
		return nil, errors.New("pair: device_id does not match public key")
	}
	canon := canonicalPairBytes(msg)
	gotMAC, err := base64.StdEncoding.DecodeString(msg.MAC)
	if err != nil {
		return nil, errors.New("pair: invalid pairing code MAC")
	}
	mac := hmac.New(sha256.New, pairMACKey(norm))
	mac.Write(canon)
	if !hmac.Equal(gotMAC, mac.Sum(nil)) {
		return nil, errors.New("pair: pairing code authentication failed")
	}
	sig, err := base64.StdEncoding.DecodeString(msg.Sig)
	if err != nil || len(sig) != ed25519.SignatureSize || !ed25519.Verify(pub, canon, sig) {
		return nil, ErrBadSignature
	}
	return pub, nil
}

// PairSAS computes a 6-digit visual confirmation digest bound to both device keys and the pairing code.
func PairSAS(hostPub, ctrlPub ed25519.PublicKey, code string) string {
	norm, err := NormalizePairCode(code)
	if err != nil {
		return "000000"
	}
	h := sha256.New()
	h.Write([]byte("landremote-pair-sas-v1\x00"))
	h.Write(hostPub)
	h.Write(ctrlPub)
	h.Write([]byte(norm))
	sum := h.Sum(nil)
	n := binary.BigEndian.Uint32(sum[:4]) % 1000000
	return fmt.Sprintf("%06d", n)
}
