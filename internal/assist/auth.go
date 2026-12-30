package assist

import (
	"context"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"io"
	"net"
)

var (
	ErrAuthFailed = errors.New("assist: authentication failed")
	ErrProtocol   = errors.New("assist: invalid protocol message")
)

const (
	clientInit    byte = 0x01
	hostInit      byte = 0x02
	clientProof   byte = 0x03
	hostProof     byte = 0x04
	maxAuthLength      = 4096
)

// HandshakeConfig binds the out-of-band invite to one directory reservation.
// Generation is host-only. Leave it zero for a fresh random generation.
type HandshakeConfig struct {
	Origin     string
	AssistID   string
	Code       string
	Attempt    [16]byte
	Generation [16]byte
}

// HandshakeHost authenticates the helper before returning a proof of its own.
// On error the caller must release the reservation or close conn.
func HandshakeHost(ctx context.Context, conn net.Conn, cfg HandshakeConfig) (*Channel, error) {
	return handshake(ctx, conn, cfg, true)
}

// HandshakeHelper proves knowledge of the invite code and verifies the host.
// On error the caller must close conn.
func HandshakeHelper(ctx context.Context, conn net.Conn, cfg HandshakeConfig) (*Channel, error) {
	return handshake(ctx, conn, cfg, false)
}

type hello struct {
	nonce     [32]byte
	publicKey []byte
	cert      *x509.Certificate
}

type exchange struct {
	attempt, generation, sessionID [16]byte
	host, helper                   hello
}

func handshake(ctx context.Context, conn net.Conn, cfg HandshakeConfig, isHost bool) (*Channel, error) {
	origin, _, err := CanonicalOriginForTest(cfg.Origin)
	if err != nil {
		return nil, err
	}
	id, err := NormalizeID(cfg.AssistID)
	if err != nil {
		return nil, err
	}
	code, err := NormalizeCode(cfg.Code)
	if err != nil {
		return nil, err
	}

	var channel *Channel
	err = withContext(ctx, conn.SetDeadline, func() error {
		cert, err := newCertificate(isHost)
		if err != nil {
			return err
		}
		key, err := ecdh.X25519().GenerateKey(rand.Reader)
		if err != nil {
			return err
		}
		ex := exchange{attempt: cfg.Attempt}
		local, peer := &ex.helper, &ex.host
		if isHost {
			local, peer = &ex.host, &ex.helper
			ex.generation = cfg.Generation
			if ex.generation == [16]byte{} {
				rand.Read(ex.generation[:])
			}
			rand.Read(ex.sessionID[:])
		}
		rand.Read(local.nonce[:])
		local.publicKey = key.PublicKey().Bytes()
		local.cert = cert.Leaf
		if err := ex.exchangeHellos(conn, isHost); err != nil {
			return err
		}
		transcript := ex.transcript(origin, id)
		if err := exchangeProofs(conn, isHost, key, peer.publicKey, code, transcript); err != nil {
			return err
		}
		channel, err = ex.upgrade(conn, cert, peer.cert, isHost, transcript)
		return err
	})
	if err != nil {
		return nil, err
	}
	return channel, nil
}

func (ex *exchange) exchangeHellos(conn net.Conn, isHost bool) error {
	if isHost {
		var attempt [16]byte
		if err := ex.helper.read(conn, clientInit, attempt[:]); err != nil {
			return err
		}
		if attempt != ex.attempt {
			return ErrAuthFailed
		}
		return ex.host.write(conn, hostInit, append(ex.generation[:], ex.sessionID[:]...))
	}
	if err := ex.helper.write(conn, clientInit, ex.attempt[:]); err != nil {
		return err
	}
	var prefix [32]byte
	if err := ex.host.read(conn, hostInit, prefix[:]); err != nil {
		return err
	}
	copy(ex.generation[:], prefix[:16])
	copy(ex.sessionID[:], prefix[16:])
	return nil
}

func (h *hello) write(w io.Writer, typ byte, prefix []byte) error {
	payload := append(prefix, h.nonce[:]...)
	payload = append(payload, h.publicKey...)
	payload = binary.BigEndian.AppendUint16(payload, uint16(len(h.cert.Raw)))
	return writeAuth(w, typ, append(payload, h.cert.Raw...))
}

func (h *hello) read(r io.Reader, typ byte, prefix []byte) error {
	payload, err := readAuth(r, typ)
	if err != nil {
		return err
	}
	if len(payload) < len(prefix)+66 {
		return ErrProtocol
	}
	copy(prefix, payload)
	body := payload[len(prefix):]
	copy(h.nonce[:], body[:32])
	h.publicKey = body[32:64]
	if int(binary.BigEndian.Uint16(body[64:])) != len(body)-66 {
		return ErrProtocol
	}
	h.cert, err = checkCertificate(body[66:], typ == hostInit)
	return err
}

func (ex *exchange) transcript(origin, id string) [32]byte {
	route := RouteKey(origin, id)
	hostHash := sha256.Sum256(ex.host.cert.Raw)
	helperHash := sha256.Sum256(ex.helper.cert.Raw)
	return sha256.Sum256(encodeFields(
		[]byte{0, 1}, []byte(origin), []byte(id), route[:],
		ex.attempt[:], ex.generation[:], ex.sessionID[:],
		ex.host.nonce[:], ex.helper.nonce[:], ex.host.publicKey, ex.helper.publicKey,
		hostHash[:], helperHash[:], []byte("host"), []byte("helper"),
	))
}

func encodeFields(fields ...[]byte) []byte {
	var out []byte
	for _, field := range fields {
		out = binary.BigEndian.AppendUint32(out, uint32(len(field)))
		out = append(out, field...)
	}
	return out
}

func mac(key, data []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(data)
	return m.Sum(nil)
}

func exchangeProofs(conn net.Conn, isHost bool, key *ecdh.PrivateKey, peer []byte, code string, transcript [32]byte) error {
	pub, err := ecdh.X25519().NewPublicKey(peer)
	if err != nil {
		return ErrAuthFailed
	}
	secret, err := key.ECDH(pub)
	if err != nil {
		return ErrAuthFailed
	}
	defer clear(secret)
	ikm := append(secret, code...)
	defer clear(ikm)
	keys, err := hkdf.Key(sha256.New, ikm, transcript[:], "landremote/assist/v1/auth", 96)
	if err != nil {
		return err
	}
	defer clear(keys) // The last 32 bytes (Kmeta) are reserved for metadata.
	helperMAC := mac(keys[:32], transcript[:])
	if isHost {
		// Do not send a host proof until the helper has proved knowledge of the code.
		if err := verifyProof(conn, clientProof, helperMAC); err != nil {
			return err
		}
		return writeAuth(conn, hostProof, mac(keys[32:64], transcript[:]))
	}
	if err := writeAuth(conn, clientProof, helperMAC); err != nil {
		return err
	}
	return verifyProof(conn, hostProof, mac(keys[32:64], transcript[:]))
}

func verifyProof(r io.Reader, typ byte, want []byte) error {
	got, err := readAuth(r, typ)
	if err != nil {
		return err
	}
	if !hmac.Equal(got, want) {
		return ErrAuthFailed
	}
	return nil
}

func readAuth(r io.Reader, typ byte) ([]byte, error) {
	var size [4]byte
	if _, err := io.ReadFull(r, size[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(size[:])
	if n < 1 || n > maxAuthLength {
		return nil, ErrProtocol
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	if body[0] != typ {
		return nil, ErrProtocol
	}
	return body[1:], nil
}

func writeAuth(w io.Writer, typ byte, payload []byte) error {
	if len(payload) >= maxAuthLength {
		return ErrProtocol
	}
	buf := make([]byte, 5, 5+len(payload))
	binary.BigEndian.PutUint32(buf, uint32(1+len(payload)))
	buf[4] = typ
	return writePacket(w, append(buf, payload...))
}

func writePacket(w io.Writer, buf []byte) error {
	n, err := w.Write(buf)
	if err == nil && n != len(buf) {
		return io.ErrShortWrite
	}
	return err
}
