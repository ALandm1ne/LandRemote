//go:build !windows

package main

import (
	"context"
	"errors"
)

func inspectFirewall() firewallHealth       { return unknownFirewall() }
func elevateFirewall(context.Context) error { return errors.New("Windows firewall unavailable") }
