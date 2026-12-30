package winupdate

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const maxResultSize = 16 << 10

var errInvalidResult = errors.New("invalid update transaction record")

func init() {
	resultDirectory = func() (string, error) {
		root, err := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, 0)
		if err != nil {
			return "", err
		}
		return filepath.Join(root, "LandRemote", "updates", "results"), nil
	}
	readResultFiles = readResults
}

// Pin each parent while opening or creating the next. In particular never
// follow a replacement updates/results junction on read, publish or abort.
func pinResults(dir string, create bool) (stagePins, error) {
	root := filepath.Dir(filepath.Dir(filepath.Dir(dir)))
	pins, err := stagePinDirectory(root)
	if err != nil {
		return nil, err
	}
	var sd *windows.SECURITY_DESCRIPTOR
	if create {
		user, e := windows.GetCurrentProcessToken().GetTokenUser()
		if e != nil {
			pins.close()
			return nil, e
		}
		// Match the private updater cache. Existing directories keep their
		// ACL and the cache's live directory handles remain valid.
		sd, err = windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;" + user.User.Sid.String() + ")")
		if err != nil {
			pins.close()
			return nil, err
		}
	}
	path := root
	for _, name := range []string{"LandRemote", "updates", "results"} {
		path = filepath.Join(path, name)
		h, err := stageOpen(pins.last(), name, windows.FILE_DIRECTORY_FILE, windows.FILE_READ_ATTRIBUTES, nil)
		if create && errors.Is(err, windows.STATUS_OBJECT_NAME_NOT_FOUND) {
			h, err = stageOpen(pins.last(), name, windows.FILE_DIRECTORY_FILE, windows.FILE_READ_ATTRIBUTES, sd)
			if errors.Is(err, windows.STATUS_OBJECT_NAME_COLLISION) {
				h, err = stageOpen(pins.last(), name, windows.FILE_DIRECTORY_FILE, windows.FILE_READ_ATTRIBUTES, nil)
			}
		}
		if err != nil {
			pins.close()
			if errors.Is(err, windows.STATUS_OBJECT_NAME_NOT_FOUND) {
				return nil, os.ErrNotExist
			}
			return nil, err
		}
		pins = append(pins, h)
	}
	if !strings.EqualFold(path, dir) {
		pins.close()
		return nil, errInvalidResult
	}
	return pins, nil
}

func resultDPAPI(data []byte, decrypt bool) ([]byte, error) {
	if len(data) == 0 || len(data) > maxResultSize {
		return nil, errInvalidResult
	}
	input := windows.DataBlob{Size: uint32(len(data)), Data: &data[0]}
	var output windows.DataBlob
	var err error
	if decrypt {
		err = windows.CryptUnprotectData(&input, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &output)
	} else {
		err = windows.CryptProtectData(&input, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &output)
	}
	if err != nil {
		return nil, errInvalidResult
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(output.Data)))
	raw := unsafe.Slice(output.Data, output.Size)
	defer clear(raw)
	if len(raw) == 0 || len(raw) > maxResultSize {
		return nil, errInvalidResult
	}
	return slices.Clone(raw), nil
}

func validResult(r ResultRecord) bool {
	if r.SchemaVersion != 1 || !validHex(r.TransactionID, 16) || !validHex(r.ReleaseID, 32) ||
		len(r.TargetVersion) > 128 || !releaseVersion.MatchString(r.TargetVersion) ||
		r.CompletedAt.IsZero() || r.CompletedAt.Location() != time.UTC {
		return false
	}
	switch r.Phase {
	case "preparing", "commit_pending", "committed", "retired", "login_pending":
		return r.Outcome == "unknown" && r.SetupExitCode == nil && !r.RebootRequired && !r.WorkerReady && !r.ServiceRestored
	case "install_done":
		if r.RebootRequired != (r.SetupExitCode != nil && *r.SetupExitCode == 3010) {
			return false
		}
		switch r.Outcome {
		case "unknown":
			return r.SetupExitCode == nil
		case "setup_failed":
			return r.SetupExitCode == nil || (*r.SetupExitCode != 0 && *r.SetupExitCode != 3010)
		case "recovery_failed":
			return r.SetupExitCode != nil && (*r.SetupExitCode == 0 || *r.SetupExitCode == 3010)
		case "installed", "reboot_required":
			return r.SetupExitCode != nil && (*r.SetupExitCode == 0 || *r.SetupExitCode == 3010) &&
				r.RebootRequired == (r.Outcome == "reboot_required") && r.ServiceRestored && (!r.ServiceRequired || r.WorkerReady)
		}
	}
	return false
}

// The elevated process releases its gates before service recovery. Keep a
// separate lifetime marker until user-watch has published its final result.
// The kernel releases it even if the watcher exits unexpectedly.
func lockResultOwner(id string) (func(), error) {
	if !validHex(id, 16) {
		return nil, errInvalidResult
	}
	name, err := windows.UTF16PtrFromString(`Global\LandRemote-UpdateResult-` + id)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateMutex(nil, false, name)
	if err != nil {
		if h != 0 {
			windows.CloseHandle(h)
		}
		return nil, err
	}
	return func() { windows.CloseHandle(h) }, nil
}

// ResolveResult may only downgrade an abandoned transaction to unknown, or
// retire its cache pin. Callers hold LockResultRecovery. Re-read under the
// writer lock so a concurrent final result can never be replaced. Preserve
// the original timestamp so old transactions cannot hide more recent ones.
func ResolveResult(r ResultRecord, retire bool) (ResultRecord, error) {
	if !validResult(r) || r.Outcome != "unknown" || r.Phase == "retired" {
		return r, errInvalidResult
	}
	path, err := ResultPath(r.TransactionID)
	if err != nil {
		return r, err
	}
	release, err := lockResultOwner(r.TransactionID)
	if err != nil {
		return r, err
	}
	defer release()
	pins, err := pinResults(filepath.Dir(path), false)
	if err != nil {
		return r, err
	}
	defer pins.close()
	current, err := readResult(path)
	if err != nil {
		return r, err
	}
	if current != r {
		return r, errInvalidResult
	}
	next := r
	next.Phase = "install_done"
	if retire {
		next.Phase = "retired"
		next.ServiceRestored, next.WorkerReady = false, false
	}
	if err := writeResult(path, next); err != nil {
		return r, err
	}
	return next, nil
}

// Only user-watch publishes Setup results. The elevated process may run as
// a completely different account and never writes here.
func persistResult(req TransactionRequest, phase string, result InstallResult) error {
	if req.ProtocolVersion != ProtocolVersionV2 {
		return nil
	}
	path, err := ResultPath(req.TransactionID)
	if err != nil || path != req.ResultPath {
		return errInvalidResult
	}
	r := ResultRecord{
		SchemaVersion: 1, TransactionID: req.TransactionID, ReleaseID: req.ReleaseID,
		TargetVersion: req.TargetVersion, Phase: phase, Outcome: result.Outcome,
		SetupExitCode: result.ExitCode, RebootRequired: result.RebootRequired,
		ServiceRequired: result.ServiceRequired, ServiceRestored: result.ServiceRestored,
		WorkerReady: result.WorkerReady, CompletedAt: time.Now().UTC(),
	}
	pins, err := pinResults(filepath.Dir(path), true)
	if err != nil {
		return err
	}
	defer pins.close()
	return writeResult(path, r)
}

// The caller pins the complete results directory chain through publication.
func writeResult(path string, r ResultRecord) error {
	if !validResult(r) {
		return errInvalidResult
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	sealed, err := resultDPAPI(raw, false)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".result-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(sealed)
	if err = errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	src, err := windows.UTF16PtrFromString(tmp.Name())
	if err != nil {
		return err
	}
	dst, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	flags := uint32(windows.MOVEFILE_WRITE_THROUGH)
	if r.Phase != "preparing" {
		flags |= windows.MOVEFILE_REPLACE_EXISTING
	}
	return windows.MoveFileEx(src, dst, flags)
}

func discardPreparing(req TransactionRequest) error {
	if req.ProtocolVersion != ProtocolVersionV2 {
		return nil
	}
	path, err := ResultPath(req.TransactionID)
	if err != nil || path != req.ResultPath {
		return errInvalidResult
	}
	pins, err := pinResults(filepath.Dir(path), false)
	if err != nil {
		return err
	}
	defer pins.close()
	return os.Remove(path)
}

func readResult(path string) (ResultRecord, error) {
	var r ResultRecord
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return r, err
	}
	// A concurrent publisher may atomically replace this file while our
	// handle refers to the previous complete record.
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_DELETE|windows.FILE_SHARE_READ, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return r, err
	}
	f := os.NewFile(uintptr(h), path)
	defer f.Close()
	var info windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(h, &info) != nil || info.NumberOfLinks != 1 ||
		info.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 ||
		info.FileSizeHigh != 0 || info.FileSizeLow > maxResultSize {
		return r, errInvalidResult
	}
	data, err := io.ReadAll(io.LimitReader(f, maxResultSize+1))
	if err != nil {
		return r, err
	}
	raw, err := resultDPAPI(data, true)
	if err != nil {
		return r, err
	}
	if json.Unmarshal(raw, &r) != nil || !validResult(r) || filepath.Base(path) != r.TransactionID+".bin" {
		return ResultRecord{}, errInvalidResult
	}
	// Only the writer's exact schema is accepted. This rejects duplicate,
	// omitted, case-folded and extra keys, trailing data and null booleans.
	canonical, err := json.Marshal(r)
	if err != nil || !bytes.Equal(raw, canonical) {
		return ResultRecord{}, errInvalidResult
	}
	return r, nil
}

func readResults(dir string) ([]ResultRecord, error) {
	pins, err := pinResults(dir, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer pins.close()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var records []ResultRecord
	var invalid error
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".bin") {
			continue
		}
		r, err := readResult(filepath.Join(dir, e.Name()))
		if errors.Is(err, os.ErrNotExist) {
			continue // pre-commit abort
		}
		if err != nil {
			invalid = errInvalidResult
			continue
		}
		records = append(records, r)
	}
	slices.SortFunc(records, func(a, b ResultRecord) int { return b.CompletedAt.Compare(a.CompletedAt) })
	return records, invalid
}
