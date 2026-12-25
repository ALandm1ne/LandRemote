//go:build windows

package main

import (
	"errors"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const runKey = `Software\Microsoft\Windows\CurrentVersion\Run`
const runValue = "LandRemoteApp"

type loginRegistry struct{}

func (loginRegistry) read() (string, error) {
	k, e := registry.OpenKey(registry.CURRENT_USER, runKey, registry.QUERY_VALUE)
	if errors.Is(e, registry.ErrNotExist) {
		return "", nil
	}
	if e != nil {
		return "", e
	}
	defer k.Close()
	v, _, e := k.GetStringValue(runValue)
	if errors.Is(e, registry.ErrNotExist) {
		return "", nil
	}
	return v, e
}

func (loginRegistry) write(cmd string) error {
	k, _, e := registry.CreateKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
	if e != nil {
		return e
	}
	defer k.Close()
	return k.SetStringValue(runValue, cmd)
}

func (loginRegistry) remove() error {
	k, e := registry.OpenKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
	if errors.Is(e, registry.ErrNotExist) {
		return nil
	}
	if e != nil {
		return e
	}
	defer k.Close()
	e = k.DeleteValue(runValue)
	if errors.Is(e, registry.ErrNotExist) {
		return nil
	}
	return e
}

func sameAutoCommand(stored, want string) bool {
	if stored == "" {
		return false
	}
	a, e := windows.DecomposeCommandLine(stored)
	if e != nil {
		return false
	}
	b, e := windows.DecomposeCommandLine(want)
	if e != nil || len(a) != len(b) || len(b) < 2 {
		return false
	}
	for i := range b {
		if i == 0 || i == len(b)-1 {
			if !strings.EqualFold(a[i], b[i]) {
				return false
			}
		} else if a[i] != b[i] {
			return false
		}
	}
	return true
}
