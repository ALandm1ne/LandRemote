package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/winmanage"
	"landremote/internal/winsecurestore"
	"landremote/internal/winservice"
)

const (
	audioDirectory      = "LandRemoteService/audio"
	audioFloorName      = "policy-floor.json"
	maxAudioPolicyBytes = 4096
)

// JSON v2 rejects duplicate decoded names, malformed UTF-8, unknown names
// (including case aliases) and trailing values. A lossless round trip also
// requires every field, including zero and false, and distinguishes null.
func decodeAudioRecord(raw []byte, dst any) error {
	if len(raw) == 0 || len(raw) > maxAudioPolicyBytes ||
		json.Unmarshal(raw, dst, json.RejectUnknownMembers(true)) != nil {
		return managedstate.ErrInvalid
	}
	encoded, err := json.Marshal(dst)
	if err != nil {
		return managedstate.ErrInvalid
	}
	order := jsontext.ReorderRawObjects(true)
	a, err := jsontext.AppendFormat(nil, raw, order)
	if err != nil {
		return managedstate.ErrInvalid
	}
	b, err := jsontext.AppendFormat(nil, encoded, order)
	if err != nil || !bytes.Equal(a, b) {
		return managedstate.ErrInvalid
	}
	return nil
}

func parseHostAudioPolicy(data []byte) (hostAudioPolicyRecord, error) {
	var r hostAudioPolicyRecord
	if err := decodeAudioRecord(data, &r); err != nil {
		return hostAudioPolicyRecord{}, err
	}
	if r.Version > 1 {
		return hostAudioPolicyRecord{}, managedstate.ErrUpgrade
	}
	n, err := strconv.ParseUint(r.Generation, 10, 64)
	if err != nil || n == 0 || strconv.FormatUint(n, 10) != r.Generation || r.Version != 1 || r.AllowLANPCM ||
		!((r.Mode == "off" || r.Mode == "endpoint") && r.CrossDeviceConsentVersion == 0 ||
			r.Mode == "process" && r.CrossDeviceConsentVersion == 1) {
		return hostAudioPolicyRecord{}, managedstate.ErrInvalid
	}
	return r, nil
}

// A machine-wide sequence fences every login. A record from a previous
// login must never become current because another user completed a stop.
type hostAudioFloor struct {
	Version               int    `json:"version"`
	InstallationID        string `json:"installationID"`
	MigrationDone         bool   `json:"migrationDone"`
	Dirty                 bool   `json:"dirty"`
	MinimumHostCapability int    `json:"minimumHostCapability"`
	Generation            uint64 `json:"generation,string"`
	Transaction           string `json:"transaction"`
	PolicyDigest          string `json:"policyDigest"`
}

type audioFiles interface {
	read(leaf string) ([]byte, error)
	publish(leaf string, raw []byte) error
}

type audioDB struct {
	install string
	files   audioFiles
}

func (db audioDB) floor() (hostAudioFloor, error) {
	raw, err := db.files.read(audioFloorName)
	if errors.Is(err, fs.ErrNotExist) {
		return hostAudioFloor{Version: 1, InstallationID: db.install}, nil
	}
	var f hostAudioFloor
	if err != nil || decodeAudioRecord(raw, &f) != nil || f.Version != 1 || f.InstallationID != db.install ||
		!f.MigrationDone || f.MinimumHostCapability != 1 {
		return hostAudioFloor{}, managedstate.ErrRecovery
	}
	switch f.Transaction {
	case "committed":
		if f.Generation == 0 && (f.Dirty || f.PolicyDigest != "") ||
			f.Generation != 0 && !cacheHex(f.PolicyDigest, 2*sha256.Size) {
			return hostAudioFloor{}, managedstate.ErrRecovery
		}
	case "writing", "migrating":
		if !f.Dirty || f.PolicyDigest != "" || (f.Transaction == "migrating") != (f.Generation == 0) {
			return hostAudioFloor{}, managedstate.ErrRecovery
		}
	default:
		return hostAudioFloor{}, managedstate.ErrRecovery
	}
	return f, nil
}

func (db audioDB) saveFloor(f hostAudioFloor) error {
	raw, err := json.Marshal(f)
	if err != nil {
		return err
	}
	return db.files.publish(audioFloorName, raw)
}

// sid always comes from the verified service-side console observation.
func audioUserLeaf(sid string) (string, error) {
	if len(sid) > 184 || !strings.HasPrefix(sid, "S-1-") {
		return "", winsecurestore.ErrUntrusted
	}
	user, err := windows.StringToSid(sid)
	if err != nil || !user.IsValid() || user.String() != sid {
		return "", winsecurestore.ErrUntrusted
	}
	return sid + ".json", nil
}

func audioPolicyDigest(leaf string, raw []byte) string {
	hash := sha256.New()
	hash.Write([]byte(leaf))
	hash.Write(raw)
	return hex.EncodeToString(hash.Sum(nil))
}

func (db audioDB) current(leaf string, f hostAudioFloor) (hostAudioPolicyRecord, error) {
	off := hostAudioPolicyRecord{Version: 1, Generation: strconv.FormatUint(f.Generation, 10), Mode: "off"}
	raw, err := db.files.read(leaf)
	if errors.Is(err, fs.ErrNotExist) {
		return off, nil
	}
	if err != nil {
		return off, err
	}
	// Always parse the destination, even during recovery. Never replace
	// a future schema, a malformed object or an unexpected newer record.
	r, err := parseHostAudioPolicy(raw)
	if err != nil {
		return off, err
	}
	generation, _ := strconv.ParseUint(r.Generation, 10, 64)
	if generation > f.Generation {
		return off, managedstate.ErrRecovery
	}
	if f.Transaction != "committed" || generation != f.Generation {
		return off, nil
	}
	if f.PolicyDigest != audioPolicyDigest(leaf, raw) {
		return off, managedstate.ErrRecovery
	}
	return r, nil
}

// The service is the sole writer. The B2 lock also serializes offline
// maintenance and preflight against the complete read/CAS/verify sequence.
type hostAudioStore struct {
	mu          sync.Mutex
	transaction func(func(audioDB) error) error
	canElevate  func() bool
}

func managedHostAudioStore(store *winsecurestore.Store, loc installationLocator) *hostAudioStore {
	return &hostAudioStore{
		transaction: func(run func(audioDB) error) error { return withAudioLock(store, run) },
		canElevate: func() bool {
			// Maintenance can always finish a restriction. An elevation
			// additionally requires the same live installation and rollback.
			current, err := audioInstallationLocator()
			return err == nil && current == loc && current.State == "active" &&
				current.ID == store.Binding().InstallationID && hostAudioBaselineReady(current)
		},
	}
}

func (s *hostAudioStore) read(sid string) (hostAudioPolicyRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := hostAudioPolicyRecord{Version: 1, Generation: "0", Mode: "off"}
	leaf, err := audioUserLeaf(sid)
	if err != nil {
		return r, true, err
	}
	var dirty bool
	err = s.transaction(func(db audioDB) error {
		f, err := db.floor()
		if err != nil {
			return err
		}
		dirty = f.Dirty
		r, err = db.current(leaf, f)
		return err
	})
	if err != nil {
		r.Mode, r.CrossDeviceConsentVersion = "off", 0
	}
	return r, dirty || err != nil, err
}

// An off write is admitted only after the caller has the native-close
// and in-flight commit receipts. No failure path rolls the floor back.
func (s *hostAudioStore) write(sid, expected string, r hostAudioPolicyRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	leaf, err := audioUserLeaf(sid)
	if err != nil {
		return err
	}
	return s.transaction(func(db audioDB) error {
		f, err := db.floor()
		if err != nil {
			return err
		}
		if _, err := db.current(leaf, f); err != nil {
			return err
		}
		if expected != strconv.FormatUint(f.Generation, 10) {
			return managedstate.ErrConflict
		}
		if r.Mode != "off" && (s.canElevate == nil || !s.canElevate()) {
			return managedstate.ErrRecovery
		}
		return db.commit(f, leaf, r)
	})
}

func (db audioDB) commit(f hostAudioFloor, leaf string, r hostAudioPolicyRecord) error {
	if f.Generation == ^uint64(0) || r.Generation != strconv.FormatUint(f.Generation+1, 10) {
		return managedstate.ErrConflict
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if _, err := parseHostAudioPolicy(raw); err != nil {
		return err
	}
	f.Generation++
	f.MigrationDone, f.Dirty, f.MinimumHostCapability = true, true, 1
	f.Transaction, f.PolicyDigest = "writing", ""
	if err := db.saveFloor(f); err != nil {
		return err
	}
	if err := db.files.publish(leaf, raw); err != nil {
		return err
	}
	f.Transaction, f.PolicyDigest = "committed", audioPolicyDigest(leaf, raw)
	f.Dirty = r.Mode != "off"
	return db.saveFloor(f)
}

// Only the protected installer transaction can attest a previous managed
// entitlement. A version, a default, a missing preference and a service
// installation by themselves prove nothing.
type legacyAudioProof struct {
	InstallationID, TransactionID, ApprovalID, SourceDigest string
	UserSID, LogonSID                                       string
	SessionID                                               uint32
	AuthID                                                  uint64
	ManagedEndpointEnabled, InheritedEndpointVerified       bool
}

func (p legacyAudioProof) eligible(current managedstate.CurrentGeneration, r managedstate.MigrationRecord, u winmanage.ConsoleUser) bool {
	return r.Phase == managedstate.Completed && r.FailureCode == "" && r.Candidate == 1 && current.Generation == 1 &&
		r.PreviousService.Installed && r.PreviousService.StartType != "disabled" && r.PreviousService.AccountClass == "LocalSystem" &&
		p.InstallationID == current.InstallationID && p.TransactionID == current.TransactionID &&
		r.InstallationID == p.InstallationID && r.TransactionID == p.TransactionID && r.ManifestSHA256 == current.ManifestSHA256 &&
		p.SourceDigest == r.SourceDigest && p.ApprovalID == r.ApprovalID && p.ManagedEndpointEnabled &&
		(r.SourceFormat == "v0.2.0" || r.SourceFormat == "v0.2.1" && p.InheritedEndpointVerified) &&
		!u.Locked && !u.Switching && p.UserSID == u.UserSID && p.LogonSID == u.LogonSID && p.LogonSID != "" &&
		p.SessionID == u.SessionID && p.SessionID != 0 && p.AuthID == u.AuthID && p.AuthID != 0
}

func legacyAudioOwner(store *winsecurestore.Store, current managedstate.CurrentGeneration) winmanage.ConsoleUser {
	if store.Binding().Origin != "legacy-import" || !currentMatches(store, current) {
		return winmanage.ConsoleUser{}
	}
	r, err := managedstate.ReadRecord(store, current.TransactionID, current.InstallationID)
	if err != nil {
		return winmanage.ConsoleUser{}
	}
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, installKey+`\Private`, registry.READ|registry.WOW64_64KEY)
	if err != nil {
		return winmanage.ConsoleUser{}
	}
	defer k.Close()
	var proof legacyAudioProof
	if !protectedInstallKey(k, true) || readAnchorValue(k, "HostAudioUpgrade", &proof) != nil {
		return winmanage.ConsoleUser{}
	}
	user, err := winservice.ActiveConsoleUser()
	if err != nil || !proof.eligible(current, r, user) {
		return winmanage.ConsoleUser{}
	}
	return user
}

// A migrated entitlement stays Dirty even before dispatch. Only the
// supervisor that completed the upgrade may arm it, once, for that exact
// login. A worker restart or an interrupted arm cannot recover the receipt.
var pendingHostAudioMigration atomic.Pointer[winmanage.ConsoleUser]

func consumeHostAudioMigration(user winmanage.ConsoleUser, r hostAudioPolicyRecord) bool {
	owner := pendingHostAudioMigration.Swap(nil)
	return owner != nil && *owner == user && r == (hostAudioPolicyRecord{Version: 1, Generation: "1", Mode: "endpoint"})
}

func migrateManagedHostAudio(store *winsecurestore.Store, current managedstate.CurrentGeneration) error {
	pendingHostAudioMigration.Store(nil)
	var owner winmanage.ConsoleUser
	err := withAudioLock(store, func(db audioDB) error {
		return db.migrate(func() string {
			owner = legacyAudioOwner(store, current)
			return owner.UserSID
		})
	})
	if err == nil && owner.UserSID != "" {
		pendingHostAudioMigration.Store(&owner)
	}
	return err
}

func (db audioDB) migrate(owner func() string) error {
	f, err := db.floor()
	if err != nil || f.MigrationDone {
		return err
	}
	// The attempt is consumed *before* observing the console. Any crash,
	// absent login or incomplete evidence requires fresh local consent.
	f.Transaction, f.MigrationDone, f.Dirty, f.MinimumHostCapability = "migrating", true, true, 1
	if err := db.saveFloor(f); err != nil {
		return err
	}
	sid := owner()
	if sid == "" {
		f.Transaction, f.Dirty = "committed", false
		return db.saveFloor(f)
	}
	leaf, err := audioUserLeaf(sid)
	if err != nil {
		return err
	}
	if _, err := db.current(leaf, f); err != nil {
		return err
	}
	return db.commit(f, leaf, hostAudioPolicyRecord{Version: 1, Generation: "1", Mode: "endpoint"})
}

var errAudioUnmanaged = errors.New("no managed audio installation")

func minimumHostAudioCapability() (int, error) {
	var floor int
	err := withManagedAudioStore(func(db audioDB) error {
		f, err := db.floor()
		floor = f.MinimumHostCapability
		return err
	})
	if errors.Is(err, errAudioUnmanaged) {
		return 0, nil
	}
	return floor, err
}

func audioInstallationLocator() (installationLocator, error) {
	var loc installationLocator
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, installKey, registry.READ|registry.WOW64_64KEY)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		// A removed anchor must not make an existing deployment eligible
		// for a legacy rollback.
		base, e := windows.KnownFolderPath(windows.FOLDERID_ProgramData, windows.KF_FLAG_DONT_VERIFY)
		if e != nil {
			return loc, e
		}
		if _, e := os.Lstat(filepath.Join(base, "LandRemoteService")); errors.Is(e, fs.ErrNotExist) {
			return loc, errAudioUnmanaged
		}
		return loc, managedstate.ErrRecovery
	}
	if err != nil {
		return loc, err
	}
	defer k.Close()
	if !protectedInstallKey(k, false) || readAnchorValue(k, "Locator", &loc) != nil ||
		!manageipc.ValidID(loc.ID) || loc.MinimumReader != managedstate.MinimumReader ||
		(loc.State != "active" && loc.State != "maintenance") {
		return loc, managedstate.ErrRecovery
	}
	return loc, nil
}

func withManagedAudioStore(run func(audioDB) error) (err error) {
	loc, err := audioInstallationLocator()
	if err != nil {
		return err
	}
	store, err := openMachineStore(loc)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	return withAudioLock(store, run)
}

func withAudioLock(store *winsecurestore.Store, run func(audioDB) error) (err error) {
	// The B2 installation binds the lock's file identity and enforces
	// MachineLockDACL D:P(A;;FA;;;SY)(A;;FA;;;BA), including on reopen.
	lock, err := store.Exclusive(winsecurestore.AudioPolicyLock)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	b := store.Binding()
	base, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, windows.KF_FLAG_DONT_VERIFY)
	if err != nil {
		return err
	}
	dir, err := bindAudioDirectory(filepath.Join(base, audioDirectory), b.Objects[audioDirectory].File)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, dir.close()) }()
	return run(audioDB{install: b.InstallationID, files: dir})
}

// B2 retains every ancestor. Rebind the final directory by file ID and
// resolve all further components relative to non-deletable handles.
type protectedAudioDirectory struct {
	root, users windows.Handle
	id          winsecurestore.FileIdentity
}

func (d *protectedAudioDirectory) close() error {
	var err error
	if d.users != 0 {
		err = windows.CloseHandle(d.users)
	}
	return errors.Join(err, windows.CloseHandle(d.root))
}

func bindAudioDirectory(path string, id winsecurestore.FileIdentity) (*protectedAudioDirectory, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	root, err := windows.CreateFile(name, windows.FILE_GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return nil, err
	}
	d := &protectedAudioDirectory{root: root, id: id}
	if _, err := d.verify(root, true); err != nil {
		return nil, errors.Join(err, d.close())
	}
	d.users, err = d.child(d.root, "users", true, false)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, errors.Join(err, d.close())
	}
	return d, nil
}

func (d *protectedAudioDirectory) verify(h windows.Handle, directory bool) (winsecurestore.FileIdentity, error) {
	var zero winsecurestore.FileIdentity
	var info windows.ByHandleFileInformation
	kind, err := windows.GetFileType(h)
	if err != nil || kind != windows.FILE_TYPE_DISK || windows.GetFileInformationByHandle(h, &info) != nil ||
		info.NumberOfLinks != 1 || info.FileIndexHigh|info.FileIndexLow == 0 ||
		info.VolumeSerialNumber != d.id.VolumeSerialNumber ||
		info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DEVICE) != 0 ||
		(info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) != directory {
		return zero, winsecurestore.ErrUntrusted
	}
	id := winsecurestore.FileIdentity{VolumeSerialNumber: info.VolumeSerialNumber, FileIndexHigh: info.FileIndexHigh, FileIndexLow: info.FileIndexLow}
	if h == d.root && id != d.id {
		return zero, winsecurestore.ErrUntrusted
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil || !audioDescriptorValid(sd, directory) {
		return zero, winsecurestore.ErrUntrusted
	}
	return id, nil
}

func audioDescriptorValid(sd *windows.SECURITY_DESCRIPTOR, directory bool) bool {
	if sd == nil || !sd.IsValid() {
		return false
	}
	const required = windows.SE_DACL_PRESENT | windows.SE_DACL_PROTECTED
	control, _, err := sd.Control()
	want := winsecurestore.MachineFileSDDL
	if directory {
		want = winsecurestore.DirectorySDDL
	}
	return err == nil && control&required == required && control&windows.SE_DACL_DEFAULTED == 0 && sd.String() == want
}

func (d *protectedAudioDirectory) child(parent windows.Handle, leaf string, directory, create bool) (windows.Handle, error) {
	if parent == 0 || !filepath.IsLocal(leaf) || strings.ContainsAny(leaf, `\/:`) {
		return 0, winsecurestore.ErrUntrusted
	}
	name, err := windows.NewNTUnicodeString(leaf)
	if err != nil {
		return 0, err
	}
	oa := windows.OBJECT_ATTRIBUTES{RootDirectory: parent, ObjectName: name,
		Attributes: windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE}
	oa.Length = uint32(unsafe.Sizeof(oa))
	access, disposition := uint32(windows.FILE_GENERIC_READ), uint32(windows.FILE_OPEN)
	options := uint32(windows.FILE_OPEN_REPARSE_POINT | windows.FILE_SYNCHRONOUS_IO_NONALERT)
	var share uint32
	sddl := winsecurestore.MachineFileSDDL
	if directory {
		options |= windows.FILE_DIRECTORY_FILE
		share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE
		sddl = winsecurestore.DirectorySDDL
	} else {
		options |= windows.FILE_NON_DIRECTORY_FILE
		if create {
			access |= windows.FILE_GENERIC_WRITE | windows.DELETE
			options |= windows.FILE_WRITE_THROUGH
		}
	}
	if create {
		disposition = windows.FILE_CREATE
		oa.SecurityDescriptor, err = windows.SecurityDescriptorFromString(sddl)
		if err != nil {
			return 0, err
		}
	}
	var h windows.Handle
	var status windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(&h, access, &oa, &status, nil, 0, share, disposition, options, 0, 0)
	if err != nil {
		if code, ok := err.(windows.NTStatus); ok {
			err = code.Errno()
		}
		return 0, err
	}
	if _, err := d.verify(h, directory); err != nil {
		return 0, errors.Join(err, windows.CloseHandle(h))
	}
	return h, nil
}

func (d *protectedAudioDirectory) read(leaf string) ([]byte, error) {
	parent := d.users
	if leaf == audioFloorName {
		parent = d.root
	} else if parent == 0 {
		return nil, fs.ErrNotExist
	}
	raw, _, err := d.readFile(parent, leaf)
	if leaf == audioFloorName && (d.users != 0 && errors.Is(err, fs.ErrNotExist) || d.users == 0 && err == nil) {
		// The first write creates users before the floor. An interrupted
		// bootstrap or a deleted floor cannot be mistaken for a fresh store.
		return nil, managedstate.ErrRecovery
	}
	return raw, err
}

func (d *protectedAudioDirectory) readFile(parent windows.Handle, leaf string) ([]byte, winsecurestore.FileIdentity, error) {
	h, err := d.child(parent, leaf, false, false)
	if err != nil {
		return nil, winsecurestore.FileIdentity{}, err
	}
	var raw [maxAudioPolicyBytes + 1]byte
	var n uint32
	err = windows.ReadFile(h, raw[:], &n, nil)
	id, check := d.verify(h, false)
	if err := errors.Join(err, check, windows.CloseHandle(h)); err != nil {
		return nil, id, err
	}
	if n == 0 || n > maxAudioPolicyBytes {
		return nil, id, managedstate.ErrInvalid
	}
	return raw[:n], id, nil
}

func (d *protectedAudioDirectory) publish(leaf string, raw []byte) (err error) {
	parent := d.root
	if d.users == 0 {
		d.users, err = d.child(d.root, "users", true, true)
		if err != nil {
			return err
		}
	}
	if leaf != audioFloorName {
		parent = d.users
	}
	if len(raw) == 0 || len(raw) > maxAudioPolicyBytes || !filepath.IsLocal(leaf) || strings.ContainsAny(leaf, `\/:`) {
		return managedstate.ErrInvalid
	}
	name, err := windows.UTF16FromString(leaf)
	if err != nil || len(name) > 256 {
		return managedstate.ErrInvalid
	}
	h, err := d.child(parent, "staging-"+manageipc.NewID(), false, true)
	if err != nil {
		return err
	}
	renamed := false
	defer func() {
		if !renamed {
			dispose := byte(1)
			err = errors.Join(err, windows.SetFileInformationByHandle(h, windows.FileDispositionInfo, &dispose, 1))
		}
		if h != 0 {
			err = errors.Join(err, windows.CloseHandle(h))
		}
	}()
	var n uint32
	if err := windows.WriteFile(h, raw, &n, nil); err != nil {
		return err
	}
	if int(n) != len(raw) {
		return io.ErrShortWrite
	}
	if err := windows.FlushFileBuffers(h); err != nil {
		return err
	}
	if _, err := d.verify(parent, true); err != nil {
		return err
	}
	var rename struct {
		replace uint32
		parent  windows.Handle
		size    uint32
		name    [256]uint16
	}
	rename.replace, rename.parent = windows.FILE_RENAME_REPLACE_IF_EXISTS, parent
	rename.size = uint32(2 * copy(rename.name[:], name[:len(name)-1]))
	var status windows.IO_STATUS_BLOCK
	if err := windows.NtSetInformationFile(h, &status, (*byte)(unsafe.Pointer(&rename)),
		uint32(unsafe.Offsetof(rename.name))+rename.size, windows.FileRenameInformation); err != nil {
		return err
	}
	renamed = true
	id, err := d.verify(h, false)
	err = errors.Join(err, windows.FlushFileBuffers(h), windows.CloseHandle(h))
	h = 0
	if err != nil {
		return err
	}
	got, actual, err := d.readFile(parent, leaf)
	if err != nil || actual != id || !bytes.Equal(got, raw) {
		return errors.Join(managedstate.ErrRecovery, err)
	}
	return nil
}
