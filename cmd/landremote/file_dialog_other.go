//go:build !windows

package main

import "context"

func pickLocalFiles(context.Context) []string { return nil }
