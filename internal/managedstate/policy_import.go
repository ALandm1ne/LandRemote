package managedstate

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
)

var (
	ErrPolicyCorrupt = errors.New("policy-corrupt")
	ErrPolicyUnknown = errors.New("policy-schema-unknown")
	ErrSchemaTooNew  = errors.New("schema-too-new")
)

// AliasProof is supplied by the offline, trusted preflight adapter, never
// inferred from a peer ID or from the contents of the policy being imported.
// An unproven source release has no automatic alias mapping.
type AliasProof struct {
	Release        string `json:"release"`
	Key            string `json:"key"`
	Scope          string `json:"scope"`
	EvidenceSHA256 string `json:"evidence_sha256"`
}

type ImportedPolicy struct {
	SourceFormat       string `json:"source_format"`
	Missing            bool   `json:"missing"`
	LegacyDefaultAllow bool   `json:"legacy_default_allow"`
	LoginWasPresent    bool   `json:"login_was_present"`
	LoginWasNull       bool   `json:"login_was_null"`
	Inherited          bool   `json:"inherited"`
	Contradiction      bool   `json:"contradiction"`
	NeedsReview        bool   `json:"needs_review"`
	AliasMerged        bool   `json:"alias_merged"`
}

type legacyRow struct {
	Revoked        *bool          `json:"revoked"`
	Login          jsontext.Value `json:"unattended_login"`
	LastRevocation jsontext.Value `json:"last_revocation"`
}

func (r legacyRow) convert(report *ImportedPolicy) (PolicyRow, error) {
	if r.Revoked == nil {
		return PolicyRow{}, ErrPolicyCorrupt
	}
	row := PolicyRow{Revoked: *r.Revoked}
	if r.LastRevocation != nil && (r.LastRevocation.Kind() != '"' || json.Unmarshal(r.LastRevocation, &row.LastRevocation) != nil) {
		return PolicyRow{}, ErrPolicyCorrupt
	}
	report.LoginWasPresent = report.LoginWasPresent || r.Login != nil
	switch string(r.Login) {
	case "":
		report.Inherited = true
		row.UnattendedLogin = !row.Revoked
	case "null":
		report.LoginWasNull = true
		report.NeedsReview = true
	case "true":
		if row.Revoked {
			report.Contradiction = true
		}
		row.UnattendedLogin = !row.Revoked
	case "false":
	default:
		return PolicyRow{}, ErrPolicyCorrupt
	}
	return row, nil
}

func policy(row PolicyRow) PolicyDocument {
	return PolicyDocument{Schema, 1, map[string]PolicyRow{ControllerPolicy: row}}
}

// ImportPolicy distinguishes absence (nil) from a present but empty file.
// Fresh installations must have no prior authorization material.
func ImportPolicy(raw []byte, release string, alias *AliasProof) (PolicyDocument, ImportedPolicy, error) {
	report := ImportedPolicy{SourceFormat: release}
	closed := policy(PolicyRow{Revoked: true})
	if len(raw) > AssetLimit(pairingPolicy) {
		return closed, report, ErrSize
	}
	if !legacyRelease(release) && !(release == "fresh" && raw == nil) {
		return closed, report, ErrPolicyUnknown
	}
	if raw == nil {
		report.Missing = true
		report.NeedsReview = release != "fresh"
		report.LegacyDefaultAllow = release == "v0.2.0" || release == "v0.2.1"
		return closed, report, nil
	}
	var f struct {
		Version  int                  `json:"version"`
		Policies map[string]legacyRow `json:"policies"`
	}
	if json.Unmarshal(raw, &f, json.RejectUnknownMembers(true)) != nil {
		return closed, report, ErrPolicyCorrupt
	}
	if f.Version > 1 {
		return closed, report, ErrSchemaTooNew
	}
	if f.Version != 1 || len(f.Policies) == 0 {
		return closed, report, ErrPolicyCorrupt
	}
	primary, present := f.Policies[ControllerPolicy]
	if present {
		delete(f.Policies, ControllerPolicy)
	}
	if len(f.Policies) > 0 {
		if len(f.Policies) != 1 || alias == nil || alias.Release != release || alias.Scope != ControllerPolicy ||
			alias.Key == "" || !validHex(alias.EvidenceSHA256, 64) {
			return closed, report, ErrPolicyUnknown
		}
		old, ok := f.Policies[alias.Key]
		if !ok {
			return closed, report, ErrPolicyUnknown
		}
		report.AliasMerged = true
		if !present {
			primary = old
		} else {
			previous, err := old.convert(&report)
			if err != nil {
				return closed, report, err
			}
			row, err := primary.convert(&report)
			if err != nil {
				return closed, report, err
			}
			if row != previous || string(primary.Login) != string(old.Login) {
				report.NeedsReview = true
				row.Revoked = row.Revoked || previous.Revoked
				row.UnattendedLogin = row.UnattendedLogin && previous.UnattendedLogin && !row.Revoked
				if row.LastRevocation == "" {
					row.LastRevocation = previous.LastRevocation
				}
				if previous.LastRevocation != "" && row.LastRevocation != previous.LastRevocation {
					return closed, report, ErrFloor
				}
			}
			return policy(row), report, nil
		}
	}
	row, err := primary.convert(&report)
	if err != nil {
		return closed, report, err
	}
	return policy(row), report, nil
}
