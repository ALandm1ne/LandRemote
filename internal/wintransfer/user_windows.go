//go:build windows

package wintransfer

import (
	"errors"
	"runtime"
	"sync"

	"golang.org/x/sys/windows"
)

type UserContext struct {
	mu          sync.RWMutex
	token       windows.Token
	closed      bool
	initialized bool
}

func NewUserContext() (*UserContext, error) {
	u, e := windows.GetCurrentProcessToken().GetTokenUser()
	if e != nil {
		return nil, e
	}
	ctx := &UserContext{initialized: true}
	if u.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		session := windows.WTSGetActiveConsoleSessionId()
		if session == 0xffffffff {
			return nil, errors.New("no interactive console session")
		}
		if e = windows.WTSQueryUserToken(session, &ctx.token); e != nil {
			return nil, e
		}
	}
	return ctx, nil
}

func (u *UserContext) Close() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return nil
	}
	u.closed = true
	if u.token != 0 {
		return u.token.Close()
	}
	return nil
}

var impersonate = windows.NewLazySystemDLL("advapi32.dll").NewProc("ImpersonateLoggedOnUser")

// WithUserImpersonation runs fn synchronously. fn must not launch filesystem work
// on another goroutine or reenter this context.
func WithUserImpersonation(u *UserContext, fn func() error) error {
	if u == nil {
		return errors.New("missing user context")
	}
	u.mu.RLock()
	defer u.mu.RUnlock()
	if u.closed || !u.initialized {
		return errors.New("user context is unavailable")
	}
	runtime.LockOSThread()
	if u.token != 0 {
		ok, _, e := impersonate.Call(uintptr(u.token))
		if ok == 0 {
			runtime.UnlockOSThread()
			return e
		}
	}
	defer func() {
		if u.token != 0 {
			if e := windows.RevertToSelf(); e != nil {
				panic(e)
			}
		}
		runtime.UnlockOSThread()
	}()
	return fn()
}
