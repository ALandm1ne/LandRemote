//go:build windows

package winservice

import (
	"errors"
	"fmt"
	"math"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	sasPolicyRegPath   = `SOFTWARE\Microsoft\Windows\CurrentVersion\Policies\System`
	sasPolicyValueName = "SoftwareSASGeneration"
)

type sasOps struct {
	readPolicy   func() (uint32, bool, error)
	writePolicy  func(uint32) error
	deletePolicy func() error
	sendSAS      func(asUser bool) error
	audit        func(string)
}

// WindowsSASBackend binds SoftwareSASGeneration and sas.dll!SendSAS lazily.
// Constructing it performs no registry I/O and loads no DLLs.
type WindowsSASBackend struct {
	ops sasOps
}

var _ SASBackend = (*WindowsSASBackend)(nil)

func NewWindowsSASBackend(audit func(string)) *WindowsSASBackend {
	sasDLL := windows.NewLazySystemDLL("sas.dll")
	sendSASProc := sasDLL.NewProc("SendSAS")
	return &WindowsSASBackend{
		ops: sasOps{
			readPolicy:   readWindowsSASPolicy,
			writePolicy:  writeWindowsSASPolicy,
			deletePolicy: deleteWindowsSASPolicy,
			sendSAS: func(asUser bool) error {
				if err := sendSASProc.Find(); err != nil {
					return fmt.Errorf("load sas.dll!SendSAS: %w", err)
				}
				var arg uintptr
				if asUser {
					arg = 1
				}
				_, _, _ = sendSASProc.Call(arg)
				return nil
			},
			audit: audit,
		},
	}
}

func (b *WindowsSASBackend) ReadPolicy() (uint32, bool, error) {
	if b == nil || b.ops.readPolicy == nil {
		return 0, false, errors.New("missing SAS policy reader")
	}
	return b.ops.readPolicy()
}

func (b *WindowsSASBackend) WritePolicy(value uint32) error {
	if b == nil || b.ops.writePolicy == nil {
		return errors.New("missing SAS policy writer")
	}
	return b.ops.writePolicy(value)
}

func (b *WindowsSASBackend) DeletePolicy() error {
	if b == nil || b.ops.deletePolicy == nil {
		return errors.New("missing SAS policy deleter")
	}
	return b.ops.deletePolicy()
}

func (b *WindowsSASBackend) SendSAS(asUser bool) error {
	if b == nil || b.ops.sendSAS == nil {
		return errors.New("missing SendSAS implementation")
	}
	return b.ops.sendSAS(asUser)
}

func (b *WindowsSASBackend) Audit(event string) {
	if b != nil && b.ops.audit != nil {
		b.ops.audit(event)
	}
}

func readWindowsSASPolicy() (uint32, bool, error) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, sasPolicyRegPath, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	defer k.Close()
	val, valType, err := k.GetIntegerValue(sasPolicyValueName)
	if errors.Is(err, registry.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if valType != registry.DWORD || val > math.MaxUint32 {
		return 0, false, fmt.Errorf("unexpected %s registry type %d", sasPolicyValueName, valType)
	}
	return uint32(val), true, nil
}

func writeWindowsSASPolicy(value uint32) error {
	k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, sasPolicyRegPath, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	return k.SetDWordValue(sasPolicyValueName, value)
}

func deleteWindowsSASPolicy() error {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, sasPolicyRegPath, registry.SET_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer k.Close()
	if err := k.DeleteValue(sasPolicyValueName); err != nil && !errors.Is(err, registry.ErrNotExist) {
		return err
	}
	return nil
}
