//go:build !windows

package main

import "context"

func residentSASSender(string) func(context.Context) error { return nil }
