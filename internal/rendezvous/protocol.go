package rendezvous

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
)

const (
	WireChallenge  = "challenge"
	WireAuth       = "auth"
	WireAuthOK     = "auth_ok"
	WireError      = "error"
	WireRelay      = "relay"
	WireRelayError = "relay_error"
	WireWatch      = "watch"
	WirePresence   = "presence"
	WirePairOpen   = "pair_open"
	WirePairWait   = "pair_waiting"
	WirePairJoin   = "pair_join"
	WirePairCancel = "pair_cancel"
	WirePairPeer   = "pair_peer"
)

// WireMessage is the outer JSON frame sent over the WSS rendezvous channel.
// The server routes solely on these metadata fields and never parses Envelope.Payload.
type WireMessage struct {
	Type     string       `json:"type"`
	Nonce    string       `json:"nonce,omitempty"`
	DeviceID string       `json:"device_id,omitempty"`
	PubKey   string       `json:"pubkey,omitempty"`
	Token    string       `json:"token,omitempty"`
	Sig      string       `json:"sig,omitempty"`
	From     string       `json:"from,omitempty"`
	To       string       `json:"to,omitempty"`
	Peer     string       `json:"peer,omitempty"`
	Online   bool         `json:"online,omitempty"`
	Replaced bool         `json:"replaced,omitempty"` // Presence edge for an overlapping registration, never a Watch snapshot.
	Code     string       `json:"code,omitempty"`
	Slot     string       `json:"slot,omitempty"`
	LivePair bool         `json:"live_pair,omitempty"`
	PairID   string       `json:"pair_id,omitempty"`
	TTL      int          `json:"ttl,omitempty"`
	Envelope *Envelope    `json:"envelope,omitempty"`
	PairMsg  *PairMessage `json:"pair_msg,omitempty"`
}

func authSigningBytes(challengeNonce, deviceID, token string) []byte {
	var buf bytes.Buffer
	buf.WriteString("landremote-ws-auth-v1\x00")
	writeLenPrefixed(&buf, []byte(challengeNonce))
	writeLenPrefixed(&buf, []byte(deviceID))
	writeLenPrefixed(&buf, []byte(token))
	return buf.Bytes()
}

func buildAuthMessage(id *Identity, challengeNonce, token string) WireMessage {
	sig := ed25519.Sign(id.Private, authSigningBytes(challengeNonce, id.DeviceID, token))
	return WireMessage{
		Type:     WireAuth,
		DeviceID: id.DeviceID,
		PubKey:   base64.StdEncoding.EncodeToString(id.Public),
		Token:    token,
		Sig:      base64.StdEncoding.EncodeToString(sig),
	}
}

func verifyAuthMessage(msg WireMessage, challengeNonce string) (ed25519.PublicKey, bool) {
	pubBytes, err := base64.StdEncoding.DecodeString(msg.PubKey)
	if err != nil || len(pubBytes) != ed25519.PublicKeySize {
		return nil, false
	}
	pub := ed25519.PublicKey(pubBytes)
	if DeviceIDFromPublic(pub) != msg.DeviceID {
		return nil, false
	}
	sig, err := base64.StdEncoding.DecodeString(msg.Sig)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return nil, false
	}
	if !ed25519.Verify(pub, authSigningBytes(challengeNonce, msg.DeviceID, msg.Token), sig) {
		return nil, false
	}
	return pub, true
}

func marshalWire(m WireMessage) ([]byte, error) {
	return json.Marshal(m)
}
