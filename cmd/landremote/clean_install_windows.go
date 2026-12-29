package main

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"landremote/internal/windisplay"
	"landremote/internal/winservice"
)

const setupUninstallKey = `SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\{B8F3A4D2-7E51-4C9A-9D3E-1F6B8C2A4E70}_is1`

var programFile = regexp.MustCompile(`(?i)^(landremote(-qt|-service|-update|-recovery-[a-f0-9]{64}-[a-f0-9]{64})?\.exe|b2-setup\.exe|unins[0-9]{3}\.(dat|exe|msg)|qt\.conf|qt6[a-z0-9]+\.dll|lib(gcc_s_seh-1|stdc\+\+-6|winpthread-1)\.dll|opengl32sw\.dll|d3dcompiler_47\.dll|dxcompiler\.dll|dxil\.dll|license|notice|third_party_notices\.md)$`)

// Never recursively delete an install directory. It may also hold portable
// state, a sibling B2 generation, or unrelated user files.
func packagedEntry(name string, directory bool) bool {
	if !directory {
		return programFile.MatchString(name)
	}
	switch strings.ToLower(name) {
	case "qml", "platforms", "styles", "imageformats", "iconengines", "networkinformation", "tls", "generic", "platforminputcontexts", "translations", "fonts", "licenses":
		return true
	}
	return false
}

func cleanInstalledProgram(dir string, remove bool) error {
	reject := errors.New("cannot verify previous LandRemote installation")
	if !windows.GetCurrentProcessToken().IsElevated() || !protectedAudioInstallDir(dir, false) {
		return reject
	}
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, setupUninstallKey, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return err
	}
	defer key.Close()
	registered, _, err := key.GetStringValue("InstallLocation")
	if err != nil || !strings.EqualFold(filepath.Clean(registered), dir) {
		return reject
	}
	for _, name := range []string{"landremote.exe", "landremote-qt.exe"} {
		info, err := os.Lstat(filepath.Join(dir, name))
		if err != nil || !info.Mode().IsRegular() {
			return reject
		}
	}
	// The state cleanup owns journal reconciliation. Never sweep a program
	// tree that also contains a pending restore or an unknown recovery folder.
	for _, name := range []string{"DisplayRecovery", windisplay.JournalFilename, windisplay.SuperScreenJournalFilename, "sas-policy-journal.json"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			return reject
		}
	}
	service, err := winservice.QueryServiceStatus(defaultServiceName)
	if err != nil {
		return err
	}
	if service.Installed {
		args, err := windows.DecomposeCommandLine(service.BinaryPath)
		if remove || err != nil || len(args) < 2 ||
			!strings.EqualFold(args[0], filepath.Join(dir, "landremote.exe")) &&
				!strings.EqualFold(args[0], filepath.Join(dir, "landremote-service.exe")) {
			return reject
		}
	}
	if !remove {
		return nil
	}
	if err := runCheckRunning(dir, defaultServiceName, false, uint32(os.Getpid()), nil, defaultUninstallCleanupDeps()); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !packagedEntry(entry.Name(), entry.IsDir()) {
			continue
		}
		partial, err := purgeTreePinned(filepath.Join(dir, entry.Name()), nil, nil)
		if err != nil {
			return err
		}
		if partial {
			return reject
		}
	}
	return nil
}
