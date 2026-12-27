// Package releasesig signs and verifies LandRemote release checksum manifests.
package releasesig

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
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
	MaxB2DescriptorSize  = 16 << 10
	MaxB2SumsSize        = 256 << 10
	MaxB2InstallerSize   = 2 << 30
)

// B2Release describes the one executable authorized by a B2 release. Both
// the raw descriptor and the executable are covered by the same signed SUMS.
type B2Release struct {
	Schema        int    `json:"schema"`
	Product       string `json:"product"`
	Channel       string `json:"channel"`
	Version       string `json:"version"`
	Platform      string `json:"platform"`
	Layout        int    `json:"layout"`
	MinimumReader int    `json:"minimum_reader"`
	Installer     string `json:"installer"`
	Size          int64  `json:"size"`
	SHA256        string `json:"sha256"`
}

func B2InstallerName(tag string) string {
	return "LandRemote-B2-Setup-" + CanonicalVersion(tag) + "-x64.exe"
}

func B2DescriptorName(tag string) string {
	return "LandRemote-B2-Release-" + CanonicalVersion(tag) + "-x64.json"
}

func b2Release(version string, size int64, digest string) B2Release {
	return B2Release{Schema: 1, Product: "LandRemote", Channel: "official", Version: version,
		Platform: "windows/amd64", Layout: 2, MinimumReader: 2, Installer: B2InstallerName(version),
		Size: size, SHA256: digest}
}

func DescribeB2(tag string, installer io.Reader) (B2Release, error) {
	version := CanonicalVersion(tag)
	if !validVersion(version) || installer == nil {
		return B2Release{}, errors.New("invalid B2 release input")
	}
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(installer, MaxB2InstallerSize+1))
	if err != nil {
		return B2Release{}, err
	}
	if n <= 0 || n > MaxB2InstallerSize {
		return B2Release{}, errors.New("invalid B2 installer length")
	}
	return b2Release(version, n, hex.EncodeToString(hash.Sum(nil))), nil
}

// VerifyB2Release validates the raw signed bytes before interpreting either
// document. An A-line installer, mixed channel, or even a second spelling of
// an approved asset is never a valid first-hop bundle.
func VerifyB2Release(pubs []ed25519.PublicKey, tag string, sums, signature, descriptor []byte) (B2Release, error) {
	bad := errors.New("invalid B2 release bundle")
	if len(sums) > MaxB2SumsSize || len(descriptor) == 0 || len(descriptor) > MaxB2DescriptorSize {
		return B2Release{}, bad
	}
	manifest, err := VerifyManifest(pubs, tag, sums, signature)
	if err != nil {
		return B2Release{}, err
	}
	var d B2Release
	if jsonv2.Unmarshal(descriptor, &d, jsonv2.RejectUnknownMembers(true)) != nil ||
		d.Size <= 0 || d.Size > MaxB2InstallerSize ||
		d != b2Release(manifest.Version, d.Size, d.SHA256) {
		return B2Release{}, bad
	}
	want := map[string]string{d.Installer: d.SHA256, B2DescriptorName(d.Version): sumsHash(descriptor)}
	for line := range strings.Lines(string(sums)) {
		line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		if len(line) <= 66 || (line[64:66] != "  " && line[64:66] != " *") {
			return B2Release{}, bad
		}
		digest, err := hex.DecodeString(line[:64])
		if err != nil || hex.EncodeToString(digest) != want[line[66:]] {
			return B2Release{}, bad
		}
		delete(want, line[66:])
	}
	if len(want) != 0 {
		return B2Release{}, bad
	}
	return d, nil
}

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
	if !validVersion(ver) || len(sumsBytes) == 0 {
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
	env, err := verifyManifest(pubs, expectedTag, sumsBytes, sigBytes)
	if err != nil {
		return Envelope{}, err
	}
	if env.Format != FormatV1 {
		return Envelope{}, errors.New("expected V1 release signature")
	}
	return Envelope{Format: env.Format, Algorithm: env.Algorithm, Version: env.Version, KeyID: env.KeyID, SignedAt: env.SignedAt, SumsSHA256: env.SumsSHA256, Signature: env.Signature}, nil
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
