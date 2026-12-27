//go:build windows

package winservice

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"

	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/winsecurestore"
)

func replaceJournalFile(src, dst string) error {
	from, err := windows.UTF16PtrFromString(src)
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(dst)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(from, to, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}

const (
	runtimeDirectory = "LandRemoteService/state/runtime"
	runFileName      = "run-state.json"
	maxRunRecord     = 1024
)

// RunJournal holds the sole read/write handle for the service lifetime. The
// caller keeps the verified store pinned until this journal has been closed.
type RunJournal struct {
	mu      sync.Mutex
	dir     windows.Handle
	file    windows.Handle
	dirID   winsecurestore.FileIdentity
	install string
}

var _ RunStateStore = (*RunJournal)(nil)

type runRecord struct {
	Schema         uint32   `json:"schema"`
	InstallationID string   `json:"installation_id"`
	State          RunState `json:"state"`
	Digest         string   `json:"sha256,omitempty"`
}

func encodeRunRecord(install string, state RunState) ([]byte, error) {
	// Only the installer can create the empty, clean bootstrap record.
	if !manageipc.ValidID(install) || state != (RunState{}) &&
		(!manageipc.ValidID(state.ServiceEpoch) || !manageipc.ValidID(state.WorkerEpoch) || state.ProcessCreated == 0) {
		return nil, ErrRunState
	}
	rec := runRecord{Schema: managedstate.Schema, InstallationID: install, State: state}
	raw, err := json.Marshal(rec)
	if err != nil {
		return nil, err
	}
	// Detect torn records, including a mixture of two syntactically valid
	// states. Authenticity comes from the protected parent and file DACL.
	sum := sha256.Sum256(raw)
	rec.Digest = hex.EncodeToString(sum[:])
	return json.Marshal(rec)
}

func decodeRunRecord(install string, raw []byte) (RunState, error) {
	var rec runRecord
	if len(raw) == 0 || len(raw) > maxRunRecord || json.Unmarshal(raw, &rec, json.RejectUnknownMembers(true)) != nil {
		return RunState{}, ErrRunState
	}
	canonical, err := encodeRunRecord(install, rec.State)
	if err != nil || !bytes.Equal(raw, canonical) {
		return RunState{}, ErrRunState
	}
	return rec.State, nil
}

// OpenRunJournal never initializes or repairs an absent or malformed record.
func OpenRunJournal(s *winsecurestore.Store) (*RunJournal, error) {
	return openRunJournal(s, false)
}

// CreateRunJournal is reserved for an approved installer under maintenance
// exclusivity. FILE_CREATE rejects all existing objects, including empty ones.
func CreateRunJournal(s *winsecurestore.Store) (*RunJournal, error) {
	return openRunJournal(s, true)
}

func openRunJournal(s *winsecurestore.Store, create bool) (*RunJournal, error) {
	if s == nil {
		return nil, fs.ErrInvalid
	}
	b := s.Binding()
	want := b.Objects[runtimeDirectory]
	if want.Kind != winsecurestore.Directory || !manageipc.ValidID(b.InstallationID) {
		return nil, winsecurestore.ErrUntrusted
	}
	base, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, windows.KF_FLAG_DONT_VERIFY)
	if err != nil {
		return nil, err
	}
	return bindRunJournal(filepath.Join(base, runtimeDirectory), want.File, b.InstallationID, create)
}

func bindRunJournal(path string, dirID winsecurestore.FileIdentity, install string, create bool) (*RunJournal, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	const dirAccess = windows.FILE_TRAVERSE | windows.FILE_READ_ATTRIBUTES | windows.READ_CONTROL | windows.SYNCHRONIZE
	dir, err := windows.CreateFile(name, dirAccess, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	j := &RunJournal{dir: dir, dirID: dirID, install: install}
	if err := j.openFile(create); err != nil {
		return nil, errors.Join(err, j.Close())
	}
	return j, nil
}

func (j *RunJournal) openFile(create bool) error {
	if err := j.verify(j.dir, true); err != nil {
		return err
	}
	leaf, err := windows.NewNTUnicodeString(runFileName)
	if err != nil {
		return err
	}
	// Resolve the single fixed leaf relative to the verified, non-deletable
	// runtime directory. No inheritance, no sharing and no path re-resolution.
	attrs := windows.OBJECT_ATTRIBUTES{RootDirectory: j.dir, ObjectName: leaf,
		Attributes: windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	disposition := uint32(windows.FILE_OPEN)
	if create {
		disposition = windows.FILE_CREATE
		attrs.SecurityDescriptor, err = windows.SecurityDescriptorFromString(winsecurestore.MachineFileSDDL)
		if err != nil {
			return err
		}
	}
	var status windows.IO_STATUS_BLOCK
	const options = windows.FILE_OPEN_REPARSE_POINT | windows.FILE_NON_DIRECTORY_FILE |
		windows.FILE_SYNCHRONOUS_IO_NONALERT | windows.FILE_WRITE_THROUGH
	var h windows.Handle
	if err := windows.NtCreateFile(&h, windows.FILE_GENERIC_READ|windows.FILE_GENERIC_WRITE, &attrs, &status,
		nil, 0, 0, disposition, options, 0, 0); err != nil {
		return errors.Join(ErrRunState, err)
	}
	j.file = h
	if create {
		return j.write(RunState{})
	}
	_, err = j.read()
	return err
}

func verifyRunDescriptor(sd *windows.SECURITY_DESCRIPTOR, directory bool) error {
	if sd == nil || !sd.IsValid() {
		return winsecurestore.ErrUntrusted
	}
	const flags = windows.SE_DACL_PRESENT | windows.SE_DACL_PROTECTED
	control, _, err := sd.Control()
	if err != nil || control&flags != flags || control&windows.SE_DACL_DEFAULTED != 0 {
		return winsecurestore.ErrUntrusted
	}
	want := winsecurestore.MachineFileSDDL
	if directory {
		want = winsecurestore.DirectorySDDL
	}
	// Request only owner and DACL, then compare the complete descriptor,
	// including BA ownership, ACE order, masks, flags and both SIDs.
	if sd.String() != want {
		return winsecurestore.ErrUntrusted
	}
	return nil
}

func (j *RunJournal) verify(h windows.Handle, directory bool) error {
	if h == 0 {
		return fs.ErrClosed
	}
	kind, err := windows.GetFileType(h)
	if err != nil || kind != windows.FILE_TYPE_DISK {
		return errors.Join(winsecurestore.ErrUntrusted, err)
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return err
	}
	id := winsecurestore.FileIdentity{VolumeSerialNumber: info.VolumeSerialNumber,
		FileIndexHigh: info.FileIndexHigh, FileIndexLow: info.FileIndexLow}
	if id.VolumeSerialNumber != j.dirID.VolumeSerialNumber || directory && id != j.dirID ||
		id.FileIndexLow|id.FileIndexHigh == 0 || info.NumberOfLinks != 1 ||
		info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DEVICE) != 0 ||
		(info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) != directory {
		return winsecurestore.ErrUntrusted
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	return verifyRunDescriptor(sd, directory)
}

func (j *RunJournal) read() (RunState, error) {
	if err := errors.Join(j.verify(j.dir, true), j.verify(j.file, false)); err != nil {
		return RunState{}, err
	}
	return readRunRecord(j.file, j.install)
}

func readRunRecord(file windows.Handle, install string) (RunState, error) {
	if _, err := windows.Seek(file, 0, io.SeekStart); err != nil {
		return RunState{}, err
	}
	var raw [maxRunRecord + 1]byte
	var n uint32
	if err := windows.ReadFile(file, raw[:], &n, nil); err != nil {
		return RunState{}, err
	}
	return decodeRunRecord(install, raw[:n])
}

func (j *RunJournal) ReadRunState() (RunState, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.read()
}

func (j *RunJournal) write(state RunState) error {
	if err := errors.Join(j.verify(j.dir, true), j.verify(j.file, false)); err != nil {
		return err
	}
	if err := writeRunRecord(j.file, j.install, state); err != nil {
		return err
	}
	if got, err := j.read(); err != nil || got != state {
		return errors.Join(ErrRunState, err)
	}
	return nil
}

func writeRunRecord(file windows.Handle, install string, state RunState) error {
	raw, err := encodeRunRecord(install, state)
	if err != nil {
		return err
	}
	// Retain the exclusive file object. A crash after truncation requires
	// recovery, never the creation of a second file or a clean default.
	if _, err := windows.Seek(file, 0, io.SeekStart); err != nil {
		return err
	}
	if err := windows.SetEndOfFile(file); err != nil {
		return err
	}
	var n uint32
	if err := windows.WriteFile(file, raw, &n, nil); err != nil {
		return err
	}
	if int(n) != len(raw) {
		return io.ErrShortWrite
	}
	return windows.FlushFileBuffers(file)
}

func (j *RunJournal) WriteRunState(next RunState) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	old, err := j.read()
	if err != nil {
		return err
	}
	if next.Dirty == old.Dirty || next.Dirty && old.WorkerEpoch == next.WorkerEpoch {
		return ErrRunState
	}
	if old.Dirty {
		old.Dirty = false
		if old != next {
			return ErrRunState
		}
	}
	return j.write(next)
}

func (j *RunJournal) Close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	var err error
	if j.file != 0 {
		err = windows.CloseHandle(j.file)
		j.file = 0
	}
	if j.dir != 0 {
		err = errors.Join(err, windows.CloseHandle(j.dir))
		j.dir = 0
	}
	return err
}
