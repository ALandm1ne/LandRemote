package managedstate

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strings"

	"landremote/internal/rendezvous"
)

var (
	ErrInvalid  = errors.New("invalid-managed-state")
	ErrSize     = errors.New("migration-size-limit")
	ErrUpgrade  = errors.New("upgrade-required")
	ErrRecovery = errors.New("recovery-required")
	ErrConflict = errors.New("conflict")
	ErrFloor    = errors.New("revocation-floor")
	ErrChanged  = errors.New("source-changed")
)

func digest(raw []byte) string {
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}

func validHex(s string, n int) bool {
	if len(s) != n || s != strings.ToLower(s) {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}
func validID(s string) bool {
	return validHex(s, 32) && s != "00000000000000000000000000000000"
}
func (f FileIdentity) valid() bool { return validID(f.FileID) }

func encode(v any) ([]byte, error) {
	return json.Marshal(v, json.Deterministic(true))
}

// Require a lossless round trip for v2. This detects missing/null required
// members (including false booleans), number/string substitutions and noncanonical
// decimals while allowing whitespace and reordering. Never round through float64.
func decode[T any](raw []byte) (T, error) {
	var v, zero T
	if json.Unmarshal(raw, &v, json.RejectUnknownMembers(true)) != nil {
		return zero, ErrInvalid
	}
	canonical, err := encode(v)
	if err != nil {
		return zero, ErrInvalid
	}
	reorder := jsontext.ReorderRawObjects(true)
	a, err := jsontext.AppendFormat(nil, raw, reorder, jsontext.PreserveRawStrings(true))
	if err != nil {
		return zero, ErrInvalid
	}
	b, err := jsontext.AppendFormat(nil, canonical, reorder, jsontext.PreserveRawStrings(true))
	if err != nil || !bytes.Equal(a, b) {
		return zero, ErrInvalid
	}
	return v, nil
}

func DecodeRoot(raw []byte, install string, actual FileIdentity) (RootMetadata, error) {
	r, err := decode[RootMetadata](raw)
	if err != nil || !validID(install) || r.InstallationID != install || r.RootIdentity != actual || !actual.valid() ||
		r.CreatedAtUnix <= 0 || (r.Origin != "fresh" && r.Origin != "legacy-import") {
		return RootMetadata{}, ErrRecovery
	}
	if r.Schema > Schema || r.MinimumReader > MinimumReader || r.LayoutVersion > LayoutVersion {
		return RootMetadata{}, ErrUpgrade
	}
	if r.Schema != Schema || r.LayoutVersion != LayoutVersion || r.MinimumReader != MinimumReader {
		return RootMetadata{}, ErrInvalid
	}
	return r, nil
}

func DecodeCurrent(raw []byte, install string) (CurrentGeneration, error) {
	c, err := decode[CurrentGeneration](raw)
	if err != nil || c.Schema != Schema || !validID(install) || c.InstallationID != install || !validID(c.TransactionID) ||
		c.Generation == 0 || !validHex(c.ManifestSHA256, 64) {
		return CurrentGeneration{}, ErrRecovery
	}
	return c, nil
}

func validVersion(v, minimum string) bool {
	n, err := rendezvous.CompareAppVersion(v, minimum)
	return err == nil && n >= 0
}

func (m GenerationManifest) check(c CurrentGeneration) error {
	if m.Schema != Schema || m.InstallationID != c.InstallationID || m.TransactionID != c.TransactionID ||
		m.Generation != c.Generation || m.Parent != m.Generation-1 || m.Identity.Kind != deviceKey ||
		m.Identity.ID != m.Identity.SHA256 || !validHex(m.Identity.SHA256, 64) ||
		min(m.PolicyRevision, m.PeerRevision, m.SharingRevision, m.SignalRevision, m.OperatorRevision, m.DenyRevision) == 0 ||
		!validVersion(m.MinimumVersion, MinimumVersion) || !validVersion(m.AcceptedVersion, m.MinimumVersion) ||
		m.MinimumReader < MinimumReader {
		return ErrInvalid
	}
	if m.MinimumReader > MinimumReader || !validVersion(MinimumVersion, m.MinimumVersion) {
		return ErrUpgrade
	}
	return nil
}

func DecodePolicy(raw []byte) (PolicyDocument, error) {
	p, err := decode[PolicyDocument](raw)
	if err != nil || !p.valid() {
		return PolicyDocument{}, ErrInvalid
	}
	return p, nil
}

func (p PolicyDocument) valid() bool {
	row, ok := p.Policies[ControllerPolicy]
	return p.Schema == Schema && p.Revision > 0 && len(p.Policies) == 1 && ok && !(row.Revoked && row.UnattendedLogin)
}
