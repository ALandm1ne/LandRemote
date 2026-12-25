//go:build windows && cgo && landremote_gui

package main

// The native media build uses an external linker. Select the PE subsystem at
// the linker as well; hiding a console from main would be too late at login.

// #cgo LDFLAGS: -Wl,--subsystem,windows
import "C"
