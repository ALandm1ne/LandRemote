//go:build windows

package main

import "landremote/internal/winservice"

func watchResidentStopEvent(name string, onSignal func()) (func(), error) {
	return winservice.WatchStopEvent(name, onSignal)
}
