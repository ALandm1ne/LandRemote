package windisplay

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const JournalFilename = "display-restore-journal.json"

type RestoreJournalRecord struct {
	Target                               TargetIdentity
	UserSID                              string
	OriginalMode                         Mode
	OriginalPositionX, OriginalPositionY int32
	OriginalScaling                      uint32
	OriginalDPISupported                 bool
	OriginalDPIPercent                   uint32
	OriginalDPIRel                       int32
	IntendedMode                         Mode
	IntendedDPIPercent                   uint32
}

type Journal interface {
	Load() (record RestoreJournalRecord, pending bool, err error)
	Save(RestoreJournalRecord) error
	Clear() error
}

type FileJournal struct{ Path string }

func (rec RestoreJournalRecord) validate() error {
	if rec.Target.MonitorDevicePath == "" && rec.Target.GdiDeviceName == "" && rec.Target.EDIDManufactureID == 0 {
		return errors.New("display journal has no target identity")
	}
	if rec.OriginalMode.Width == 0 || rec.OriginalMode.Height == 0 || rec.OriginalMode.RefreshHz == 0 {
		return errors.New("display journal has no original mode")
	}
	if rec.OriginalDPISupported && (!slices.Contains(scaleSteps[:], rec.OriginalDPIPercent) || rec.UserSID == "") {
		return errors.New("display journal has no original user scale")
	}
	return nil
}

func (j FileJournal) Load() (rec RestoreJournalRecord, pending bool, err error) {
	if strings.TrimSpace(j.Path) == "" {
		return rec, false, errors.New("empty display journal path")
	}
	data, err := os.ReadFile(j.Path)
	if errors.Is(err, os.ErrNotExist) {
		return rec, false, nil
	}
	if err != nil {
		return rec, false, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	// A missing or null support flag must not silently waive DPI restoration.
	disk := struct {
		*RestoreJournalRecord
		OriginalDPISupported *bool
	}{RestoreJournalRecord: &rec}
	if err = dec.Decode(&disk); err != nil {
		return rec, false, fmt.Errorf("decode display journal: %w", err)
	}
	if disk.OriginalDPISupported == nil {
		return rec, false, errors.New("missing original DPI support in display journal")
	}
	rec.OriginalDPISupported = *disk.OriginalDPISupported
	if err = dec.Decode(new(any)); err != io.EOF {
		return rec, false, errors.New("trailing data in display journal")
	}
	if err = rec.validate(); err != nil {
		return rec, false, err
	}
	return rec, true, nil
}

func (j FileJournal) Save(rec RestoreJournalRecord) error {
	if strings.TrimSpace(j.Path) == "" {
		return errors.New("empty display journal path")
	}
	if err := rec.validate(); err != nil {
		return err
	}
	return atomicReplaceFile(j.Path, rec)
}

func atomicReplaceFile(path string, rec any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".display-journal-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(rec)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return replaceJournalFile(f.Name(), path)
}

// Startup and idle recovery run the two managers independently. Even a
// corrupt or unreadable topology journal may later replay an intermediate
// mode. Keep the original mode durable until that journal is gone.
func (j FileJournal) checkTopologyRetired() error {
	_, err := os.Stat(filepath.Join(filepath.Dir(j.Path), SuperScreenJournalFilename))
	if err == nil {
		return errors.New("physical display baseline retained pending Super Screen recovery")
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (j FileJournal) Clear() error {
	if strings.TrimSpace(j.Path) == "" {
		return errors.New("empty display journal path")
	}
	err := os.Remove(j.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
