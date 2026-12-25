package windisplay

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"sync"
	"syscall"
	"unsafe"
)

func ctlCode(fn uint32) uint32 { return (0x22 << 16) | (fn << 2) }

var (
	ioctlAddVirtualDisplay    = ctlCode(0x800)
	ioctlRemoveVirtualDisplay = ctlCode(0x801)
	ioctlSetRenderAdapter     = ctlCode(0x802)
	ioctlGetWatchdog          = ctlCode(0x803)
	ioctlDriverPing           = ctlCode(0x888)
	ioctlGetProtocolVersion   = ctlCode(0x8ff)
)

type sudoVDAProtocolVersion struct{ Major, Minor, Incremental, TestBuild uint8 }
type sudoVDAAddParams struct {
	Width, Height, RefreshRate uint32
	MonitorGUID                [16]byte
	DeviceName, SerialNumber   [14]byte
}
type sudoVDAAddOut struct {
	AdapterLUID AdapterLUID
	TargetID    uint32
}
type sudoVDARemoveParams struct{ MonitorGUID [16]byte }
type sudoVDASetRenderAdapterParams struct{ AdapterLUID AdapterLUID }
type sudoVDAWatchdogOut struct{ Timeout, Countdown uint32 }

func addParams(s VirtualDisplaySpec) (sudoVDAAddParams, error) {
	p := sudoVDAAddParams{Width: s.Width, Height: s.Height}
	if s.RefreshHz == 0 {
		s.RefreshHz = 60
	}
	if s.RefreshHz > ^uint32(0)/1000 {
		return p, errors.New("refresh rate overflows millihertz")
	}
	p.RefreshRate = s.RefreshHz * 1000
	if _, err := rand.Read(p.MonitorGUID[:]); err != nil {
		return p, err
	}
	p.MonitorGUID[7] = (p.MonitorGUID[7] & 15) | 0x40
	p.MonitorGUID[8] = (p.MonitorGUID[8] & 63) | 0x80
	if s.DeviceName == "" {
		s.DeviceName = "LandRemote"
	}
	if s.SerialNumber == "" {
		s.SerialNumber = "LR-SUPERSCR"
	}
	copy(p.DeviceName[:13], s.DeviceName)
	copy(p.SerialNumber[:13], s.SerialNumber)
	return p, nil
}

// Use the Win32 error numbers here so device restart scenarios can also run
// with a simulated interface on non-Windows builders.
func isStaleSudoVDAError(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	switch errno {
	case 2, 6, 22, 31, 233, 433, 995, 1167:
		// FILE_NOT_FOUND, INVALID_HANDLE, BAD_COMMAND, GEN_FAILURE,
		// PIPE_NOT_CONNECTED, NO_SUCH_DEVICE, OPERATION_ABORTED, DEVICE_NOT_CONNECTED.
		return true
	}
	return false
}

type sudoVDADevice[H ~uintptr] struct {
	mu          sync.Mutex
	handle      H
	closed      bool
	open        func() (H, error)
	closeHandle func(H) error
	control     func(H, uint32, *byte, uintptr, *byte, uintptr) error
	log         func(string)
}

func bytePtr[T any](v *T) *byte { return (*byte)(unsafe.Pointer(v)) }

func (p *sudoVDADevice[H]) resetHandleLocked() error {
	if p.handle == 0 {
		return nil
	}
	err := p.closeHandle(p.handle)
	p.handle = 0
	return err
}
func (p *sudoVDADevice[H]) protocol() error {
	var v sudoVDAProtocolVersion
	if err := p.control(p.handle, ioctlGetProtocolVersion, nil, 0, bytePtr(&v), unsafe.Sizeof(v)); err != nil {
		return err
	}
	if v.Major != 0 || v.Minor < 2 {
		return fmt.Errorf("unsupported SudoVDA protocol %d.%d", v.Major, v.Minor)
	}
	return nil
}
func (p *sudoVDADevice[H]) openLocked() error {
	if p.closed {
		return ErrVirtualDisplayUnavailable
	}
	if p.handle != 0 {
		return nil
	}
	h, err := p.open()
	if err != nil {
		return err
	}
	p.handle = h
	if err = p.protocol(); err != nil {
		p.resetHandleLocked()
		return errors.Join(ErrVirtualDisplayUnavailable, err)
	}
	return nil
}
func (p *sudoVDADevice[H]) reopenLocked(cause error) error {
	p.resetHandleLocked()
	if p.log != nil {
		p.log(fmt.Sprintf("display: SudoVDA reopening device interface after %v", cause))
	}
	if err := p.openLocked(); err != nil {
		if p.log != nil {
			p.log("display: SudoVDA reopen failed: " + err.Error())
		}
		return fmt.Errorf("SudoVDA reopen: %w", errors.Join(cause, err))
	}
	return nil
}
func (p *sudoVDADevice[H]) Available() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.handle == 0 {
		return p.openLocked() == nil
	}
	err := p.protocol()
	if isStaleSudoVDAError(err) {
		return p.reopenLocked(err) == nil
	}
	return err == nil
}
func (p *sudoVDADevice[H]) withDevice(ctx context.Context, op func() error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := p.openLocked(); err != nil {
		return err
	}
	err := op()
	if !isStaleSudoVDAError(err) {
		return err
	}
	if ctx.Err() != nil {
		p.resetHandleLocked()
		return ctx.Err()
	}
	if err = p.reopenLocked(err); err != nil {
		return err
	}
	if err = op(); err != nil {
		if isStaleSudoVDAError(err) {
			p.resetHandleLocked()
		}
		return fmt.Errorf("SudoVDA retry after reopen: %w", err)
	}
	return nil
}
func (p *sudoVDADevice[H]) call(ctx context.Context, code uint32, in *byte, ins uintptr, out *byte, outs uintptr) error {
	return p.withDevice(ctx, func() error { return p.control(p.handle, code, in, ins, out, outs) })
}
func (p *sudoVDADevice[H]) add(ctx context.Context, s VirtualDisplaySpec, params *sudoVDAAddParams) (out sudoVDAAddOut, err error) {
	err = p.withDevice(ctx, func() error {
		if s.RenderAdapter != nil && *s.RenderAdapter != (AdapterLUID{}) {
			hint := sudoVDASetRenderAdapterParams{*s.RenderAdapter}
			if err := p.control(p.handle, ioctlSetRenderAdapter, bytePtr(&hint), unsafe.Sizeof(hint), nil, 0); isStaleSudoVDAError(err) {
				return err
			}
		}
		return p.control(p.handle, ioctlAddVirtualDisplay, bytePtr(params), unsafe.Sizeof(*params), bytePtr(&out), unsafe.Sizeof(out))
	})
	return
}
func (p *sudoVDADevice[H]) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	return p.resetHandleLocked()
}
