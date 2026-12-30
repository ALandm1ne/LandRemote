package winupdate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/releasesig"
	"landremote/internal/winsecurestore"
)

const (
	serviceDirSDDL  = "O:SYG:SYD:P(A;OICI;FA;;;SY)"
	serviceFileSDDL = "O:SYG:SYD:P(A;;FA;;;SY)"
)

// SYSTEM alone may access the operation and its contents, even though the
// parent B2 store is accessible to elevated maintenance administrators.
func systemObject(h windows.Handle, dir bool) bool {
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.GROUP_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil || !sd.IsValid() {
		return false
	}
	want := serviceFileSDDL
	if dir {
		want = serviceDirSDDL
	}
	return sd.String() == want
}

func ntfs(h windows.Handle) bool {
	var fs [32]uint16
	var flags uint32
	return windows.GetVolumeInformationByHandle(h, nil, 0, nil, nil, &flags, &fs[0], uint32(len(fs))) == nil && windows.UTF16ToString(fs[:]) == "NTFS" && flags&windows.FILE_PERSISTENT_ACLS != 0
}

// On NTFS the full file ID is stable for the lifetime of the pin. Compare
// both the directory-relative and actual CreateProcess path before use.
type stageIdentity struct {
	Volume uint64
	ID     [16]byte
}

func serviceIdentity(h windows.Handle) (stageIdentity, error) {
	if _, err := identifyFile(h); err != nil {
		return stageIdentity{}, err
	}
	return fullFileID(h)
}

func fullFileID(h windows.Handle) (stageIdentity, error) {
	var id stageIdentity
	if err := windows.GetFileInformationByHandleEx(h, windows.FileIdInfo, (*byte)(unsafe.Pointer(&id)), uint32(unsafe.Sizeof(id))); err != nil || id.ID == [16]byte{} {
		return id, managedstate.ErrRecovery
	}
	return id, nil
}

func confirmSetupImage(process windows.Handle, pinned *os.File) error {
	var name [32768]uint16
	size := uint32(len(name))
	if err := windows.QueryFullProcessImageName(process, 0, &name[0], &size); err != nil {
		return err
	}
	image, err := stageOpenSource(windows.UTF16ToString(name[:size]))
	if err != nil {
		return err
	}
	defer image.Close()
	a, first := serviceIdentity(windows.Handle(pinned.Fd()))
	b, second := serviceIdentity(windows.Handle(image.Fd()))
	if first != nil || second != nil || a != b || !systemObject(windows.Handle(image.Fd()), false) {
		return managedstate.ErrRecovery
	}
	return nil
}

type serviceStage struct {
	dir     string
	pins    stagePins
	files   map[string]*os.File
	created map[string]stageIdentity
	discard bool
}

func openServiceStage(store *winsecurestore.Store, op string, create bool) (*serviceStage, error) {
	if !manageipc.ValidID(op) {
		return nil, managedstate.ErrRecovery
	}
	base, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, windows.KF_FLAG_DONT_VERIFY)
	if err != nil {
		return nil, err
	}
	const root = "LandRemoteService/updates"
	dir := filepath.Join(base, root)
	pins, err := stagePinDirectory(dir)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			pins.close()
		}
	}()
	expected := store.Binding().Objects[root]
	var info windows.ByHandleFileInformation
	if expected.Kind != winsecurestore.Directory || windows.GetFileInformationByHandle(pins.last(), &info) != nil ||
		info.VolumeSerialNumber != expected.File.VolumeSerialNumber || info.FileIndexHigh != expected.File.FileIndexHigh ||
		info.FileIndexLow != expected.File.FileIndexLow || !ntfs(pins.last()) {
		return nil, managedstate.ErrRecovery
	}
	var sd *windows.SECURITY_DESCRIPTOR
	if create {
		sd, err = windows.SecurityDescriptorFromString(serviceDirSDDL)
		if err != nil {
			return nil, err
		}
	}
	h, err := stageOpen(pins.last(), op, windows.FILE_DIRECTORY_FILE, windows.FILE_GENERIC_READ, sd)
	if err != nil {
		return nil, err
	}
	pins = append(pins, h)
	if !systemObject(h, true) {
		return nil, managedstate.ErrRecovery
	}
	ok = true
	return &serviceStage{dir: filepath.Join(dir, op), pins: pins, files: make(map[string]*os.File), created: make(map[string]stageIdentity)}, nil
}

// Open for deletion relative to the pinned parent and check the full identity
// again on that handle. Never recurse over Setup's working directory.
func removeStageObject(parent windows.Handle, name string, id stageIdentity, dir bool) error {
	kind := uint32(windows.FILE_NON_DIRECTORY_FILE)
	if dir {
		kind = windows.FILE_DIRECTORY_FILE
	}
	h, err := stageOpen(parent, name, kind, windows.FILE_GENERIC_READ|windows.DELETE, nil)
	if errors.Is(err, windows.STATUS_OBJECT_NAME_NOT_FOUND) {
		return nil
	}
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	actual, err := fullFileID(h)
	if !dir {
		actual, err = serviceIdentity(h)
	}
	if err != nil || actual != id || !systemObject(h, dir) {
		return managedstate.ErrRecovery
	}
	remove := byte(1)
	return windows.SetFileInformationByHandle(h, windows.FileDispositionInfo, &remove, 1)
}

func (s *serviceStage) close(remove bool) error {
	var err error
	for name, f := range s.files {
		if s.discard && name != recoveryImage {
			id, e := serviceIdentity(windows.Handle(f.Fd()))
			if e == nil {
				s.created[name] = id
			}
		}
		err = errors.Join(err, f.Close())
	}
	if remove || s.discard {
		for name, id := range s.created {
			err = errors.Join(err, removeStageObject(s.pins.last(), name, id, false))
		}
	}
	if remove {
		dirID, e := fullFileID(s.pins.last())
		windows.CloseHandle(s.pins.last())
		s.pins = s.pins[:len(s.pins)-1]
		if e == nil {
			err = errors.Join(err, removeStageObject(s.pins.last(), filepath.Base(s.dir), dirID, true))
		}
	}
	s.pins.close()
	return err
}

type contextReader struct {
	context.Context
	io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func (s *serviceStage) write(ctx context.Context, name string, src io.Reader, size int64) error {
	if src == nil || size < 0 || size > releasesig.MaxB2InstallerSize {
		return errServiceRelease
	}
	sd, err := windows.SecurityDescriptorFromString(serviceFileSDDL)
	if err != nil {
		return err
	}
	h, err := stageOpen(s.pins.last(), name, windows.FILE_NON_DIRECTORY_FILE, windows.FILE_GENERIC_WRITE|windows.FILE_READ_ATTRIBUTES, sd)
	if err != nil {
		return err
	}
	path := filepath.Join(s.dir, name)
	f := os.NewFile(uintptr(h), path)
	id, err := serviceIdentity(h)
	if err != nil || !systemObject(h, false) {
		return errors.Join(managedstate.ErrRecovery, f.Close())
	}
	s.created[name] = id
	written, err := io.Copy(f, io.LimitReader(contextReader{ctx, src}, size+1))
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if written != size {
		return errServiceRelease
	}
	return nil
}

func (s *serviceStage) pin(name string) (*os.File, error) {
	if f := s.files[name]; f != nil {
		return f, nil
	}
	h, err := stageOpen(s.pins.last(), name, windows.FILE_NON_DIRECTORY_FILE, windows.FILE_GENERIC_READ, nil)
	if err != nil {
		return nil, err
	}
	id, err := serviceIdentity(h)
	want, created := s.created[name]
	if err != nil || created && id != want || !systemObject(h, false) {
		windows.CloseHandle(h)
		return nil, managedstate.ErrRecovery
	}
	f := os.NewFile(uintptr(h), filepath.Join(s.dir, name))
	s.files[name] = f
	return f, nil
}

func (s *serviceStage) checkPath(name string) error {
	f, err := s.pin(name)
	if err != nil {
		return err
	}
	path, err := stageOpenSource(f.Name())
	if err != nil {
		return err
	}
	defer path.Close()
	a, err := serviceIdentity(windows.Handle(f.Fd()))
	b, other := serviceIdentity(windows.Handle(path.Fd()))
	if err != nil || other != nil || a != b {
		return managedstate.ErrRecovery
	}
	return nil
}

func checkFileDigest(ctx context.Context, f *os.File, size int64, digest string) error {
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != size || size < 0 || size > releasesig.MaxB2InstallerSize {
		return errServiceRelease
	}
	hash := sha256.New()
	n, err := io.Copy(hash, contextReader{ctx, io.NewSectionReader(f, 0, size)})
	if err != nil {
		return err
	}
	if n != size || hex.EncodeToString(hash.Sum(nil)) != digest {
		return errServiceRelease
	}
	return nil
}

func materialNames(target string) []string {
	return []string{"SHA256SUMS.txt", "SHA256SUMS.txt.sig", releasesig.B2DescriptorName(target), ServiceInventoryName(target)}
}

func (s *serviceStage) loadEvidence(target string) (ServiceEvidence, error) {
	var e ServiceEvidence
	type item struct {
		limit int64
		data  *[]byte
	}
	items := []item{{releasesig.MaxB2SumsSize, &e.Sums}, {releasesig.MaxSignatureFileSize, &e.Signature}, {releasesig.MaxB2DescriptorSize, &e.Descriptor}, {MaxServiceInventorySize, &e.Inventory}}
	for i, name := range materialNames(target) {
		f, err := s.pin(name)
		if err != nil {
			return e, err
		}
		b, err := io.ReadAll(io.NewSectionReader(f, 0, items[i].limit+1))
		if err != nil || int64(len(b)) > items[i].limit {
			return e, errServiceRelease
		}
		*items[i].data = b
	}
	return e, nil
}

// Both manager and executor call this on their own handles. Nothing read
// from the catalog or IPC can relax the expected bytes on disk.
func (s *serviceStage) verify(ctx context.Context, running, target, candidateID string) (ServiceCandidate, error) {
	var empty ServiceCandidate
	if err := CheckServiceUpgrade(running, target); err != nil {
		return empty, err
	}
	e, err := s.loadEvidence(target)
	if err != nil {
		return empty, err
	}
	c, err := VerifyServiceRelease(running, target, e)
	if err != nil || c.CandidateID != candidateID {
		return empty, errServiceRelease
	}
	f, err := s.pin(c.Installer)
	if err != nil {
		return empty, err
	}
	if err = checkFileDigest(ctx, f, c.Size, c.SHA256); err != nil {
		return empty, err
	}
	if err = s.checkPath(c.Installer); err != nil {
		return empty, err
	}
	if err = checkServicePE(f, target); err != nil {
		return empty, err
	}
	return c, nil
}

func (s *serviceStage) stage(ctx context.Context, c ServiceCandidate, e ServiceEvidence, installer io.Reader, helper *os.File, entry inventoryFile) error {
	names := materialNames(c.Version)
	for i, data := range [][]byte{e.Sums, e.Signature, e.Descriptor, e.Inventory} {
		if err := s.write(ctx, names[i], bytes.NewReader(data), int64(len(data))); err != nil {
			return err
		}
	}
	if err := s.write(ctx, c.Installer, installer, c.Size); err != nil {
		return err
	}
	for _, role := range []string{applyImage, recoveryImage} {
		size := int64(*entry.Size)
		if err := s.write(ctx, role, io.NewSectionReader(helper, 0, size), size); err != nil {
			return err
		}
		f, err := s.pin(role)
		if err != nil {
			return err
		}
		if err = checkFileDigest(ctx, f, size, entry.SHA256); err != nil {
			return err
		}
		if err = s.checkPath(role); err != nil {
			return err
		}
	}
	return nil
}

// Do not execute the installer to inspect its identity. Bound all reads and
// ask Windows only for the data-file VERSIONINFO, never a LoadLibrary handle.
func checkServicePE(f *os.File, target string) error {
	version, err := stableParts(target)
	if err != nil {
		return err
	}
	var dos [64]byte
	if _, err = f.ReadAt(dos[:], 0); err != nil || string(dos[:2]) != "MZ" {
		return errServiceRelease
	}
	var pe [26]byte
	offset := int64(binary.LittleEndian.Uint32(dos[60:]))
	if offset < 64 || offset > 1<<20 {
		return errServiceRelease
	}
	if _, err = f.ReadAt(pe[:], offset); err != nil || string(pe[:4]) != "PE\x00\x00" ||
		binary.LittleEndian.Uint16(pe[4:]) != 0x14c || binary.LittleEndian.Uint16(pe[24:]) != 0x10b {
		return errServiceRelease
	}
	var zero windows.Handle
	n, err := windows.GetFileVersionInfoSize(f.Name(), &zero)
	if err != nil || n == 0 || n > 1<<20 {
		return errServiceRelease
	}
	data := make([]byte, n)
	buf := unsafe.Pointer(&data[0])
	if windows.GetFileVersionInfo(f.Name(), 0, n, buf) != nil {
		return errServiceRelease
	}
	inside := func(p unsafe.Pointer, size uintptr) bool {
		return p != nil && size <= uintptr(len(data)) && uintptr(p)-uintptr(buf) <= uintptr(len(data))-size
	}
	var v *windows.VS_FIXEDFILEINFO
	ms, ls := uint32(version[0])<<16|uint32(version[1]), uint32(version[2])<<16
	if windows.VerQueryValue(buf, "\\", unsafe.Pointer(&v), &n) != nil || uintptr(n) != unsafe.Sizeof(*v) || !inside(unsafe.Pointer(v), uintptr(n)) ||
		v.Signature != 0xfeef04bd || v.FileVersionMS != ms || v.FileVersionLS != ls || v.ProductVersionMS != ms || v.ProductVersionLS != ls {
		return errServiceRelease
	}
	var translation *uint16
	if windows.VerQueryValue(buf, "\\VarFileInfo\\Translation", unsafe.Pointer(&translation), &n) != nil || n != 4 || !inside(unsafe.Pointer(translation), uintptr(n)) {
		return errServiceRelease
	}
	pair := unsafe.Slice(translation, 2)
	key := fmt.Sprintf("\\StringFileInfo\\%04x%04x\\ProductName", pair[0], pair[1])
	var product *uint16
	if windows.VerQueryValue(buf, key, unsafe.Pointer(&product), &n) != nil || n != uint32(len("LandRemote")+1) || !inside(unsafe.Pointer(product), uintptr(n)*2) ||
		windows.UTF16ToString(unsafe.Slice(product, n)) != "LandRemote" {
		return errServiceRelease
	}
	return nil
}
