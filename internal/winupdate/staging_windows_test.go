package winupdate

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

const stageTestID = "0102030405060708090a0b0c0d0e0f10"

func stageFixture(t *testing.T) (TransactionRequest, string) {
	t.Helper()
	data := []byte("synthetic setup payload")
	src := filepath.Join(t.TempDir(), "download.exe")
	if err := os.WriteFile(src, data, 0600); err != nil {
		t.Fatal(err)
	}
	// Exercise protected DACL creation without requiring a UAC prompt.
	security := stageSecurity
	if !windows.GetCurrentProcessToken().IsElevated() {
		user, err := windows.GetCurrentProcessToken().GetTokenUser()
		if err != nil {
			t.Fatal(err)
		}
		security = strings.ReplaceAll(security, "BA", user.User.Sid.String())
	}
	return TransactionRequest{
		InstallerPath: src, ExpectedSHA256: fmt.Sprintf("%x", sha256.Sum256(data)), TargetVersion: "v1.2.3",
	}, security
}

func TestStageSecurity(t *testing.T) {
	sd, err := windows.SecurityDescriptorFromString(stageSecurity)
	if err != nil {
		t.Fatal(err)
	}
	if got := sd.String(); got != "O:BAD:P(A;;FA;;;BA)(A;;FA;;;SY)" {
		t.Fatalf("unexpected production owner or DACL: %s", got)
	}
}

func TestStageInstaller(t *testing.T) {
	req, security := stageFixture(t)
	root := t.TempDir()
	s, err := stageInstallerAt(req, stageTestID, root, security)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	path, dir := s.path, filepath.Dir(s.path)
	if filepath.Base(path) != "LandRemote-Setup-1.2.3-x64.exe" || filepath.Dir(dir) != root {
		t.Fatal(path)
	}
	for _, p := range []string{dir, path} {
		sd, err := windows.GetNamedSecurityInfo(p, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatal(err)
		}
		if got := sd.String(); got != security {
			t.Fatalf("unexpected owner or DACL: %s", got)
		}
	}
	if err := os.WriteFile(req.InstallerPath, []byte("changed download"), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || fmt.Sprintf("%x", sha256.Sum256(got)) != req.ExpectedSHA256 {
		t.Fatalf("staged installer changed: %v", err)
	}
	if f, err := os.OpenFile(path, os.O_WRONLY, 0); err == nil {
		f.Close()
		t.Fatal("staged installer allowed writes")
	}
	for _, p := range []string{path, dir} {
		if err := os.Rename(p, p+".moved"); err == nil {
			t.Fatal("staged path allowed rename")
		}
	}
	if err := s.close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staging directory left behind: %v", err)
	}
}

func TestStageMismatchAndCollision(t *testing.T) {
	req, security := stageFixture(t)
	hash := req.ExpectedSHA256
	req.ExpectedSHA256 = strings.Repeat("0", 64)
	root := t.TempDir()
	if s, err := stageInstallerAt(req, stageTestID, root, security); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") || s != nil {
		t.Fatalf("hash mismatch: %v, %v", s, err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatalf("failed staging did not clean up: %v, %v", entries, err)
	}
	dir := filepath.Join(root, "LandRemote-update-"+stageTestID)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	req.ExpectedSHA256 = hash
	if s, err := stageInstallerAt(req, stageTestID, root, security); err == nil || s != nil {
		t.Fatal("accepted pre-existing staging directory")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("removed another process's directory: %v", err)
	}
}

func TestStageRejectsUnsafeComponents(t *testing.T) {
	req, security := stageFixture(t)
	root := t.TempDir()
	for _, version := range []string{`..\..\other`, "1.2.3:stream", "v1/other"} {
		req.TargetVersion = version
		if s, err := stageInstallerAt(req, stageTestID, root, security); !errors.Is(err, windows.ERROR_INVALID_NAME) || s != nil {
			t.Errorf("unsafe installer name %q returned %v, %v", version, s, err)
		}
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatalf("invalid name left staging records: %v, %v", entries, err)
	}
}

func TestStageRejectsJunction(t *testing.T) {
	req, security := stageFixture(t)
	// A directory junction does not require the symbolic link privilege.
	link := filepath.Join(t.TempDir(), "redirect")
	if err := os.Mkdir(link, 0700); err != nil {
		t.Fatal(err)
	}
	ptr, err := windows.UTF16PtrFromString(link)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(ptr, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Dir(req.InstallerPath)
	sub, _ := windows.UTF16FromString(`\??\` + target)
	display, _ := windows.UTF16FromString(target)
	buf := make([]byte, 16)
	for _, c := range append(sub, display...) {
		buf = binary.LittleEndian.AppendUint16(buf, c)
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
	if s, err := stageInstallerAt(req, stageTestID, link, security); err == nil {
		s.close()
		t.Fatal("staged through a junction")
	}
	req.InstallerPath = filepath.Join(link, filepath.Base(req.InstallerPath))
	if s, err := stageInstallerAt(req, stageTestID, t.TempDir(), security); err == nil {
		s.close()
		t.Fatal("read installer through a junction")
	}
}
