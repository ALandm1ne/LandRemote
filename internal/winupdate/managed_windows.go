package winupdate

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"landremote/internal/managedstate"
	"landremote/internal/rendezvous"
	"landremote/internal/winservice"
)

// The official image is versioned so the installer can replace the active
// version without deleting the running watcher, helper, or recovery image.
func pinB2Helper(path string) (stagePins, error) {
	base, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFilesX64, 0)
	if err != nil {
		return nil, err
	}
	version := filepath.Base(filepath.Dir(path))
	order, err := rendezvous.CompareAppVersion(version, managedstate.MinimumVersion)
	if err != nil || order < 0 || !strings.EqualFold(path, filepath.Join(base, "LandRemote", version, helperName)) {
		return nil, managedstate.ErrRecovery
	}
	pins, err := stagePinDirectory(base)
	if err != nil {
		return nil, err
	}
	for _, leaf := range []string{"LandRemote", version, helperName} {
		kind := uint32(windows.FILE_DIRECTORY_FILE)
		if leaf == helperName {
			kind = windows.FILE_NON_DIRECTORY_FILE
		}
		h, err := stageOpen(pins.last(), leaf, kind, windows.FILE_GENERIC_READ, nil)
		if err != nil {
			pins.close()
			return nil, err
		}
		pins = append(pins, h)
		if !protectedObject(h, windows.SE_FILE_OBJECT, windows.FILE_GENERIC_READ|windows.FILE_GENERIC_EXECUTE) {
			pins.close()
			return nil, managedstate.ErrRecovery
		}
	}
	if _, err := identifyFile(pins.last()); err != nil {
		pins.close()
		return nil, err
	}
	return pins, nil
}

func protectedObject(h windows.Handle, kind windows.SE_OBJECT_TYPE, publicMask uint32) bool {
	sd, err := windows.GetSecurityInfo(h, kind, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil || !sd.IsValid() {
		return false
	}
	trusted := func(s *windows.SID) bool {
		return s != nil && (s.IsWellKnown(windows.WinLocalSystemSid) || s.IsWellKnown(windows.WinBuiltinAdministratorsSid))
	}
	owner, _, err := sd.Owner()
	if err != nil || !trusted(owner) {
		return false
	}
	flags, _, err := sd.Control()
	if err != nil || flags&windows.SE_DACL_PROTECTED == 0 {
		return false
	}
	acl, def, err := sd.DACL()
	if err != nil || def || acl == nil || acl.AceCount == 0 {
		return false
	}
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(acl, i, &ace) != nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return false
		}
		if !trusted((*windows.SID)(unsafe.Pointer(&ace.SidStart))) && (publicMask == 0 || uint32(ace.Mask)&^publicMask != 0) {
			return false
		}
	}
	return true
}

func verifyB2Start(r TransactionRequest, exe string, elevated bool) error {
	if !strings.EqualFold(exe, r.HelperSourcePath) {
		return managedstate.ErrRecovery
	}
	release, err := r.B2Evidence.verify(r.TargetVersion)
	if err != nil {
		return err
	}
	if release.SHA256 != r.ExpectedSHA256 || filepath.Base(r.InstallerPath) != release.Installer {
		return errors.New("B2 request does not match signed release")
	}
	if !elevated {
		// The installed watcher must have been launched by the actual bridge.
		if !slices.Contains(r.WatchPIDs, uint32(os.Getppid())) {
			return managedstate.ErrRecovery
		}
		pins := make(processSet)
		defer pins.close()
		if err := pins.addB2(r.WatchPIDs, r.InstallDir); err != nil {
			return err
		}
		f, err := VerifyB2Installer(r.InstallerPath, release)
		if err != nil {
			return err
		}
		return f.Close()
	}
	return nil
}

// PIDs are hints. Independently open wait-only process objects with limited
// query access, reject unrelated images, and retain these exact objects for
// the wait. No process is ever stopped or signalled by PID.
func (p processSet) addB2(hints []uint32, dir string) error {
	if len(hints) > 64 {
		return errors.New("too many B2 process hints")
	}
	for _, pid := range hints {
		if _, ok := p[pid]; ok {
			continue
		}
		if pid == 0 || pid == windows.GetCurrentProcessId() || len(p) >= 64 {
			return errors.New("invalid B2 process hint")
		}
		h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
		if err != nil {
			return err
		}
		if err = verifyDesktopProcess(h, pid, dir); err != nil {
			windows.CloseHandle(h)
			return err
		}
		p[pid] = h
	}
	return nil
}

func verifyDesktopProcess(h windows.Handle, pid uint32, dir string) error {
	var start, exit, kernel, user windows.Filetime
	var session uint32
	var name [32768]uint16
	n := uint32(len(name))
	actual, err := windows.GetProcessId(h)
	if err != nil || actual != pid || windows.GetProcessTimes(h, &start, &exit, &kernel, &user) != nil ||
		start == (windows.Filetime{}) || exit != (windows.Filetime{}) ||
		windows.ProcessIdToSessionId(pid, &session) != nil || session == 0 || session != windows.WTSGetActiveConsoleSessionId() ||
		windows.QueryFullProcessImageName(h, 0, &name[0], &n) != nil {
		return managedstate.ErrRecovery
	}
	path := windows.UTF16ToString(name[:n])
	if !strings.EqualFold(path, filepath.Join(dir, "landremote.exe")) && !strings.EqualFold(path, filepath.Join(dir, "landremote-qt.exe")) {
		return errors.New("unrelated process in B2 watch list")
	}
	var tok windows.Token
	if err = windows.OpenProcessToken(h, windows.TOKEN_QUERY, &tok); err != nil {
		return err
	}
	defer tok.Close()
	if !mediumToken(tok) {
		return managedstate.ErrRecovery
	}
	// The ordinary watcher can and must compare the original console
	// logon. The independently elevated checker may be a different user.
	if !windows.GetCurrentProcessToken().IsElevated() {
		login, err := winservice.CurrentConsoleUser()
		if err != nil || session != login.SessionID {
			return managedstate.ErrRecovery
		}
		user, err := tok.GetTokenUser()
		if err != nil || user.User.Sid.String() != login.UserSID {
			return managedstate.ErrRecovery
		}
		groups, err := tok.GetTokenGroups()
		if err != nil {
			return err
		}
		matched := false
		for _, g := range groups.AllGroups() {
			if g.Attributes&windows.SE_GROUP_LOGON_ID == windows.SE_GROUP_LOGON_ID && g.Sid.String() == login.LogonSID {
				matched = true
			}
		}
		if !matched {
			return managedstate.ErrRecovery
		}
	}
	image, err := stageOpenSource(path)
	if err != nil {
		return err
	}
	defer image.Close()
	if _, err := identifyFile(windows.Handle(image.Fd())); err != nil {
		return err
	}
	if !protectedObject(windows.Handle(image.Fd()), windows.SE_FILE_OBJECT, windows.FILE_GENERIC_READ|windows.FILE_GENERIC_EXECUTE) {
		return managedstate.ErrRecovery
	}
	return nil
}
