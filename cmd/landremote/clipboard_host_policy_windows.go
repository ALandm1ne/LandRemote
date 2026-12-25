package main

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
	"landremote/internal/wintransfer"
)

func withHostClipboardPolicy(dir string, use func(string) error) error {
	shared := os.Getenv("ProgramData")
	if shared == "" {
		shared = `C:\ProgramData`
	}
	if dir != "" {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return errHostPolicy
		}
		if !inProgramData(shared, abs) {
			return use(filepath.Join(abs, hostClipboardPolicyName))
		}
	}
	local := os.Getenv("LOCALAPPDATA")
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return errHostPolicy
	}
	system := user.User.Sid.IsWellKnown(windows.WinLocalSystemSid)
	if system {
		// A service worker's environment points to the system profile. Resolve
		// the signed-in user's known folder and read it under user impersonation.
		var token windows.Token
		session := windows.WTSGetActiveConsoleSessionId()
		if session == 0 || session == ^uint32(0) || windows.WTSQueryUserToken(session, &token) != nil {
			return errHostPolicy
		}
		defer token.Close()
		local, err = token.KnownFolderPath(windows.FOLDERID_LocalAppData, 0)
		if err != nil {
			return errHostPolicy
		}
	}
	if !filepath.IsAbs(local) || inProgramData(shared, local) {
		return errHostPolicy
	}
	path := filepath.Join(local, "LandRemote", hostClipboardPolicyName)
	if !system {
		return use(path)
	}
	u, err := wintransfer.NewUserContext()
	if err != nil {
		return errHostPolicy
	}
	defer u.Close()
	return wintransfer.WithUserImpersonation(u, func() error { return use(path) })
}
