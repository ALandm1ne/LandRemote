package assist

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"math/big"
	"net"
	"testing"
	"time"
)

func TestCertificateConstraints(t *testing.T) {
	cert, err := newCertificate(true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := checkCertificate(cert.Leaf.Raw, false); err == nil {
		t.Fatal("accepted host certificate as helper")
	}
	broken := append([]byte(nil), cert.Leaf.Raw...)
	broken[len(broken)-1] ^= 1
	if _, err := checkCertificate(broken, true); err == nil {
		t.Fatal("accepted invalid self-signature")
	}
	for _, tc := range []struct {
		name   string
		change func(*x509.Certificate)
	}{
		{"extra DNS", func(c *x509.Certificate) { c.DNSNames = []string{"host.assist.invalid", "other.invalid"} }},
		{"extra IP", func(c *x509.Certificate) { c.IPAddresses = []net.IP{net.IPv4(127, 0, 0, 1)} }},
		{"extra EKU", func(c *x509.Certificate) {
			c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}
		}},
		{"key usage", func(c *x509.Certificate) { c.KeyUsage |= x509.KeyUsageKeyEncipherment }},
		{"CA", func(c *x509.Certificate) { c.IsCA = true }},
		{"expired", func(c *x509.Certificate) { c.NotAfter = time.Now().Add(-time.Minute) }},
		{"future", func(c *x509.Certificate) { c.NotBefore = time.Now().Add(time.Minute) }},
		{"lifetime", func(c *x509.Certificate) { c.NotAfter = time.Now().Add(2 * time.Hour) }},
		{"serial", func(c *x509.Certificate) { c.SerialNumber = new(big.Int).Lsh(big.NewInt(1), 128) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmpl := *cert.Leaf
			tc.change(&tmpl)
			der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, cert.Leaf.PublicKey, cert.PrivateKey.(ed25519.PrivateKey))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := checkCertificate(der, true); err == nil {
				t.Fatal("accepted invalid role certificate")
			}
		})
	}
}

func TestPinnedConfig(t *testing.T) {
	host, err := newCertificate(true)
	if err != nil {
		t.Fatal(err)
	}
	helper, err := newCertificate(false)
	if err != nil {
		t.Fatal(err)
	}
	other, err := newCertificate(false)
	if err != nil {
		t.Fatal(err)
	}
	cfg := pinnedConfig(host, helper.Leaf, true)
	if cfg.InsecureSkipVerify || !cfg.SessionTicketsDisabled || cfg.ClientSessionCache != nil ||
		cfg.MinVersion != tls.VersionTLS13 || cfg.MaxVersion != tls.VersionTLS13 || cfg.ClientAuth != tls.RequireAndVerifyClientCert {
		t.Fatal("invalid TLS configuration")
	}
	state := tls.ConnectionState{NegotiatedProtocol: assistALPN, PeerCertificates: []*x509.Certificate{helper.Leaf}}
	if err := cfg.VerifyConnection(state); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*tls.ConnectionState){
		func(s *tls.ConnectionState) { s.NegotiatedProtocol = "" },
		func(s *tls.ConnectionState) { s.DidResume = true },
		func(s *tls.ConnectionState) { s.PeerCertificates = nil },
		func(s *tls.ConnectionState) { s.PeerCertificates = []*x509.Certificate{other.Leaf} },
	} {
		bad := state
		change(&bad)
		if err := cfg.VerifyConnection(bad); err == nil {
			t.Fatal("accepted invalid TLS state")
		}
	}
}
