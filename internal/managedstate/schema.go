// Package managedstate defines the B2 on-disk contract and offline migration.
// All evidence and object bytes come from the protected store or pinned sources.
// This package never opens a source path or starts a service.
package managedstate

const (
	Schema           = 2
	LayoutVersion    = 2
	MinimumReader    = 2
	MinimumVersion   = "0.2.2"
	ControllerPolicy = "paired-controller"
)

type FileIdentity struct {
	VolumeSerial uint64 `json:"volume_serial,string"`
	FileID       string `json:"file_id"`
}
type RootMetadata struct {
	Schema         uint32       `json:"schema"`
	LayoutVersion  uint32       `json:"layout_version"`
	InstallationID string       `json:"installation_id"`
	MinimumReader  uint32       `json:"minimum_reader"`
	CreatedAtUnix  int64        `json:"created_at_unix"`
	Origin         string       `json:"origin"`
	RootIdentity   FileIdentity `json:"root_identity"`
}
type CurrentGeneration struct {
	Schema         uint32 `json:"schema"`
	InstallationID string `json:"installation_id"`
	Generation     uint64 `json:"generation,string"`
	ManifestSHA256 string `json:"manifest_sha256"`
	TransactionID  string `json:"transaction_id"`
}
type FileDigest struct {
	Size   uint64 `json:"size,string"`
	SHA256 string `json:"sha256"`
}
type ObjectRef struct {
	Kind   string `json:"kind"`
	ID     string `json:"id"`
	SHA256 string `json:"sha256"`
}
type GenerationManifest struct {
	Schema           uint32                `json:"schema"`
	InstallationID   string                `json:"installation_id"`
	Generation       uint64                `json:"generation,string"`
	Parent           uint64                `json:"parent,string"`
	TransactionID    string                `json:"transaction_id"`
	PolicyRevision   uint64                `json:"policy_revision,string"`
	PeerRevision     uint64                `json:"peer_revision,string"`
	SharingRevision  uint64                `json:"sharing_revision,string"`
	SignalRevision   uint64                `json:"signal_revision,string"`
	OperatorRevision uint64                `json:"operator_revision,string"`
	DenyRevision     uint64                `json:"deny_revision,string"`
	MinimumReader    uint32                `json:"minimum_reader"`
	AcceptedVersion  string                `json:"accepted_version"`
	MinimumVersion   string                `json:"minimum_version"`
	Identity         ObjectRef             `json:"identity"`
	Signal           *ObjectRef            `json:"signal,omitempty"`
	Files            map[string]FileDigest `json:"files"`
}

type PolicyDocument struct {
	Schema   uint32               `json:"schema"`
	Revision uint64               `json:"revision,string"`
	Policies map[string]PolicyRow `json:"policies"`
}
type PolicyRow struct {
	Revoked         bool   `json:"revoked"`
	UnattendedLogin bool   `json:"unattended_login"`
	LastRevocation  string `json:"last_revocation"`
}

type Peer struct {
	DeviceID     string `json:"device_id"`
	PubKey       string `json:"pubkey"`
	Role         string `json:"role"`
	Label        string `json:"label,omitempty"`
	PairedAt     int64  `json:"paired_at"`
	Revoked      bool   `json:"revoked"`
	RevokedEpoch uint64 `json:"revoked_epoch,string"`
}
type PeerHistory struct {
	DeviceID       string `json:"device_id"`
	RevokedEpoch   uint64 `json:"revoked_epoch,string"`
	PairRevision   uint64 `json:"pair_revision,string"`
	Deleted        bool   `json:"deleted"`
	ReviewRequired bool   `json:"review_required"`
}
type PeerDocument struct {
	Schema   uint32          `json:"schema"`
	Revision uint64          `json:"revision,string"`
	Peers    map[string]Peer `json:"peers"`
}
type HistoryDocument struct {
	Schema       uint32                 `json:"schema"`
	DenyRevision uint64                 `json:"deny_revision,string"`
	History      map[string]PeerHistory `json:"history"`
}
