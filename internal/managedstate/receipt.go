package managedstate

import (
	"bytes"
	"errors"
)

type Receipt struct {
	Schema        uint32         `json:"schema"`
	TransactionID string         `json:"transaction_id"`
	SourceDigest  string         `json:"source_digest"`
	Policy        ImportedPolicy `json:"policy"`
}

type ServiceIntent struct {
	Installed         bool         `json:"installed"`
	WasRunning        bool         `json:"was_running"`
	StartType         string       `json:"start_type"`
	DelayedAutoStart  bool         `json:"delayed_auto_start"`
	AccountClass      string       `json:"account_class"`
	RecoveryPolicyID  string       `json:"recovery_policy_id"`
	FailureConfigHash string       `json:"failure_config_hash"`
	ImageIdentity     FileIdentity `json:"image_identity"`
	LegacyStateRef    string       `json:"legacy_state_ref"`
	LegacyJournalRef  string       `json:"legacy_journal_ref"`
	AllowTemporarySAS bool         `json:"allow_temporary_sas"`
}

func (s ServiceIntent) validate() error {
	if !s.Installed {
		if s != (ServiceIntent{}) {
			return ErrInvalid
		}
		return nil
	}
	if s.AccountClass != "LocalSystem" {
		return errors.New("unsupported-service-account")
	}
	if (s.StartType != "manual" && s.StartType != "auto" && s.StartType != "disabled") ||
		(s.StartType == "disabled" && s.WasRunning) || (s.DelayedAutoStart && s.StartType != "auto") ||
		!s.ImageIdentity.valid() || !validHex(s.FailureConfigHash, 64) || s.RecoveryPolicyID == "" ||
		s.LegacyStateRef == "" || s.LegacyJournalRef == "" {
		return ErrInvalid
	}
	return nil
}

type MigrationRecord struct {
	Schema                uint32        `json:"schema"`
	TransactionID         string        `json:"transaction_id"`
	InstallationID        string        `json:"installation_id"`
	Phase                 Phase         `json:"phase"`
	SourceFormat          string        `json:"source_format"`
	SourceDigest          string        `json:"source_digest"`
	Candidate             uint64        `json:"candidate,string"`
	ManifestSHA256        string        `json:"manifest_sha256"`
	PreviousCurrentSHA256 string        `json:"previous_current_sha256"`
	DenyRevision          uint64        `json:"deny_revision,string"`
	ApprovalID            string        `json:"approval_id"`
	ApproverBinding       string        `json:"approver_binding"`
	ApprovedScope         string        `json:"approved_scope"`
	ApprovalExpiry        int64         `json:"approval_expiry"`
	PreviousService       ServiceIntent `json:"previous_service"`
	TargetVersion         string        `json:"target_version"`
	FailureCode           string        `json:"failure_code"`
}

func (r MigrationRecord) valid() bool {
	return r.Schema == Schema && validID(r.InstallationID) && validID(r.TransactionID) &&
		validID(r.ApprovalID) && r.ApproverBinding != "" && r.ApprovedScope != "" && r.ApprovalExpiry > 0 &&
		(legacyRelease(r.SourceFormat) || (r.SourceFormat == "managed-v2" && r.Candidate > 1)) &&
		validHex(r.SourceDigest, 64) && r.Candidate > 0 && r.DenyRevision > 0 &&
		r.PreviousService.validate() == nil && validVersion(r.TargetVersion, MinimumVersion) &&
		r.Phase.index() >= 0 &&
		((r.Phase.index() < CandidateStaged.index() && r.ManifestSHA256 == "") ||
			(r.Phase.index() >= CandidateStaged.index() && validHex(r.ManifestSHA256, 64))) &&
		((r.Candidate == 1 && r.PreviousCurrentSHA256 == "") || (r.Candidate > 1 && validHex(r.PreviousCurrentSHA256, 64)))
}

func saveRecord(store Store, r MigrationRecord) error {
	if !r.valid() {
		return ErrInvalid
	}
	raw, err := encode(r)
	if err != nil {
		return err
	}
	if err := store.RecordTransaction(r.TransactionID, raw); err != nil {
		return err
	}
	back, err := store.ReadTransaction(r.TransactionID)
	if err != nil || !bytes.Equal(raw, back) {
		return ErrRecovery
	}
	return nil
}

func ReadRecord(store Store, tx, install string) (MigrationRecord, error) {
	if !validID(tx) {
		return MigrationRecord{}, ErrInvalid
	}
	raw, err := store.ReadTransaction(tx)
	if err != nil {
		return MigrationRecord{}, err
	}
	r, err := decode[MigrationRecord](raw)
	if err != nil || !r.valid() || r.TransactionID != tx || r.InstallationID != install {
		return MigrationRecord{}, ErrRecovery
	}
	return r, nil
}
