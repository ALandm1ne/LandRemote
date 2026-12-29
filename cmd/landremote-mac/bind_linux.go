// Linux builds are for CI tests only. Do not grant production network access.
package main

import (
	"context"
	rv "landremote/internal/rendezvous"
	"syscall"
)

func hardwarePorts(context.Context) (map[string]bool, error) { return nil, rv.ErrEgressUnverified }
func (link) bind(string, string, syscall.RawConn) error      { return rv.ErrEgressUnverified }
