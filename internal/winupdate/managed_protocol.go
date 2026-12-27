package winupdate

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"

	"landremote/internal/manageipc"
	"landremote/internal/releasesig"
)

// ManagedProtocolVersion is negotiated separately from the desktop result
// protocol (v2). An old supervisor must never process a B2 start frame.
const ManagedProtocolVersion uint16 = 1

// LockIdentity binds legacy preflight to the actual object reopened by
// the elevated supervisor, including across short-name and drive aliases.
type LockIdentity struct {
	Volume uint32
	Index  uint64 `json:",string"`
}

type ManagedUpdateRequest struct {
	Version         uint16   `json:"version"`
	OperationID     string   `json:"operation_id"`
	InstallationID  string   `json:"installation_id"`
	Kind            string   `json:"kind"`
	TargetVersion   string   `json:"target_version"`
	ReleaseBundleID string   `json:"release_bundle_id"`
	WatchPIDs       []uint32 `json:"watch_pids"`
}

// B2Evidence is untrusted input, never a trust root. Signing keys and
// installation bindings are deliberately absent from both requests.
type B2Evidence struct {
	Sums       []byte
	Signature  []byte
	Descriptor []byte
}

func (r TransactionRequest) startKind() string {
	if r.B2Evidence != nil || r.Managed != nil {
		return "start_b2"
	}
	return startKind(r.ProtocolVersion)
}

func startKind(version uint32) string {
	if version == ProtocolVersionV2 {
		return "start_v2"
	}
	return "start"
}

func (r TransactionRequest) validateB2() error {
	e := r.B2Evidence
	bad := errors.New("invalid B2 transaction")
	if e == nil || r.ProtocolVersion != ProtocolVersionV2 || !manageipc.ValidID(r.TransactionID) || !manageipc.ValidID(r.MaintenanceID) ||
		len(e.Sums) == 0 || len(e.Sums) > releasesig.MaxB2SumsSize ||
		len(e.Signature) == 0 || len(e.Signature) > releasesig.MaxSignatureFileSize ||
		len(e.Descriptor) == 0 || len(e.Descriptor) > releasesig.MaxB2DescriptorSize ||
		r.QtExeName != "landremote-qt.exe" {
		return bad
	}
	m := r.Managed
	// Independent first hop without a pre-existing B2 service.
	if m == nil {
		return nil
	}
	sum := sha256.Sum256(e.Sums)
	if m.Version != ManagedProtocolVersion || !manageipc.ValidID(m.InstallationID) ||
		!manageipc.ValidID(m.OperationID) || m.OperationID != r.TransactionID ||
		m.Kind != "update" || m.TargetVersion != r.TargetVersion ||
		m.ReleaseBundleID != hex.EncodeToString(sum[:]) || !slices.Equal(m.WatchPIDs, r.WatchPIDs) ||
		r.CustomStateDir || r.StateDir != "" || len(r.StateDirs) != 0 || len(r.LockIDs) != 0 {
		return bad
	}
	return nil
}
