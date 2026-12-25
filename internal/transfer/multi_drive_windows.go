package transfer

import (
	"golang.org/x/sys/windows"
	"os"
)

// ReadyDrives checks only the requested drive for file operations so an
// unrelated offline mapping cannot delay access to a local file.
func ReadyDrives(only string) (DriveRoots, error) {
	mask, err := windows.GetLogicalDrives()
	if err != nil {
		return nil, err
	}
	out := DriveRoots{}
	for i := 0; i < 26; i++ {
		drive := string(rune('A'+i)) + ":"
		if mask&(1<<i) == 0 || only != "" && drive != only {
			continue
		}
		root := drive + "\\"
		ptr, _ := windows.UTF16PtrFromString(root)
		switch windows.GetDriveType(ptr) {
		case windows.DRIVE_FIXED, windows.DRIVE_REMOVABLE, windows.DRIVE_REMOTE, windows.DRIVE_RAMDISK:
			if info, err := os.Stat(root); err == nil && info.IsDir() && !unsafeLink(info) {
				out[drive] = root
			}
		}
	}
	return out, nil
}
