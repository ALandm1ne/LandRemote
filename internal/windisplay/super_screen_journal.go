package windisplay

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const SuperScreenJournalFilename = "super-screen-restore-journal.json"

type SuperScreenJournalRecord struct {
	Version                          int
	ProviderName, VirtualMonitorGUID string
	VirtualTarget                    VirtualTarget
	SavedTopology                    TopologySnapshot
	Headless                         bool `json:",omitempty"`
}
type SuperScreenJournal interface {
	Load() (SuperScreenJournalRecord, bool, error)
	Save(SuperScreenJournalRecord) error
	Clear() error
}
type FileSuperScreenJournal struct{ Path string }

func (r SuperScreenJournalRecord) validate() error {
	// Never interpret a truncated physical journal as permission to leave
	// the desktop dark.
	if r.Version != 1 || r.ProviderName == "" || r.Headless != (r.SavedTopology.physicalCount() == 0) {
		return errors.New("invalid Super Screen restore baseline")
	}
	g, err := ParseGUID(r.VirtualMonitorGUID)
	if err != nil || g == ([16]byte{}) || g != r.VirtualTarget.MonitorGUID {
		return errors.New("invalid Super Screen monitor GUID")
	}
	return nil
}

// Older versions counted system-forced connectors as physical outputs.
// Require at least one such connector before upgrading a legacy baseline.
func (s TopologySnapshot) legacyForcedBaseline() bool {
	found := false
	for _, p := range s.Paths {
		if p.IsVirtual {
			continue
		}
		if p.TargetStatus&targetForcedAvailabilitySystem == 0 {
			return false
		}
		found = true
	}
	return found
}

func (j FileSuperScreenJournal) checkPath() error {
	if strings.TrimSpace(j.Path) == "" || strings.EqualFold(filepath.Base(j.Path), JournalFilename) {
		return errors.New("invalid Super Screen journal path")
	}
	return nil
}
func (j FileSuperScreenJournal) Load() (r SuperScreenJournalRecord, pending bool, err error) {
	if err = j.checkPath(); err != nil {
		return
	}
	f, err := os.Open(j.Path)
	if errors.Is(err, os.ErrNotExist) {
		return r, false, nil
	}
	if err != nil {
		return
	}
	defer f.Close()
	d := json.NewDecoder(f)
	d.DisallowUnknownFields()
	if err = d.Decode(&r); err != nil {
		return r, true, err
	}
	if d.Decode(new(any)) != io.EOF {
		return r, true, errors.New("trailing Super Screen journal data")
	}
	if !r.Headless && r.SavedTopology.legacyForcedBaseline() {
		r.Headless = true
	}
	return r, true, r.validate()
}
func (j FileSuperScreenJournal) Save(r SuperScreenJournalRecord) error {
	if err := j.checkPath(); err != nil {
		return err
	}
	if err := r.validate(); err != nil {
		return err
	}
	return atomicReplaceFile(j.Path, r)
}
func (j FileSuperScreenJournal) Clear() error {
	if err := j.checkPath(); err != nil {
		return err
	}
	return (FileJournal{Path: j.Path}).Clear()
}
