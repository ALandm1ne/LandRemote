package windisplay

import (
	"errors"
	"fmt"
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

type dpiGet struct {
	Header                 deviceHeader
	MinRel, CurRel, MaxRel int32
}
type dpiSet struct {
	Header   deviceHeader
	ScaleRel int32
}

var impersonate = windows.NewLazySystemDLL("advapi32.dll").NewProc("ImpersonateLoggedOnUser")

func withConsoleUser(fn func(sid string) error) error {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	if !u.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		return fn(u.User.Sid.String())
	}
	session := windows.WTSGetActiveConsoleSessionId()
	if session == 0xffffffff {
		return errors.New("no active console session")
	}
	var token windows.Token
	if err = windows.WTSQueryUserToken(session, &token); err != nil {
		return fmt.Errorf("WTSQueryUserToken: %w", err)
	}
	defer token.Close()
	u, err = token.GetTokenUser()
	if err != nil {
		return err
	}
	runtime.LockOSThread()
	ok, _, callErr := impersonate.Call(uintptr(token))
	if ok == 0 {
		runtime.UnlockOSThread()
		return fmt.Errorf("ImpersonateLoggedOnUser: %w", callErr)
	}
	defer func() {
		if err := windows.RevertToSelf(); err != nil {
			panic(err)
		}
		runtime.UnlockOSThread()
	}()
	return fn(u.User.Sid.String())
}

func readDPI(src pathSource) (DPIScaleState, error) {
	var get dpiGet
	get.Header = deviceHeader{-3, uint32(unsafe.Sizeof(get)), src.Adapter, src.ID}
	rc, _, _ := getDeviceInfo.Call(uintptr(unsafe.Pointer(&get)))
	if rc != 0 {
		return DPIScaleState{}, fmt.Errorf("GET_DPI_SCALE: %w", syscall.Errno(rc))
	}
	return decodeScale(get.MinRel, get.CurRel, get.MaxRel)
}

func queryUserDPI(src pathSource) (state DPIScaleState, sid string) {
	err := withConsoleUser(func(user string) error {
		sid = user
		var err error
		state, err = readDPI(src)
		return err
	})
	if err != nil {
		state = DPIScaleState{Error: err.Error()}
	}
	return state, sid
}

func (platformBackend) SetDPI(id TargetIdentity, userSID string, percent uint32, rel int32) error {
	mon, err := locate(&id)
	if err != nil {
		return err
	}
	return setSourceDPI(mon.paths[mon.index].Source, userSID, percent, rel)
}

func setSourceDPI(src pathSource, userSID string, percent uint32, rel int32) error {
	return withConsoleUser(func(sid string) error {
		if sid == "" || sid != userSID {
			return errors.New("console user changed before DPI apply")
		}
		state, err := readDPI(src)
		if err != nil {
			return err
		}
		_, freshRel, change, err := ResolveDPI(state, percent, false, false)
		if err != nil {
			return err
		}
		if freshRel != rel {
			return errors.New("DPI recommendation changed before apply")
		}
		if !change {
			return nil
		}
		var set dpiSet
		set.Header = deviceHeader{-4, uint32(unsafe.Sizeof(set)), src.Adapter, src.ID}
		set.ScaleRel = rel
		rc, _, _ := setDeviceInfo.Call(uintptr(unsafe.Pointer(&set)))
		if rc != 0 {
			return fmt.Errorf("SET_DPI_SCALE: %w", syscall.Errno(rc))
		}
		return poll(time.Second, func() error {
			got, err := readDPI(src)
			if err != nil {
				return err
			}
			if got.CurrentPercent != percent {
				return fmt.Errorf("DPI readback: wanted %d%%, observed %d%%", percent, got.CurrentPercent)
			}
			return nil
		})
	})
}
