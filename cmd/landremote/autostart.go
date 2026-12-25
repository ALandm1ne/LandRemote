package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// Missing value is returned as an empty command. The UI never overwrites an
// unrelated value when merely inspecting the checkbox.
type autostartStore interface {
	read() (string, error)
	write(string) error
	remove() error
}

func autoCommand(exe, dir string, gui bool) (string, error) {
	if !filepath.IsAbs(exe) || !filepath.IsAbs(dir) || strings.ContainsAny(exe+dir, "\"\x00") {
		return "", errors.New("autostart requires absolute paths")
	}
	sub := " app"
	if gui {
		sub = ""
	}
	quote := func(s string) string {
		tail := len(s) - len(strings.TrimRight(s, "\\"))
		return "\"" + s + strings.Repeat("\\", tail) + "\""
	}
	return fmt.Sprintf("%s%s --background --state-dir %s", quote(filepath.Clean(exe)), sub, quote(filepath.Clean(dir))), nil
}

func autoEnabled(s autostartStore, cmd string) (bool, error) {
	v, e := s.read()
	return sameAutoCommand(v, cmd), e
}

func setAuto(s autostartStore, cmd string, on bool) error {
	if on {
		return s.write(cmd)
	}
	return s.remove()
}
