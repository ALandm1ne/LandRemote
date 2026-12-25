//go:build !windows

package main

import "errors"

func watchResidentStopEvent(name string, _ func()) (func(), error) {
	if name != "" {
		return nil, errors.New("stop-event is supported on Windows only")
	}
	return func() {}, nil
}
