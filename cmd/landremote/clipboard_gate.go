package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
)

// The controller has no host input lease. Keep its desktop generation
// independent of input presentation, including when the peer is at Winlogon.
type clipboardDesktopGate struct {
	mu       sync.Mutex
	station  func() bool
	desktop  func() string
	revision uint64
	ordinary bool
}

func (g *clipboardDesktopGate) current() uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.station == nil || g.desktop == nil || !g.station() || g.desktop() != hostOrdinaryDesktop {
		g.ordinary = false
		return 0
	}
	if !g.ordinary {
		g.revision++
		g.ordinary = true
	}
	return g.revision
}

func (b *sharingBackend) controllerGate() func() uint64 {
	return (&clipboardDesktopGate{station: b.interactiveStation, desktop: b.desktopState}).current
}

type hostClipboardPolicy struct {
	Allowed *bool `json:"allowInboundClipboard"`
}

var errHostPolicy = errors.New("host clipboard policy unavailable")

func readHostClipboardAllowed(dir string) (bool, error) {
	var allowed bool
	err := withHostClipboardPolicy(dir, func(path string) error {
		f, err := os.Open(path)
		if errors.Is(err, os.ErrNotExist) {
			allowed = true
			return nil
		}
		if err != nil {
			return errHostPolicy
		}
		defer f.Close()
		data, err := io.ReadAll(io.LimitReader(f, 4097))
		var policy hostClipboardPolicy
		if err != nil || len(data) > 4096 || json.Unmarshal(data, &policy) != nil || policy.Allowed == nil {
			return errHostPolicy
		}
		allowed = *policy.Allowed
		return nil
	})
	return allowed && err == nil, err
}

func setHostClipboardAllowed(dir string, enabled bool) error {
	err := withHostClipboardPolicy(dir, func(path string) error {
		if err := prepareUpdateDir(filepath.Dir(path)); err != nil {
			return err
		}
		f, err := os.CreateTemp(filepath.Dir(path), ".host-clipboard-*")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		err = json.NewEncoder(f).Encode(hostClipboardPolicy{&enabled})
		if e := f.Close(); err == nil {
			err = e
		}
		if err != nil {
			return err
		}
		return publishPolicy(f.Name(), path)
	})
	if err != nil {
		return errHostPolicy
	}
	hostClipboardEpochs.Range(func(key, _ any) bool {
		key.(*sharingEpoch).refreshHostPolicy()
		return true
	})
	return nil
}

const hostClipboardPolicyName = "host-clipboard-policy.json"
