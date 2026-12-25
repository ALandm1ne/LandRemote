package transfer

import (
	"encoding/json"
	"errors"
	"path/filepath"
)

// ConflictPolicy defaults to preserving both files.
type ConflictPolicy uint8

const (
	ConflictRename ConflictPolicy = iota
	ConflictOverwrite
	ConflictSkip
)

var errConflictPolicy = errors.New("invalid conflict policy")

func (p ConflictPolicy) String() string {
	switch p {
	case ConflictRename:
		return "rename"
	case ConflictOverwrite:
		return "overwrite"
	case ConflictSkip:
		return "skip"
	}
	return ""
}

func (p ConflictPolicy) Validate() error {
	if p.String() == "" {
		return errConflictPolicy
	}
	return nil
}

func (p ConflictPolicy) MarshalText() ([]byte, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return []byte(p.String()), nil
}

func (p *ConflictPolicy) UnmarshalText(text []byte) error {
	switch string(text) {
	case "rename":
		*p = ConflictRename
	case "overwrite":
		*p = ConflictOverwrite
	case "skip":
		*p = ConflictSkip
	default:
		return errConflictPolicy
	}
	return nil
}

// Reject explicit null, which encoding/json otherwise treats as a no-op.
func (p *ConflictPolicy) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	return p.UnmarshalText([]byte(s))
}

// ResolveDestinationPath probes full paths in a trusted directory. A skipped
// result identifies the existing path. Callers must still publish exclusively
// unless overwrite was authorized, since a concurrent writer may win the race.
func ResolveDestinationPath(dir, name string, policy ConflictPolicy, exists func(string) (bool, error)) (path string, skipped bool, renamed bool, err error) {
	if err := policy.Validate(); err != nil {
		return "", false, false, err
	}
	if exists == nil {
		return "", false, false, errors.New("missing destination lookup")
	}

	// Reuse Slice 3's UTF-8 truncation and extension rules. Its callback
	// visits the original first, then numbered names. Stop after (9999).
	const maxProbes = 1 + 9999
	probes := 0
	var lookupErr error
	base, err := UniqueFileName(name, func(candidate string) bool {
		if probes == maxProbes {
			lookupErr = ErrLimitExceeded
			return false
		}
		probes++
		var found bool
		found, lookupErr = exists(filepath.Join(dir, candidate))
		skipped = found && policy == ConflictSkip
		return lookupErr == nil && found && policy == ConflictRename
	})
	if err != nil {
		return "", false, false, ErrInvalidName
	}
	if lookupErr != nil {
		return "", false, false, lookupErr
	}
	return filepath.Join(dir, base), skipped, base != name, nil
}
