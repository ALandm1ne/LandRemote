package releasesig

import (
	"bytes"
	"crypto/ed25519"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const FormatV2 = "landremote-release-sig-v2"

type ManifestEnvelopeV2 struct {
	Format           string `json:"format"`
	Algorithm        string `json:"algorithm"`
	Version          string `json:"version"`
	KeyID            string `json:"key_id"`
	SignedAt         string `json:"signed_at"`
	SumsSHA256       string `json:"sums_sha256"`
	SecurityCritical bool   `json:"security_critical"`
	Signature        string `json:"signature"`
}

type VerifiedManifest struct {
	Format, Version, KeyID, SignedAt, SumsSHA256 string
	SecurityCritical                             bool
}

var releaseVersion = regexp.MustCompile(`^(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)

func validVersion(s string) bool {
	if len(s) > 128 {
		return false
	}
	match := releaseVersion.FindStringSubmatch(s)
	if match == nil {
		return false
	}
	for _, id := range strings.Split(match[1], ".") {
		if len(id) > 1 && id[0] == '0' && strings.Trim(id, "0123456789") == "" {
			return false
		}
	}
	return true
}

func (env ManifestEnvelopeV2) signingPayload() []byte {
	bit := "0"
	if env.SecurityCritical {
		bit = "1"
	}
	return []byte(strings.Join([]string{FormatV2, AlgorithmEd25519, env.Version, env.KeyID, env.SignedAt, env.SumsSHA256, "security_critical=" + bit, ""}, "\n"))
}

func SignManifestV2(priv ed25519.PrivateKey, version string, signedAt time.Time, sumsBytes []byte, securityCritical bool) ([]byte, error) {
	version = CanonicalVersion(version)
	if len(priv) != ed25519.PrivateKeySize || !validVersion(version) || len(sumsBytes) == 0 || signedAt.UTC().Year() < 0 || signedAt.UTC().Year() > 9999 {
		return nil, errors.New("invalid release signing input")
	}
	env := ManifestEnvelopeV2{Format: FormatV2, Algorithm: AlgorithmEd25519, Version: version, KeyID: KeyID(priv.Public().(ed25519.PublicKey)), SignedAt: signedAt.UTC().Format(time.RFC3339), SumsSHA256: sumsHash(sumsBytes), SecurityCritical: securityCritical}
	env.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(priv, env.signingPayload()))
	data, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

func VerifyManifest(pubs []ed25519.PublicKey, expectedTag string, sumsBytes, sigBytes []byte) (VerifiedManifest, error) {
	env, err := verifyManifest(pubs, expectedTag, sumsBytes, sigBytes)
	if err != nil {
		return VerifiedManifest{}, err
	}
	return VerifiedManifest{Format: env.Format, Version: env.Version, KeyID: env.KeyID, SignedAt: env.SignedAt, SumsSHA256: env.SumsSHA256, SecurityCritical: env.SecurityCritical}, nil
}

// Decode once by exact wire name. Only the format decides whether the
// criticality bit is required or forbidden, regardless of field order.
func decodeManifest(data []byte) (ManifestEnvelopeV2, error) {
	bad := errors.New("invalid release signature envelope")
	var env ManifestEnvelopeV2
	if len(data) > MaxSignatureFileSize || !utf8.Valid(data) || !json.Valid(data) {
		return env, bad
	}
	d := json.NewDecoder(bytes.NewReader(data))
	if first, err := d.Token(); err != nil || first != json.Delim('{') {
		return env, bad
	}
	fields := map[string]any{"format": &env.Format, "algorithm": &env.Algorithm, "version": &env.Version, "key_id": &env.KeyID, "signed_at": &env.SignedAt, "sums_sha256": &env.SumsSHA256, "signature": &env.Signature, "security_critical": &env.SecurityCritical}
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		var raw json.RawMessage
		if err != nil || !ok || fields[name] == nil || d.Decode(&raw) != nil || string(raw) == "null" || json.Unmarshal(raw, fields[name]) != nil {
			return env, bad
		}
		delete(fields, name)
	}
	if env.Format == FormatV1 && fields["security_critical"] != nil {
		delete(fields, "security_critical")
	} else if env.Format != FormatV2 {
		return env, bad
	}
	if len(fields) != 0 || env.Algorithm != AlgorithmEd25519 {
		return env, bad
	}
	return env, nil
}

func verifyManifest(pubs []ed25519.PublicKey, expectedTag string, sumsBytes, sigBytes []byte) (ManifestEnvelopeV2, error) {
	if len(pubs) == 0 || len(sumsBytes) == 0 {
		return ManifestEnvelopeV2{}, errors.New("missing trusted keys or checksum manifest")
	}
	env, err := decodeManifest(sigBytes)
	if err != nil {
		return ManifestEnvelopeV2{}, err
	}
	if version := CanonicalVersion(expectedTag); !validVersion(version) || env.Version != version {
		return ManifestEnvelopeV2{}, errors.New("release signature version mismatch")
	}
	signedAt, err := time.Parse(time.RFC3339, env.SignedAt)
	if err != nil || signedAt.UTC().Format(time.RFC3339) != env.SignedAt {
		return ManifestEnvelopeV2{}, errors.New("invalid release signature timestamp")
	}
	if _, err := hex.DecodeString(env.KeyID); err != nil || len(env.KeyID) != 16 || env.KeyID != strings.ToLower(env.KeyID) {
		return ManifestEnvelopeV2{}, errors.New("invalid release signing key ID")
	}

	actualSumsHex := sumsHash(sumsBytes)
	if subtle.ConstantTimeCompare([]byte(env.SumsSHA256), []byte(actualSumsHex)) != 1 {
		return ManifestEnvelopeV2{}, errors.New("release checksum manifest SHA-256 mismatch")
	}
	sig, err := decodeBase64(env.Signature, ed25519.SignatureSize)
	if err != nil {
		return ManifestEnvelopeV2{}, fmt.Errorf("invalid release signature encoding: %w", err)
	}
	payload := SigningPayload(env.Version, env.SignedAt, actualSumsHex)
	if env.Format == FormatV2 {
		payload = env.signingPayload()
	}
	for _, pub := range pubs {
		if len(pub) == ed25519.PublicKeySize && KeyID(pub) == env.KeyID && ed25519.Verify(pub, payload, sig) {
			return env, nil
		}
	}
	return ManifestEnvelopeV2{}, errors.New("release signature does not match any trusted public key")
}
