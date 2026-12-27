//go:build !windows

package main

import (
	"net/netip"
	"syscall"
)

func verifyDestinationRoute(EgressBinding, netip.Addr) error { return ErrEgressUnverified }
func bindEgress(syscall.RawConn, EgressBinding) error        { return ErrEgressUnverified }
