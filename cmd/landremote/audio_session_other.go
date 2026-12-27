//go:build !windows

package main

import "context"

// Non-Windows builds have no native playback session.
func watchAudioSession(context.Context, *audioControl) {}
