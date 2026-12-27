//go:build !windows

package main

import (
	"context"
	"errors"
)

func standaloneAudioControl(context.Context, hostAudioRequest) (hostAudioStatus, error) {
	return unavailableAudio(), errHostConsole
}

func confirmRunAudio(context.Context) (func(), error) {
	return nil, errHostConsole
}

var errHostConsole = errors.New("audio: console verification unavailable")

func readHostConsole() (hostConsoleIdentity, error) {
	return hostConsoleIdentity{}, errHostConsole
}

func watchHostConsole(func()) (func(), error) {
	return nil, errHostConsole
}
