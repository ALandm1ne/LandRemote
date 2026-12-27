package winsecurestore

import (
	"bytes"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"

	"landremote/internal/managedstate"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func tempPin(t *testing.T) (string, *object) {
	t.Helper()
	base := t.TempDir()
	return base, testDir(t, base)
}

func testDir(t *testing.T, base string) *object {
	t.Helper()
	n, err := windows.UTF16PtrFromString(base)
	must(t, err)
	h, err := windows.CreateFile(n, dirRead, sharePinned, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	must(t, err)
	id, err := identify(h, Directory)
	must(t, err)
	dir := &object{h: h, id: id}
	t.Cleanup(func() { must(t, dir.Close()) })
	return dir
}

// Set a directory junction without requiring symlink creation privilege.
func makeJunction(t *testing.T, path, target string) {
	t.Helper()
	must(t, os.Mkdir(path, 0700))
	p, err := windows.UTF16PtrFromString(path)
	must(t, err)
	h, err := windows.CreateFile(p, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	must(t, err)
	defer windows.CloseHandle(h)
	substitute, err := windows.UTF16FromString("\\??\\" + target)
	must(t, err)
	printName, err := windows.UTF16FromString(target)
	must(t, err)
	var data bytes.Buffer
	for _, v := range []any{
		uint32(windows.IO_REPARSE_TAG_MOUNT_POINT),
		uint16(8 + 2*(len(substitute)+len(printName))), uint16(0),
		uint16(0), uint16(2*len(substitute) - 2),
		uint16(2 * len(substitute)), uint16(2*len(printName) - 2),
		substitute, printName,
	} {
		must(t, binary.Write(&data, binary.LittleEndian, v))
	}
	var returned uint32
	must(t, windows.DeviceIoControl(h, windows.FSCTL_SET_REPARSE_POINT, &data.Bytes()[0], uint32(data.Len()), nil, 0, &returned, nil))
}

func TestSecureStoreRejectsReparseAndHardlinks(t *testing.T) {
	base, dir := tempPin(t)
	path := filepath.Join(base, "source")
	must(t, os.WriteFile(path, []byte("fixture"), 0600))
	first, err := ntChild(dir, "source", File, fileRead, sharePinned, nil)
	must(t, err)
	var flags uint32
	getInfo := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetHandleInformation")
	if ok, _, err := getInfo.Call(uintptr(first.h), uintptr(unsafe.Pointer(&flags))); ok == 0 || flags&windows.HANDLE_FLAG_INHERIT != 0 {
		t.Fatal("handle inheritance", flags, err)
	}
	again, err := ntChild(dir, "SOURCE", File, fileRead, sharePinned, nil)
	must(t, err)
	if first.id != again.id || first.id.File.FileIndexHigh|first.id.File.FileIndexLow == 0 {
		t.Fatal("case alias did not resolve to the pinned identity")
	}
	must(t, again.Close())
	must(t, os.Link(path, filepath.Join(base, "alias")))
	if _, err := identify(first.h, File); !errors.Is(err, ErrUntrusted) {
		t.Fatalf("hard link added after pin: %v", err)
	}
	must(t, first.Close())
	for _, name := range []string{"source", "alias", "source:stream", "..", "../other", "C:\\file", "CON", "bad.", "bad "} {
		if f, err := ntChild(dir, name, File, fileRead, sharePinned, nil); err == nil {
			f.Close()
			t.Fatalf("unsafe file accepted: %q", name)
		}
	}
	must(t, os.Remove(filepath.Join(base, "alias")))
	if _, err := pinLegacyFile(dir, "source", FileIdentity{}, fileRead); !errors.Is(err, ErrUntrusted) {
		t.Fatalf("wrong FileID: %v", err)
	}
	target := t.TempDir()
	must(t, os.Mkdir(filepath.Join(target, "child"), 0700))
	junction := filepath.Join(base, "junction")
	makeJunction(t, junction, target)
	defer os.Remove(junction)
	if _, err := os.Stat(filepath.Join(junction, "child")); err != nil {
		t.Fatal("junction fixture not traversable", err)
	}
	if p, err := ntChild(dir, "junction", Directory, dirRead, sharePinned, nil); err == nil {
		p.Close()
		t.Fatal("followed junction")
	}
	if p, err := pinComponents(pins{testDir(t, base)}, []string{"junction", "child"}); err == nil {
		p.close()
		t.Fatal("followed intermediate reparse point")
	}
	if err := os.Symlink(path, filepath.Join(base, "symlink")); err == nil {
		if f, err := ntChild(dir, "symlink", File, fileRead, sharePinned, nil); err == nil {
			f.Close()
			t.Fatal("followed symbolic link")
		}
	} else if errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) {
		t.Log("symlink privilege unavailable; real NTFS junction check passed")
	} else {
		t.Fatal(err)
	}
}

func descriptor(t *testing.T, s string) *windows.SECURITY_DESCRIPTOR {
	t.Helper()
	sd, err := windows.SecurityDescriptorFromString(s)
	must(t, err)
	return sd
}

func TestMachineLockDACL(t *testing.T) {
	if MachineFileSDDL != "O:BAD:P(A;;FA;;;SY)(A;;FA;;;BA)" || DirectorySDDL != "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)" {
		t.Fatal("unexpected machine descriptor")
	}
	for _, k := range []ObjectKind{File, Directory, MachineLock} {
		sd, err := creationDescriptor(k)
		must(t, err)
		must(t, verifyDescriptor(sd, k))
	}
	for _, bad := range []string{
		"O:BA", "O:BAD:PNO_ACCESS_CONTROL", "O:BAD:P",
		"O:SY" + MachineLockDACL, "O:WD" + MachineLockDACL,
		"O:BAD:(A;;FA;;;SY)(A;;FA;;;BA)",
		"O:BAD:P(A;;FA;;;SY)", "O:BAD:P(A;;FA;;;SY)(A;;FA;;;SY)",
		"O:BAD:P(A;;FR;;;SY)(A;;FA;;;BA)",
		"O:BAD:P(A;;FA;;;SY)(D;;FA;;;BA)",
		"O:BAD:P(A;ID;FA;;;SY)(A;;FA;;;BA)",
		MachineFileSDDL + "(A;;GR;;;AU)", MachineFileSDDL + "(A;;GR;;;WD)", MachineFileSDDL + "(A;;GR;;;IU)",
		DirectorySDDL,
	} {
		if err := verifyDescriptor(descriptor(t, bad), MachineLock); !errors.Is(err, ErrUntrusted) {
			t.Fatalf("accepted %q: %v", bad, err)
		}
	}
	if err := verifyDescriptor(descriptor(t, MachineFileSDDL), Directory); err == nil {
		t.Fatal("directory accepted missing OI/CI")
	}
	if err := verifyDescriptor(nil, MachineLock); err == nil {
		t.Fatal("accepted nil descriptor")
	}
	base, dir := tempPin(t)
	// Full descriptor assignment requires an enabled BA or equivalent
	// privilege. Standard tokens still exercise the exact live DACL below.
	elevated := windows.GetCurrentProcessToken().IsElevated()
	f, err := machineChild(dir, "machine.lock", MachineLock, fileWrite, true, nil)
	switch {
	case err == nil:
		must(t, f.recheck())
		must(t, f.Close())
		reopened, err := machineChild(dir, "machine.lock", MachineLock, fileWrite, false, &f.id)
		must(t, err)
		must(t, reopened.Close())
		wrong := f.id
		wrong.File.FileIndexLow++
		if _, err := machineChild(dir, "machine.lock", MachineLock, fileWrite, false, &wrong); !errors.Is(err, ErrUntrusted) {
			t.Fatal("wrong registered identity accepted", err)
		}
		t.Log("O:BA accepted and revalidated on create and reopen")
		t.Run("protected-store", testProtectedStore)
	case !elevated && (errors.Is(err, windows.ERROR_INVALID_OWNER) || errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) || errors.Is(err, windows.ERROR_ACCESS_DENIED)):
		t.Logf("non-elevated O:BA assignment refused (%v); exercising protected file DACL separately", err)
	default:
		t.Fatal(err)
	}
	path := filepath.Join(base, "native.lock")
	must(t, os.WriteFile(path, nil, 0600))
	restore := protectTestFile(t, dir, "native.lock")
	defer restore()
	if !elevated {
		for _, access := range []uint32{windows.GENERIC_READ, windows.GENERIC_WRITE, windows.DELETE} {
			if h, err := ntChild(dir, "native.lock", MachineLock, access|windows.SYNCHRONIZE, sharePinned, nil); err == nil {
				h.Close()
				t.Fatalf("ordinary access %#x unexpectedly granted", access)
			} else if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
				t.Fatalf("access %#x unexpected error %v", access, err)
			}
		}
		t.Log("live protected DACL verified by handle; ordinary read, write and delete opens denied")
	}
}

func testProtectedStore(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	base, dir := tempPin(t)
	s, err := bindStore(pins{dir}, Binding{InstallationID: id, CreatedAtUnix: 1, Origin: "fresh"}, true)
	must(t, err)
	defer s.Close()
	if _, err := s.ReadCurrent(); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("not a fresh store", err)
	}
	obj := []byte("synthetic object")
	manifest := []byte("synthetic manifest")
	for range 2 {
		must(t, s.StageObject(digest(obj), obj))
		must(t, s.StageManifest(digest(manifest), manifest))
	}
	must(t, s.RecordTransaction(id, []byte("intent")))
	must(t, s.PublishCurrent(nil, []byte("first")))
	if !errors.Is(s.PublishCurrent(nil, []byte("second")), ErrConflict) {
		t.Fatal("blind overwrite")
	}
	must(t, s.PublishCurrent([]byte("first"), []byte("second")))
	must(t, s.RecordTransaction(id, []byte("done")))
	for _, name := range lockNames {
		if name == ActivityLock || name == StateLock {
			continue
		}
		l, err := s.Exclusive(name)
		must(t, err)
		if !errors.Is(s.Close(), ErrBusy) {
			t.Fatal("unpin with active lease")
		}
		must(t, l.Close())
	}
	b := s.Binding()
	must(t, s.Close())
	reopened, err := bindStore(pins{testDir(t, base)}, b, false)
	must(t, err)
	defer reopened.Close()
	if p, err := reopened.ReadCurrent(); err != nil || string(p) != "second" {
		t.Fatal("incorrect current", err)
	}
	if p, err := reopened.ReadTransaction(id); err != nil || string(p) != "done" {
		t.Fatal("incorrect transaction", err)
	}
	if p, err := reopened.ReadManifest(digest(manifest)); err != nil || !bytes.Equal(p, manifest) {
		t.Fatal("incorrect manifest", err)
	}
	if p, err := reopened.ReadObject(digest(obj)); err != nil || !bytes.Equal(p, obj) {
		t.Fatal("incorrect object", err)
	}
	delete(b.Objects, s.lockKey(ActivityLock))
	if _, err := bindStore(pins{testDir(t, base)}, b, false); !errors.Is(err, ErrUntrusted) {
		t.Fatal("unregistered lock accepted", err)
	}
}

// The temporary owner can restore the original ACL through an existing
// WRITE_DAC handle. No application path mutates a machine DACL in place.
func protectTestFile(t *testing.T, dir *object, name string) func() {
	t.Helper()
	control, err := ntChild(dir, name, File, windows.READ_CONTROL|windows.WRITE_DAC|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE, sharePinned, nil)
	must(t, err)
	before, err := windows.GetSecurityInfo(control.h, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	must(t, err)
	old, _, err := before.DACL()
	must(t, err)
	dacl, _, err := descriptor(t, MachineFileSDDL).DACL()
	must(t, err)
	apply := func(d *windows.ACL) error {
		return windows.SetSecurityInfo(control.h, windows.SE_FILE_OBJECT,
			windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, d, nil)
	}
	must(t, apply(dacl))
	restore := sync.OnceFunc(func() {
		must(t, apply(old))
		must(t, control.Close())
	})
	t.Cleanup(restore)
	sd, err := windows.GetSecurityInfo(control.h, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.OWNER_SECURITY_INFORMATION)
	must(t, err)
	must(t, verifyDACL(sd, MachineLock))
	if !windows.GetCurrentProcessToken().IsElevated() && verifyACL(control.h, MachineLock) == nil {
		t.Fatal("test owner accepted as machine owner")
	}
	return restore
}

func TestRootIdentityContract(t *testing.T) {
	const install = "0123456789abcdef0123456789abcdef"
	_, dir := tempPin(t)
	for _, origin := range []string{"fresh", "legacy-import"} {
		s := &Store{binding: Binding{InstallationID: install, CreatedAtUnix: 1, Origin: origin},
			dirs: map[string]*object{serviceRoot: dir}}
		want := s.rootMetadata()
		raw, err := json.Marshal(want, json.Deterministic(true))
		must(t, err)
		got, err := managedstate.DecodeRoot(raw, install, dir.id.File.ManagedIdentity())
		must(t, err)
		if got != want {
			t.Fatal("root metadata changed after readback")
		}
	}
	if (FileIdentity{1, 0x1234, 0xabcdef01}).ManagedIdentity().FileID != "000000000000000000001234abcdef01" {
		t.Fatal("wrong 128-bit identity projection")
	}
	for _, id := range []string{"../", "00000000000000000000000000000000", "0123456789ABCDEF0123456789ABCDEF"} {
		if validID(id) {
			t.Fatal("invalid installation id", id)
		}
	}
}

func TestSecureStoreAtomicRename(t *testing.T) {
	base, dir := tempPin(t)
	must(t, os.WriteFile(filepath.Join(base, "CURRENT"), []byte("before"), 0600))
	// Use the test user's own SID in the disposable file descriptor.
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	must(t, err)
	sd := descriptor(t, "D:P(A;;FA;;;"+user.User.Sid.String()+")")
	f, err := ntChild(dir, "stage", File, fileWrite|windows.DELETE, sharePinned, sd)
	must(t, err)
	defer f.Close()
	must(t, writeAndFlush(f.h, []byte("after")))
	if err := renameRelative(f.h, dir.h, "CURRENT", false); !errors.Is(err, fs.ErrExist) {
		t.Fatal("non-replacement did not reject existing CURRENT", err)
	}
	must(t, renameRelative(f.h, dir.h, "CURRENT", true))
	must(t, windows.FlushFileBuffers(f.h))
	must(t, f.Close())
	check, err := ntChild(dir, "CURRENT", File, fileRead, sharePinned, nil)
	must(t, err)
	defer check.Close()
	data, err := readHandle(check, 10)
	must(t, err)
	if string(data) != "after" || check.id != f.id {
		t.Fatal("wrong contents or FileID after rename")
	}
	if _, err := readFile(dir, "absent", 10, nil); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("missing pointer not reported", err)
	}
}
