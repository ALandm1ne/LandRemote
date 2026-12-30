package assist

import (
	"bytes"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"time"
)

const (
	assistALPN    = "landremote-assist/1"
	maxCertLength = 2048
	certSkew      = 2 * time.Minute
	certLifetime  = 75 * time.Minute
)

func certificateRole(isHost bool) (string, x509.ExtKeyUsage) {
	if isHost {
		return "host.assist.invalid", x509.ExtKeyUsageServerAuth
	}
	return "helper.assist.invalid", x509.ExtKeyUsageClientAuth
}

func newCertificate(isHost bool) (tls.Certificate, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, limit.Sub(limit, big.NewInt(1)))
	if err != nil {
		return tls.Certificate{}, err
	}
	name, usage := certificateRole(isHost)
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial.Add(serial, big.NewInt(1)),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             now.Add(-certSkew),
		NotAfter:              now.Add(certLifetime),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{usage},
		DNSNames:              []string{name},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		return tls.Certificate{}, err
	}
	leaf, err := checkCertificate(der, isHost)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv, Leaf: leaf}, nil
}

func checkCertificate(der []byte, isHost bool) (*x509.Certificate, error) {
	if len(der) == 0 || len(der) > maxCertLength {
		return nil, ErrAuthFailed
	}
	cert, err := x509.ParseCertificate(der)
	name, usage := certificateRole(isHost)
	now := time.Now()
	if err != nil || cert.PublicKeyAlgorithm != x509.Ed25519 || cert.SignatureAlgorithm != x509.PureEd25519 ||
		cert.SerialNumber.Sign() <= 0 || cert.SerialNumber.BitLen() > 128 ||
		cert.IsCA || !cert.BasicConstraintsValid || len(cert.UnhandledCriticalExtensions) != 0 ||
		cert.KeyUsage != x509.KeyUsageDigitalSignature || len(cert.UnknownExtKeyUsage) != 0 ||
		len(cert.ExtKeyUsage) != 1 || cert.ExtKeyUsage[0] != usage ||
		now.Before(cert.NotBefore) || now.After(cert.NotAfter) || cert.NotAfter.Sub(cert.NotBefore) > certSkew+certLifetime ||
		!exactSAN(cert, name) || !bytes.Equal(cert.RawIssuer, cert.RawSubject) ||
		cert.CheckSignature(cert.SignatureAlgorithm, cert.RawTBSCertificate, cert.Signature) != nil {
		return nil, ErrAuthFailed
	}
	return cert, nil
}

// Compare the full DER SEQUENCE containing a single short dNSName. Parsed
// DNSNames alone would miss alternate GeneralName forms ignored by x509.
func exactSAN(cert *x509.Certificate, name string) bool {
	for _, ext := range cert.Extensions {
		if ext.Id.Equal([]int{2, 5, 29, 17}) {
			want := []byte{0x30, byte(len(name) + 2), 0x82, byte(len(name))}
			return bytes.Equal(ext.Value, append(want, name...))
		}
	}
	return false
}

func pinnedConfig(cert tls.Certificate, peer *x509.Certificate, isHost bool) *tls.Config {
	name, _ := certificateRole(!isHost)
	pin := sha256.Sum256(peer.Raw)
	roots := x509.NewCertPool()
	roots.AddCert(peer)
	cfg := &tls.Config{
		Certificates:           []tls.Certificate{cert},
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		NextProtos:             []string{assistALPN},
		SessionTicketsDisabled: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if state.DidResume || state.NegotiatedProtocol != assistALPN || len(state.PeerCertificates) != 1 ||
				sha256.Sum256(state.PeerCertificates[0].Raw) != pin || !exactSAN(state.PeerCertificates[0], name) {
				return ErrAuthFailed
			}
			return nil
		},
	}
	if isHost {
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
		cfg.ClientCAs = roots
	} else {
		cfg.ServerName = name
		cfg.RootCAs = roots
	}
	return cfg
}

func (ex *exchange) upgrade(conn net.Conn, cert tls.Certificate, peer *x509.Certificate, isHost bool, transcript [32]byte) (*Channel, error) {
	cfg := pinnedConfig(cert, peer, isHost)
	var secure *tls.Conn
	if isHost {
		secure = tls.Server(conn, cfg)
	} else {
		secure = tls.Client(conn, cfg)
	}
	// The enclosing deadline guard handles cancellation without closing an
	// unconsumed directory reservation (HandshakeContext would close conn).
	if err := secure.Handshake(); err != nil {
		return nil, err
	}
	state := secure.ConnectionState()
	ekm, err := state.ExportKeyingMaterial("EXPORTER-LandRemote-Assist-v1", transcript[:], 32)
	if err != nil {
		return nil, err
	}
	defer clear(ekm)
	ch := &Channel{
		conn:      secure,
		sessionID: ex.sessionID,
		hostPub:   ex.host.cert.PublicKey.(ed25519.PublicKey),
		helperPub: ex.helper.cert.PublicKey.(ed25519.PublicKey),
		isHost:    isHost,
		reader:    make(chan struct{}, 1),
		writer:    make(chan struct{}, 1),
	}
	for _, bind := range []struct {
		typ   byte
		label string
	}{{FrameBindHost, "host-bind"}, {FrameBindHelper, "helper-bind"}} {
		proof := mac(ekm, encodeFields([]byte(bind.label), transcript[:]))
		if isHost == (bind.typ == FrameBindHost) {
			if err := ch.writeFrame(bind.typ, proof); err != nil {
				return nil, err
			}
		} else {
			frame, err := ch.readFrame()
			if err != nil {
				return nil, err
			}
			if frame.Type != bind.typ || !hmac.Equal(frame.Payload, proof) {
				return nil, ErrAuthFailed
			}
		}
	}
	return ch, nil
}
