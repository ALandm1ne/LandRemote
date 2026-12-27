//go:build !windows

package main

func sampleAdapters(*AdapterSnapshot) error { return ErrEgressUnverified }
func networkRouteKeys() ([]string, error)   { return nil, ErrEgressUnverified }
