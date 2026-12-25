//go:build !windows

package main

import (
	"context"
	"landremote/internal/winclipboard"
)

func clipboardAgentCommand(context.Context, []string) error { return errAgent }
func nativeClipboard(context.Context, winclipboard.Options, bool, clipboardSend) (sessionWatcher, error) {
	return nil, errAgent
}
