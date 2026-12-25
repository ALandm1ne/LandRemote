//go:build !windows

package main

import "path/filepath"

func withHostClipboardPolicy(dir string, use func(string) error) error {
	return use(filepath.Join(dir, hostClipboardPolicyName))
}
