package main

import (
	"crypto/ed25519"

	"landremote/internal/input"
	"landremote/internal/managedstate"
	"landremote/internal/rendezvous"
)

// The worker projects one committed generation. The service independently
// checks that same generation and the current deny floor on every admission.
// This projection has neither a standalone filename nor a writer.
type b2PeerView struct {
	controllers map[string]managedstate.Peer
	live        func() bool
}

func (v *b2PeerView) allowed(id string) (rendezvous.PeerRecord, ed25519.PublicKey, error) {
	p, ok := v.controllers[id]
	if !ok || p.DeviceID != id || p.Revoked || !rendezvous.CanBeControlledBy(p.Role) || v.live == nil || !v.live() {
		return rendezvous.PeerRecord{}, nil, errManagedUnavailable
	}
	rec := rendezvous.PeerRecord{DeviceID: id, PubKey: p.PubKey, Label: p.Label, Role: p.Role, PairedAt: p.PairedAt, RevokedEpoch: p.RevokedEpoch, Revoked: new(bool)}
	key, err := rec.PublicKey()
	if err != nil {
		return rendezvous.PeerRecord{}, nil, err
	}
	return rec, key, nil
}

func (cfg *PairedVideoHostConfig) managedHost() bool {
	return cfg.Resident != nil && cfg.Resident.execution != nil
}

func (cfg *PairedVideoHostConfig) controlPolicy() error {
	if !cfg.managedHost() {
		return cfg.Policy.check()
	}
	if !cfg.localControlAllowed() || cfg.desktopState() != hostOrdinaryDesktop {
		return errRevoked
	}
	return nil
}

func (cfg *PairedVideoHostConfig) createHostInput(mode string, log func(string)) (*pairedHostInput, error) {
	if !cfg.managedHost() {
		return newPairedHostInput(cfg.Source, mode, cfg.Policy, cfg.LiveDevice, cfg.Fixture, log)
	}
	if cfg.controlPolicy() != nil || mode != "desktop" || cfg.LiveDevice == nil {
		return nil, errRevoked
	}
	device := cfg.LiveDevice()
	if device == nil {
		return nil, input.ErrDevice
	}
	return &pairedHostInput{dev: device, log: log}, nil
}

// input.Device.ReleaseAll has no return value. Submit the corresponding UP
// edges synchronously first, so a short native write cannot produce a clean
// receipt. The underlying device still owns all fallback neutralization.
// Access is serialized by input.Host, and the drain owner reads after join.
type b2InputDevice struct {
	input.Device
	held                          map[input.Event]bool
	locks                         input.LockDevice
	lockOwned, lockFailed, failed bool
}

func (d *b2InputDevice) Apply(e input.Event) error {
	err := d.Device.Apply(e)
	if e.Kind == input.Key || e.Kind == input.Button {
		up := input.Event{Kind: e.Kind, Code: e.Code}
		if e.Down {
			if d.held == nil {
				d.held = make(map[input.Event]bool)
			}
			d.held[up] = true
		} else if err == nil {
			delete(d.held, up)
		}
	}
	return err
}

func (d *b2InputDevice) ReleaseAll() {
	for up := range d.held {
		if d.Device.Apply(up) != nil {
			d.failed = true
		}
	}
	clear(d.held)
	d.Device.ReleaseAll()
}

func (d *b2InputDevice) SyncLockKeys(keys input.LockKeys) error {
	d.lockOwned = true
	err := d.locks.SyncLockKeys(keys)
	d.lockFailed = d.lockFailed || err != nil
	return err
}

func (d *b2InputDevice) RestoreLockKeys() error {
	err := d.locks.RestoreLockKeys()
	d.lockOwned = false
	d.lockFailed = d.lockFailed || err != nil
	return err
}

func (d *b2InputDevice) receipts() ReleaseReceipts {
	return ReleaseReceipts{InputNeutral: !d.failed && !d.lockFailed && len(d.held) == 0,
		LockKeysRestored: !d.lockFailed && !d.lockOwned}
}
