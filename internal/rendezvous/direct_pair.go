package rendezvous

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	directPairLimit    = 2048
	directPairAttempts = 5
	directPairTTL      = 2 * time.Minute
)

var ErrDirectPairAttempts = errors.New("direct pair: attempt limit reached")
var errPairProof = errors.New("direct pair: authentication failed")

// ListenPolicy supplies a short-lived approved listener and checks accepted
// sockets before returning them to the pairing protocol.
type ListenPolicy interface {
	Listen(context.Context, string, string) (net.Listener, error)
}

type DirectPairHostConfig struct {
	Identity                *Identity
	Role                    string // empty or RoleHost for one-way, RoleBoth for bidirectional
	Code, Label, ListenAddr string
	TTL                     time.Duration
	TLSConfig               *tls.Config
	ListenPolicy            ListenPolicy
	// Called once after binding. Empty Code requests a fresh random code.
	OnListening func(addr net.Addr, code string)
}

type DirectPairControllerConfig struct {
	Identity          *Identity
	Role              string // empty or RoleController for one-way, RoleBoth for bidirectional
	Code, Label, Addr string
	TLSConfig         *tls.Config
	DialPolicy        DialPolicy
}

func ValidDirectPairAddr(addr string) bool {
	h, p, err := net.SplitHostPort(addr)
	return err == nil && validEndpointHost(h) && validEndpointPort(p) && net.JoinHostPort(h, p) == addr
}

func validPairLabel(s string) bool {
	return utf8.ValidString(s) && utf8.RuneCountInString(s) <= 64 && strings.IndexFunc(s, unicode.IsControl) < 0
}

func directPairKey(id *Identity, code, label string) ([]byte, error) {
	if id == nil || len(id.Private) != ed25519.PrivateKeySize || !ed25519.NewKeyFromSeed(id.Private.Seed()).Equal(id.Private) ||
		!id.Private.Public().(ed25519.PublicKey).Equal(id.Public) || DeviceIDFromPublic(id.Public) != id.DeviceID || !validPairLabel(label) {
		return nil, errors.New("direct pair: invalid identity or label")
	}
	norm, err := NormalizePairCode(code)
	if err != nil {
		return nil, err
	}
	return pairMACKey(norm), nil
}

// RunDirectPairHost owns a single-use TCP slot. Every unsuccessful connection,
// including a stalled or malformed handshake, consumes one attempt.
func RunDirectPairHost(ctx context.Context, c DirectPairHostConfig) (PairResult, error) {
	roles, err := rolesForPair(true, c.Role)
	if err != nil {
		return PairResult{}, err
	}
	if c.Code == "" {
		code, err := GeneratePairCode()
		if err != nil {
			return PairResult{}, err
		}
		c.Code = code
	}
	key, err := directPairKey(c.Identity, c.Code, c.Label)
	if err != nil {
		return PairResult{}, err
	}
	if c.TTL <= 0 {
		c.TTL = directPairTTL
	}
	ctx, cancel := context.WithTimeout(ctx, c.TTL)
	defer cancel()
	if c.ListenPolicy == nil {
		addr, ok := testLoopbackAddress(c.ListenAddr, true)
		if !ok {
			return PairResult{}, ErrEgressUnverified
		}
		c.ListenAddr, c.ListenPolicy = addr, &net.ListenConfig{}
	} else {
		bind, err := netip.ParseAddrPort(c.ListenAddr)
		if err != nil || !ValidExternalAddress(bind.Addr().Unmap()) {
			return PairResult{}, ErrEgressDenied
		}
	}
	ln, err := c.ListenPolicy.Listen(ctx, "tcp", c.ListenAddr)
	if err != nil {
		return PairResult{}, err
	}
	defer ln.Close()
	stop := context.AfterFunc(ctx, func() { ln.Close() })
	defer stop()
	if c.OnListening != nil {
		c.OnListening(ln.Addr(), c.Code)
	}
	for range directPairAttempts {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return PairResult{}, ctx.Err()
			}
			return PairResult{}, err
		}
		if c.TLSConfig != nil {
			conn = tls.Server(conn, c.TLSConfig)
		}
		result, err := exchangePair(ctx, conn, c.Identity, c.Label, c.Code, key, roles)
		if ctx.Err() != nil {
			if errors.Is(err, ErrBadSignature) || errors.Is(err, errPairProof) {
				return PairResult{}, err
			}
			return PairResult{}, ctx.Err()
		}
		if err == nil {
			return result, nil
		}
	}
	return PairResult{}, ErrDirectPairAttempts
}

func RunDirectPairController(ctx context.Context, c DirectPairControllerConfig) (PairResult, error) {
	roles, err := rolesForPair(false, c.Role)
	if err != nil {
		return PairResult{}, err
	}
	key, err := directPairKey(c.Identity, c.Code, c.Label)
	if err != nil {
		return PairResult{}, err
	}
	if !ValidDirectPairAddr(c.Addr) {
		return PairResult{}, errors.New("direct pair: invalid address")
	}
	ctx, cancel := context.WithTimeout(ctx, directPairTTL)
	defer cancel()
	dialCtx, stop := context.WithTimeout(ctx, 10*time.Second)
	conn, err := dialStream(dialCtx, c.DialPolicy, c.Addr, c.TLSConfig, nil)
	stop()
	if err != nil {
		return PairResult{}, err
	}
	res, err := exchangePair(ctx, conn, c.Identity, c.Label, c.Code, key, roles)
	if err == nil && ctx.Err() != nil {
		return PairResult{}, ctx.Err()
	}
	return res, err
}

// The fixed field order is part of v1's canonical JSON transcript. No code,
// code hash or private key crosses the wire. TCP does expose public metadata.
type pairHello struct {
	DeviceID string `json:"deviceId"`
	Public   []byte `json:"public"`
	Role     string `json:"role"`
	Label    string `json:"label"`
	Nonce    string `json:"nonce"`
}
type pairProof struct {
	MAC       []byte `json:"mac"`
	Signature []byte `json:"signature"`
}

func pairTranscript(host, controller pairHello, signer string) []byte {
	payload, _ := json.Marshal([2]pairHello{host, controller})
	return append([]byte("landremote-direct-pair-v1\x00"+signer+"\x00"), payload...)
}

func directPairMAC(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(data)
	return mac.Sum(nil)
}

func exchangePair(ctx context.Context, c net.Conn, id *Identity, label, code string, key []byte, roles pairRoles) (PairResult, error) {
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { abortStream(c) })
	defer stop()
	if err := c.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return PairResult{}, err
	}
	nonce, err := RandomHex(32)
	if err != nil {
		return PairResult{}, err
	}
	local := pairHello{id.DeviceID, id.Public, roles.local, label, nonce}
	var peer pairHello
	// Controller speaks first, including proving the code before the host
	// releases its proof. A failed proof never advances to the next flight.
	exchange := func(out, in any) error {
		if roles.open {
			if err := readDirectFrame(c, directPairLimit, in); err != nil {
				return err
			}
			return writeDirectFrame(c, directPairLimit, out)
		}
		if err := writeDirectFrame(c, directPairLimit, out); err != nil {
			return err
		}
		return readDirectFrame(c, directPairLimit, in)
	}
	if err := exchange(local, &peer); err != nil {
		return PairResult{}, err
	}
	peerNonce, err := hex.DecodeString(peer.Nonce)
	if peer.Role != roles.peer || err != nil || len(peerNonce) != 32 || strings.EqualFold(peer.Nonce, nonce) || !validPairLabel(peer.Label) ||
		len(peer.Public) != ed25519.PublicKeySize || DeviceIDFromPublic(peer.Public) != peer.DeviceID || peer.DeviceID == id.DeviceID {
		return PairResult{}, errPairProof
	}
	// Keep the two proof domains distinct even when both hellos declare "both".
	signer, verifier := RoleController, RoleHost
	host, ctrl := peer, local
	if roles.open {
		host, ctrl = local, peer
		signer, verifier = RoleHost, RoleController
	}
	send := func() error {
		data := pairTranscript(host, ctrl, signer)
		proof := pairProof{directPairMAC(key, data), ed25519.Sign(id.Private, data)}
		return writeDirectFrame(c, directPairLimit, proof)
	}
	verify := func() error {
		var proof pairProof
		if err := readDirectFrame(c, directPairLimit, &proof); err != nil {
			return err
		}
		data := pairTranscript(host, ctrl, verifier)
		if !hmac.Equal(proof.MAC, directPairMAC(key, data)) {
			return errPairProof
		}
		if !ed25519.Verify(peer.Public, data, proof.Signature) {
			return ErrBadSignature
		}
		return nil
	}
	first, second := send, verify
	if roles.open {
		first, second = verify, send
	}
	if err := first(); err != nil {
		return PairResult{}, err
	}
	if err := second(); err != nil {
		return PairResult{}, err
	}
	// Require confirmation that the controller accepted the host proof.
	ack := directPairMAC(key, pairTranscript(host, ctrl, "finish"))
	if roles.open {
		var got []byte
		if err := readDirectFrame(c, directPairLimit, &got); err != nil {
			return PairResult{}, err
		}
		if !hmac.Equal(got, ack) {
			return PairResult{}, errPairProof
		}
	} else if err := writeDirectFrame(c, directPairLimit, ack); err != nil {
		return PairResult{}, err
	}
	revoked := false
	rec := PeerRecord{DeviceID: peer.DeviceID, PubKey: base64.StdEncoding.EncodeToString(peer.Public), Role: peer.Role, Label: peer.Label, PairedAt: time.Now().Unix(), Revoked: &revoked}
	return PairResult{Peer: rec, SAS: PairSAS(host.Public, ctrl.Public, code)}, nil
}
