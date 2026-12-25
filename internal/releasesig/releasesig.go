// Package releasesig signs and verifies LandRemote release checksum manifests.
package releasesig

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

const (
	FormatV1             = "landremote-release-sig-v1"
	AlgorithmEd25519     = "ed25519"
	MaxSignatureFileSize = 4 << 10
)

type Envelope struct {
	Format     string `json:"format"`
	Algorithm  string `json:"algorithm"`
	Version    string `json:"version"`
	KeyID      string `json:"key_id"`
	SignedAt   string `json:"signed_at"`
	SumsSHA256 string `json:"sums_sha256"`
	Signature  string `json:"signature"`
}

func CanonicalVersion(tag string) string {
	return strings.TrimPrefix(strings.TrimSpace(tag), "v")
}

func KeyID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:8])
}

func ParsePublicKey(raw string) (ed25519.PublicKey, error) {
	key, err := decodeBase64(strings.TrimSpace(raw), ed25519.PublicKeySize)
	if err != nil {
		return nil, fmt.Errorf("invalid Ed25519 public key: %w", err)
	}
	return ed25519.PublicKey(key), nil
}

func ParsePublicKeys(raw string) ([]ed25519.PublicKey, error) {
	items := strings.Split(raw, ",")
	keys := make([]ed25519.PublicKey, 0, len(items))
	for _, item := range items {
		key, err := ParsePublicKey(item)
		if err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, nil
}

func FormatPublicKey(pub ed25519.PublicKey) string {
	return base64.StdEncoding.EncodeToString(pub)
}

func MarshalPrivateKeyPEM(priv ed25519.PrivateKey) ([]byte, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return nil, errors.New("invalid Ed25519 private key length")
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

func ParsePrivateKeyPEM(pemBytes []byte) (ed25519.PrivateKey, error) {
	raw := strings.TrimSpace(string(pemBytes))
	if !strings.HasPrefix(raw, "-----BEGIN PRIVATE KEY-----") {
		return nil, errors.New("expected PKCS#8 PRIVATE KEY PEM")
	}
	block, rest := pem.Decode([]byte(raw))
	if block == nil || block.Type != "PRIVATE KEY" || strings.TrimSpace(string(rest)) != "" {
		return nil, errors.New("expected one PKCS#8 PRIVATE KEY PEM block")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse PKCS#8 private key: %w", err)
	}
	priv, ok := key.(ed25519.PrivateKey)
	if !ok || len(priv) != ed25519.PrivateKeySize {
		return nil, errors.New("expected an Ed25519 private key")
	}
	return priv, nil
}

func SigningPayload(version, signedAt, sumsSHA256Hex string) []byte {
	return []byte(FormatV1 + "\n" + version + "\n" + signedAt + "\n" + sumsSHA256Hex + "\n")
}

func SignSums(priv ed25519.PrivateKey, version string, sumsBytes []byte, now time.Time) ([]byte, Envelope, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return nil, Envelope{}, errors.New("invalid Ed25519 private key length")
	}
	ver := CanonicalVersion(version)
	if ver == "" || len(sumsBytes) == 0 {
		return nil, Envelope{}, errors.New("release version and checksum manifest must be non-empty")
	}
	env := Envelope{
		Format:     FormatV1,
		Algorithm:  AlgorithmEd25519,
		Version:    ver,
		KeyID:      KeyID(priv.Public().(ed25519.PublicKey)),
		SignedAt:   now.UTC().Format(time.RFC3339),
		SumsSHA256: sumsHash(sumsBytes),
	}
	sig := ed25519.Sign(priv, SigningPayload(env.Version, env.SignedAt, env.SumsSHA256))
	env.Signature = base64.StdEncoding.EncodeToString(sig)
	data, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return nil, Envelope{}, err
	}
	return append(data, '\n'), env, nil
}

func VerifySums(pubs []ed25519.PublicKey, expectedTag string, sumsBytes, sigBytes []byte) (Envelope, error) {
	if len(pubs) == 0 {
		return Envelope{}, errors.New("no trusted release public keys")
	}
	if len(sumsBytes) == 0 {
		return Envelope{}, errors.New("empty release checksum manifest")
	}
	if len(sigBytes) == 0 || len(sigBytes) > MaxSignatureFileSize {
		return Envelope{}, errors.New("invalid release signature file size")
	}

	var env Envelope
	decoder := json.NewDecoder(strings.NewReader(string(sigBytes)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&env); err != nil {
		return Envelope{}, fmt.Errorf("decode release signature: %w", err)
	}
	if _, err := decoder.Token(); err != io.EOF {
		return Envelope{}, errors.New("unexpected data after release signature envelope")
	}
	if env.Format != FormatV1 || env.Algorithm != AlgorithmEd25519 {
		return Envelope{}, errors.New("unsupported release signature format or algorithm")
	}
	if version := CanonicalVersion(expectedTag); version == "" || env.Version != version {
		return Envelope{}, errors.New("release signature version mismatch")
	}
	signedAt, err := time.Parse(time.RFC3339, env.SignedAt)
	if err != nil || signedAt.UTC().Format(time.RFC3339) != env.SignedAt {
		return Envelope{}, errors.New("invalid release signature timestamp")
	}
	if _, err := hex.DecodeString(env.KeyID); err != nil || len(env.KeyID) != 16 || env.KeyID != strings.ToLower(env.KeyID) {
		return Envelope{}, errors.New("invalid release signing key ID")
	}

	actualSumsHex := sumsHash(sumsBytes)
	if subtle.ConstantTimeCompare([]byte(env.SumsSHA256), []byte(actualSumsHex)) != 1 {
		return Envelope{}, errors.New("release checksum manifest SHA-256 mismatch")
	}
	sig, err := decodeBase64(env.Signature, ed25519.SignatureSize)
	if err != nil {
		return Envelope{}, fmt.Errorf("invalid release signature encoding: %w", err)
	}
	payload := SigningPayload(env.Version, env.SignedAt, actualSumsHex)
	for _, pub := range pubs {
		if len(pub) == ed25519.PublicKeySize && KeyID(pub) == env.KeyID && ed25519.Verify(pub, payload, sig) {
			return env, nil
		}
	}
	return Envelope{}, errors.New("release signature does not match any trusted public key")
}

func sumsHash(sumsBytes []byte) string {
	sum := sha256.Sum256(sumsBytes)
	return hex.EncodeToString(sum[:])
}

func decodeBase64(raw string, size int) ([]byte, error) {
	if strings.ContainsAny(raw, "\r\n") {
		return nil, errors.New("unexpected line break in base64 data")
	}
	decoded, err := base64.StdEncoding.Strict().DecodeString(raw)
	if err != nil {
		return nil, err
	}
	if len(decoded) != size {
		return nil, fmt.Errorf("expected %d decoded bytes, got %d", size, len(decoded))
	}
	return decoded, nil
}
