//go:build !windows

package main

import "errors"

func acquireAudioMutex(string) (audioRouteMutex, error) {
	return 0, errors.New("machine audio permit unavailable on this platform")
}

func (audioRouteMutex) close() {}
