package rendezvous

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/hkdf"
)

type StatusReqPayload struct{}
type HostStatusPayload struct {
	InboundFirewallOK *bool  `json:"inbound_firewall_ok,omitempty"`
	Ready             bool   `json:"ready"`
	Busy              bool   `json:"busy"`
	ActivePeer        string `json:"active_peer,omitempty"`
	LANIP             string `json:"lan_ip,omitempty"`
	Hostname          string `json:"hostname,omitempty"`
	ControlMode       string `json:"control_mode,omitempty"`
	SessionState      string `json:"session_state,omitempty"`
	ServiceBacked     bool   `json:"service_backed,omitempty"`
	UpdatedAt         int64  `json:"updated_at"`
}

type sealedStatus struct {
	Ephemeral  []byte `json:"epk"`
	Ciphertext []byte `json:"ct"`
}

// RFC 7748 Edwards-to-Montgomery map. Only PUBLIC, pinned identity material
// enters the variable-time arithmetic. ECDH rejects low-order shared secrets.
func statusRecipient(pub ed25519.PublicKey) (*ecdh.PublicKey, error) {
	if len(pub) != ed25519.PublicKeySize {
		return nil, ErrWrongRecipient
	}
	var be [32]byte
	for i, b := range pub {
		be[31-i] = b
	}
	be[0] &= 127
	y := new(big.Int).SetBytes(be[:])
	one := big.NewInt(1)
	p := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 255), big.NewInt(19))
	if y.Cmp(p) >= 0 {
		return nil, ErrWrongRecipient
	}
	den := new(big.Int).Sub(one, y)
	if den.ModInverse(den, p) == nil {
		return nil, ErrWrongRecipient
	}
	u := new(big.Int).Add(one, y)
	u.Mul(u, den).Mod(u, p).FillBytes(be[:])
	for i := 0; i < 16; i++ {
		be[i], be[31-i] = be[31-i], be[i]
	}
	return ecdh.X25519().NewPublicKey(be[:])
}

func identityX25519(id *Identity) (*ecdh.PrivateKey, error) {
	if id == nil || len(id.Private) != ed25519.PrivateKeySize {
		return nil, ErrWrongRecipient
	}
	digest := sha512.Sum512(id.Private.Seed())
	return ecdh.X25519().NewPrivateKey(digest[:32])
}

func statusAAD(e Envelope) []byte {
	var b bytes.Buffer
	b.WriteString("landremote-host-status-v1\x00")
	for _, v := range []string{e.From, e.To, e.SessionID, e.Kind} {
		writeLenPrefixed(&b, []byte(v))
	}
	return binary.BigEndian.AppendUint64(b.Bytes(), e.Epoch)
}

func statusKey(secret, epk, aad []byte) ([]byte, error) {
	key := make([]byte, chacha20poly1305.KeySize)
	_, err := io.ReadFull(hkdf.New(sha256.New, secret, epk, aad), key)
	return key, err
}

func SignHostStatus(id *Identity, pub ed25519.PublicKey, session string, epoch uint64, p HostStatusPayload, now time.Time) (Envelope, error) {
	if id == nil || epoch == 0 || session == "" {
		return Envelope{}, errors.New("invalid status context")
	}
	recipient, err := statusRecipient(pub)
	if err != nil {
		return Envelope{}, err
	}
	eph, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return Envelope{}, err
	}
	shared, err := eph.ECDH(recipient)
	if err != nil {
		return Envelope{}, err
	}
	to := DeviceIDFromPublic(pub)
	aad := statusAAD(Envelope{From: id.DeviceID, To: to, Kind: KindHostStatus, SessionID: session, Epoch: epoch})
	epk := eph.PublicKey().Bytes()
	key, err := statusKey(shared, epk, aad)
	if err != nil {
		return Envelope{}, err
	}
	a, err := chacha20poly1305.New(key)
	if err != nil {
		return Envelope{}, err
	}
	plain, err := json.Marshal(p)
	if err != nil {
		return Envelope{}, err
	}
	// Fresh ephemeral key for EVERY message => this AEAD key is used only once.
	box := sealedStatus{epk, a.Seal(nil, make([]byte, a.NonceSize()), plain, aad)}
	return SignEnvelope(id, to, KindHostStatus, session, epoch, 0, box, now)
}

// OpenHostStatus authenticates the signed routing metadata before decryption.
// Callers separately enforce pairing role, freshness/order and nonce replay policy.
func OpenHostStatus(id *Identity, sender ed25519.PublicKey, e Envelope, now time.Time) (p HostStatusPayload, err error) {
	if len(sender) != ed25519.PublicKeySize || id == nil || len(id.Private) != ed25519.PrivateKeySize || e.Kind != KindHostStatus {
		return p, ErrWrongRecipient
	}
	if err = VerifyEnvelope(e, sender, DeviceIDFromPublic(sender), id.DeviceID, now); err != nil {
		return
	}
	return decryptHostStatus(id, e)
}

func decryptHostStatus(id *Identity, e Envelope) (p HostStatusPayload, err error) {
	var box sealedStatus
	if err = json.Unmarshal(e.Payload, &box); err != nil {
		return
	}
	epk, err := ecdh.X25519().NewPublicKey(box.Ephemeral)
	if err != nil {
		return
	}
	priv, err := identityX25519(id)
	if err != nil {
		return
	}
	shared, err := priv.ECDH(epk)
	if err != nil {
		return
	}
	aad := statusAAD(e)
	key, err := statusKey(shared, box.Ephemeral, aad)
	if err != nil {
		return
	}
	a, err := chacha20poly1305.New(key)
	if err != nil {
		return
	}
	plain, err := a.Open(nil, make([]byte, a.NonceSize()), box.Ciphertext, aad)
	if err != nil {
		return
	}
	err = json.Unmarshal(plain, &p)
	return
}
