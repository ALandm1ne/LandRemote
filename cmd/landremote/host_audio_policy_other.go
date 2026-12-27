//go:build !windows

package main

import "errors"

var errHostConsole = errors.New("audio: console verification unavailable")

func readHostConsole() (hostConsoleIdentity, error) {
	return hostConsoleIdentity{}, errHostConsole
}

func watchHostConsole(func()) (func(), error) {
	return nil, errHostConsole
}
