package main

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestUpdateCacheWindowsPathAndACL(t *testing.T) {
	for _, bad := range []string{`\\server\share\cache`, `\\?\D:\cache`, `\\.\D:\cache`, `D:\folder\..\cache`,
		`D:\folder\cache:stream`, `D:\folder.\cache`, `D:\folder \cache`, `D:\CON\cache`, `D:cache`, `cache`} {
		if validCachePath(bad) {
			t.Errorf("accepted %q", bad)
		}
	}
	c := isolatedUpdateCache(t)
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"", "approvals", "releases", "results", "staging"} {
		sd, err := windows.GetNamedSecurityInfo(filepath.Join(c.root, dir), windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatal(err)
		}
		// Compare actual ACE SIDs rather than SDDL text because built-in accounts
		// like RID 500 (GitHub Actions runneradmin) format as "LA" in sd.String().
		ctrl, _, err := sd.Control()
		if err != nil || ctrl&windows.SE_DACL_PROTECTED == 0 {
			t.Fatal("cache DACL not protected", sd.String(), err)
		}
		dacl, _, err := sd.DACL()
		if err != nil || dacl == nil {
			t.Fatal("missing cache DACL", sd.String(), err)
		}
		var hasUser, hasSystem bool
		for i := uint32(0); i < uint32(dacl.AceCount); i++ {
			var ace *windows.ACCESS_ALLOWED_ACE
			if err := windows.GetAce(dacl, i, &ace); err != nil {
				t.Fatal(err)
			}
			if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
				t.Fatal("unexpected ACE type in cache DACL", sd.String())
			}
			sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
			isUser := sid.Equals(user.User.Sid)
			isSystem := sid.IsWellKnown(windows.WinLocalSystemSid)
			if !isUser && !isSystem {
				t.Fatal("unexpected principal in cache DACL", sid.String(), sd.String())
			}
			hasUser = hasUser || isUser
			hasSystem = hasSystem || isSystem
		}
		if !hasUser || !hasSystem {
			t.Fatal("unexpected cache DACL", sd.String())
		}
	}
	// An existing directory with untrusted write access is rejected even
	// though the current user can also write. It must not have its ACL reset.
	path := filepath.Join(c.root, "results")
	unsafe, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;WD)")
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := unsafe.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := newUpdateCache(c.root); err == nil {
		t.Fatal("unsafe ACL accepted")
	}
	after, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil || !strings.Contains(after.String(), ";;;WD") {
		t.Fatal("modified unknown DACL", err)
	}
}

func TestUpdateCacheWindowsRejectLinksAndLockReplacement(t *testing.T) {
	f := signedTestCache(t)
	r := f.release(t, f.mirror, "v2.0.0", "installer", true)
	cached := f.publish(t, r, "installer")
	if file, err := os.OpenFile(cached.Path, os.O_WRONLY, 0600); err == nil {
		file.Close()
		t.Fatal("writable leased installer")
	}
	cached.Close()
	for _, path := range []string{cached.Path, filepath.Join(filepath.Dir(cached.Path), "receipt.json"),
		filepath.Join(filepath.Dir(cached.Path), "SHA256SUMS.txt"), filepath.Join(filepath.Dir(cached.Path), "SHA256SUMS.txt.sig"),
		f.cache.approvalPath(r.Authority), filepath.Join(f.cache.root, "cache.lock")} {
		link := filepath.Join(f.cache.root, "alias")
		if err := os.Link(path, link); err != nil {
			t.Fatal(err)
		}
		if got, err := f.cache.verifyCachedRelease(t.Context(), f.mirror, r.ReleaseID); err == nil {
			got.Close()
			t.Fatalf("accepted multiple links to %s", filepath.Base(path))
		}
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
	}
	// Replacing cache.lock with a different regular file is also unsafe.
	lock := filepath.Join(f.cache.root, "cache.lock")
	if err := os.Rename(lock, lock+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if unlock, err := f.cache.tryLock(0, true); err == nil {
		unlock()
		t.Fatal("lock domain changed")
	}
}

func TestUpdateCacheWindowsJunctionAndStagedIdentity(t *testing.T) {
	c := isolatedUpdateCache(t)
	s, err := c.stage(t.Context(), operationID(), 10)
	if err != nil {
		t.Fatal(err)
	}
	installer := updateInstallerName("1.0.0")
	file, err := s.createInstaller(installer)
	if err != nil {
		t.Fatal(err)
	}
	path := file.Name()
	file.Close()
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("swapped"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.verifyInstaller(t.Context(), &verifiedRelease{Installer: releaseAsset{Name: installer}}); !errors.Is(err, errUnsafeCache) {
		t.Fatal("lost installer identity", err)
	}
	s.Close()
	if data, err := os.ReadFile(path); err != nil || string(data) != "swapped" {
		t.Fatal("removed replacement during stale cleanup", err)
	}

	// An empty test directory can be converted into a junction without the
	// symbolic-link privilege. No writes may escape through that ancestor.
	target := t.TempDir()
	link := filepath.Join(c.root, "results")
	ptr, err := windows.UTF16PtrFromString(link)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(ptr, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	sub, _ := windows.UTF16FromString(`\??\` + target)
	display, _ := windows.UTF16FromString(target)
	buf := make([]byte, 16)
	for _, u := range append(sub, display...) {
		buf = binary.LittleEndian.AppendUint16(buf, u)
	}
	binary.LittleEndian.PutUint32(buf, windows.IO_REPARSE_TAG_MOUNT_POINT)
	binary.LittleEndian.PutUint16(buf[4:], uint16(len(buf)-8))
	binary.LittleEndian.PutUint16(buf[10:], uint16(2*len(sub)-2))
	binary.LittleEndian.PutUint16(buf[12:], uint16(2*len(sub)))
	binary.LittleEndian.PutUint16(buf[14:], uint16(2*len(display)-2))
	var n uint32
	err = windows.DeviceIoControl(h, windows.FSCTL_SET_REPARSE_POINT, &buf[0], uint32(len(buf)), nil, 0, &n, nil)
	windows.CloseHandle(h)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newUpdateCache(filepath.Join(link, "updates")); err == nil {
		t.Fatal("junction in parent accepted")
	}
	if _, err := newUpdateCache(c.root); err == nil {
		t.Fatal("junction in cache accepted")
	}
	if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
		t.Fatal("wrote through junction", err)
	}
}
