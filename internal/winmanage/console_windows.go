package winmanage

import (
	"context"
	"math"
	"sync"

	"golang.org/x/sys/windows"
)

const UnknownConsole = ^uint32(0)

// ConsoleUser is supplied by the supervisor's physical console notifications.
// Unknown, Locked and Switching all fence the old login immediately.
type ConsoleUser struct {
	SessionID         uint32
	UserSID, LogonSID string
	AuthID            uint64
	Locked, Switching bool
}

type consoleLease struct {
	ConsoleUser
	epoch  uint64
	ctx    context.Context
	cancel context.CancelFunc
}

type Console struct {
	mu    sync.Mutex
	lease consoleLease
}

func (u ConsoleUser) valid() bool {
	return u.SessionID != 0 && u.SessionID != UnknownConsole && !u.Locked && !u.Switching &&
		u.UserSID != "" && u.LogonSID != "" && u.AuthID != 0
}

// Update cancels all listeners and connections bound to a previous login.
// The next Serve must rebuild the DACL from the new logon SID.
func (c *Console) Update(u ConsoleUser) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lease.epoch != 0 && u == c.lease.ConsoleUser && (!u.valid() || c.lease.ctx.Err() == nil) {
		return c.lease.epoch
	}
	if c.lease.cancel != nil {
		c.lease.cancel()
	}
	if c.lease.epoch == math.MaxUint64 {
		c.lease.ConsoleUser = ConsoleUser{SessionID: UnknownConsole}
		return 0
	}
	c.lease = consoleLease{ConsoleUser: u, epoch: c.lease.epoch + 1}
	c.lease.ctx, c.lease.cancel = context.WithCancel(context.Background())
	if !u.valid() {
		c.lease.cancel()
	}
	return c.lease.epoch
}

// Invalidate fences the login even if a replacement Worker observes the same SID.
func (c *Console) Invalidate() { c.Update(ConsoleUser{SessionID: UnknownConsole}) }

func (c *Console) acquire() (consoleLease, error) {
	if c == nil {
		return consoleLease{}, ErrIdentity
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	l := c.lease
	if !l.current() {
		return consoleLease{}, ErrIdentity
	}
	return l, nil
}

func (l consoleLease) current() bool {
	if !l.valid() || l.epoch == 0 || l.ctx == nil || l.ctx.Err() != nil {
		return false
	}
	if windows.WTSGetActiveConsoleSessionId() != l.SessionID {
		// A transition may precede its session notification. Do not let
		// the same numeric SessionID later resurrect the old lease.
		if l.cancel != nil {
			l.cancel()
		}
		return false
	}
	return true
}
