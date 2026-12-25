package winservice

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type journalRecord struct {
	Pending         bool `json:"pending"`
	OriginalExisted bool `json:"original_existed"`
}

// FilePolicyJournal durably stores a pending temporary SAS policy grant using
// temp-file write + fsync + atomic replace so an interrupted service run can
// reconcile SoftwareSASGeneration on restart.
type FilePolicyJournal struct {
	Path string
}

var _ PolicyJournal = (*FilePolicyJournal)(nil)

func (j *FilePolicyJournal) path() (string, error) {
	if j == nil || strings.TrimSpace(j.Path) == "" {
		return "", errors.New("empty SAS recovery journal path")
	}
	return j.Path, nil
}

func (j *FilePolicyJournal) Load() (originalExisted, pending bool, err error) {
	p, err := j.path()
	if err != nil {
		return false, false, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	var rec journalRecord
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rec); err != nil {
		return false, false, fmt.Errorf("decode SAS journal: %w", err)
	}
	if !rec.Pending {
		return false, false, errors.New("invalid SAS journal state")
	}
	return rec.OriginalExisted, true, nil
}

func (j *FilePolicyJournal) Save(originalExisted bool) error {
	p, err := j.path()
	if err != nil {
		return err
	}
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".sas-journal-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	encErr := json.NewEncoder(f).Encode(journalRecord{
		Pending:         true,
		OriginalExisted: originalExisted,
	})
	if encErr == nil {
		encErr = f.Sync()
	}
	closeErr := f.Close()
	if encErr != nil {
		return encErr
	}
	if closeErr != nil {
		return closeErr
	}
	return replaceJournalFile(tmp, p)
}

func (j *FilePolicyJournal) Clear() error {
	p, err := j.path()
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
