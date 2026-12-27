package winsecurestore

import (
	"errors"
	"io/fs"
	"slices"
	"sync"

	"golang.org/x/sys/windows"
)

const (
	activeByte    = 0
	admissionByte = 1
)

// LockName denotes purpose, never an arbitrary caller-supplied path.
type LockName string

const (
	StateLock           LockName = "state.lock"
	InstallLock         LockName = "install.lock"
	ActivityLock        LockName = "session-activity.lock"
	CutoverLock         LockName = "cutover.lock"
	MigrationLock       LockName = "migration.lock"
	UpdateLock          LockName = "updates/update.lock"
	RecoveryLock        LockName = "state/recovery/recovery.lock"
	TrustStateLock      LockName = "release-trust/state.lock"
	TrustRefreshLock    LockName = "release-trust/refresh.lock"
	SignalLock          LockName = "signaling/signal-config.lock"
	AudioPolicyLock     LockName = "audio/audio-policy.lock"
	DisplayOwnerLock    LockName = "display/display-owner.lock"
	DisplayRecoveryLock LockName = "display/display-recovery.lock"
)

var lockNames = [...]LockName{
	StateLock, InstallLock, ActivityLock, CutoverLock, MigrationLock, UpdateLock,
	RecoveryLock, TrustStateLock, TrustRefreshLock, SignalLock, AudioPolicyLock,
	DisplayOwnerLock, DisplayRecoveryLock,
}

func (s *Store) lockKey(name LockName) string {
	if name == ActivityLock {
		return coordRoot + "/" + s.binding.InstallationID + "/" + string(name)
	}
	return serviceRoot + "/" + string(name)
}

type byteLock struct {
	file    *object
	held    [2]bool
	parents pins
	owner   *Store
}

// openLock requires s.mu. Each activity gets its own file object.
func (s *Store) openLock(name LockName) (*byteLock, error) {
	if !slices.Contains(lockNames[:], name) {
		return nil, fs.ErrInvalid
	}
	key := s.lockKey(name)
	dir, leaf := splitKey(key)
	parent, err := s.directory(dir)
	if err != nil {
		return nil, err
	}
	want := s.binding.Objects[key]
	file, err := machineChild(parent, leaf, MachineLock, fileWrite, false, &want)
	if err != nil {
		return nil, err
	}
	return &byteLock{file: file}, nil
}

func (s *Store) lease(name LockName) (*byteLock, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, err := s.openLock(name)
	if err != nil {
		return nil, err
	}
	s.leases++
	l.owner = s
	return l, nil
}

func (l *byteLock) take(offset uint32, exclusive bool) error {
	if l.held[offset] {
		return ErrBusy
	}
	// In particular S1 on reconnect is never queued behind an X1 holder
	// waiting for this activity's S0. All paths fail fast on contention.
	flags := uint32(windows.LOCKFILE_FAIL_IMMEDIATELY)
	if exclusive {
		flags |= windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	err := windows.LockFileEx(l.file.h, flags, 0, 1, 0, &windows.Overlapped{Offset: offset})
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return errors.Join(ErrBusy, err)
	}
	if err == nil {
		l.held[offset] = true
	}
	return err
}

func (l *byteLock) release(offset uint32) error {
	if !l.held[offset] {
		return nil
	}
	if err := windows.UnlockFileEx(l.file.h, 0, 1, 0, &windows.Overlapped{Offset: offset}); err != nil {
		return err
	}
	l.held[offset] = false
	return nil
}

func (l *byteLock) close() error {
	err := errors.Join(l.release(activeByte), l.release(admissionByte), l.file.Close(), l.parents.close())
	if s := l.owner; s != nil {
		s.mu.Lock()
		s.leases--
		s.mu.Unlock()
		l.owner = nil
	}
	return err
}

type exclusiveLease struct {
	id    ObjectIdentity
	close func() error
}

func (l *exclusiveLease) Close() error             { return l.close() }
func (l *exclusiveLease) Identity() ObjectIdentity { return l.id }

// Exclusive obtains one of the independent coordination locks. Activity
// cannot bypass the two-byte protocol; state serialization is internal.
func (s *Store) Exclusive(name LockName) (VerifiedObject, error) {
	if name == ActivityLock || name == StateLock {
		return nil, fs.ErrInvalid
	}
	l, err := s.lease(name)
	if err != nil {
		return nil, err
	}
	if err := l.take(activeByte, true); err != nil {
		return nil, errors.Join(err, l.close())
	}
	return &exclusiveLease{id: l.file.id, close: sync.OnceValue(l.close)}, nil
}

type Activity struct {
	mu     sync.Mutex
	lock   *byteLock
	denied bool
}

// Admit performs S1 -> check -> S0 -> register -> release S1. Registration
// must atomically record the verified principal, process, operation and epoch.
func (s *Store) Admit(check, register func() error) (*Activity, error) {
	l, err := s.lease(ActivityLock)
	if err != nil {
		return nil, err
	}
	return admit(l, check, register)
}

func admit(l *byteLock, check, register func() error) (*Activity, error) {
	if check == nil || register == nil {
		return nil, errors.Join(fs.ErrInvalid, l.close())
	}
	err := l.take(admissionByte, false)
	if err == nil {
		err = check()
	}
	if err == nil {
		err = l.take(activeByte, false)
	}
	if err == nil {
		err = register()
	}
	if err == nil {
		err = l.release(admissionByte)
	}
	if err != nil {
		return nil, errors.Join(err, l.close())
	}
	return &Activity{lock: l}, nil
}

// TryReconnect seals the lease on any failure. S0 remains held until Close
// after execution revocation and verified physical/resource cleanup.
func (a *Activity) TryReconnect(check func() error) error {
	if !a.mu.TryLock() {
		return ErrBusy
	}
	defer a.mu.Unlock()
	if a.denied || a.lock == nil || !a.lock.held[activeByte] {
		return fs.ErrClosed
	}
	a.denied = true
	if check == nil {
		return fs.ErrInvalid
	}
	if err := a.lock.take(admissionByte, false); err != nil {
		return err
	}
	err := errors.Join(check(), a.lock.release(admissionByte))
	a.denied = err != nil
	return err
}

// Close is called after cleanup, never on lease expiry alone.
func (a *Activity) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.lock == nil {
		return nil
	}
	l := a.lock
	a.lock = nil
	return l.close()
}

type Maintenance struct {
	mu      sync.Mutex
	install VerifiedObject
	domains []*byteLock
	active  bool
	sources map[sourceKey]*object
}

// BeginMaintenance first obtains the installation exclusive, then every X1
// in physical identity order. verifyDrain checks authorization, old process
// exit, neutralization and physical cleanup. After all X0s, recheck validates
// the transaction again before permitting writes.
func (s *Store) BeginMaintenance(legacy []LegacyDomain, verifyDrain, recheck func() error) (*Maintenance, error) {
	install, err := s.Exclusive(InstallLock)
	if err != nil {
		return nil, err
	}
	current, err := s.lease(ActivityLock)
	if err != nil {
		return nil, errors.Join(err, install.Close())
	}
	return beginMaintenance(install, []*byteLock{current}, legacy, verifyDrain, recheck)
}

// BeginCutover requires an already-held installer exclusive and all old
// domains from the protected preflight. The caller keeps that exclusive
// through retirement. No replacement object is created by this function.
func BeginCutover(legacy []LegacyDomain, verifyDrain, recheck func() error) (*Maintenance, error) {
	if len(legacy) == 0 {
		return nil, fs.ErrInvalid
	}
	return beginMaintenance(nil, nil, legacy, verifyDrain, recheck)
}

func beginMaintenance(install VerifiedObject, domains []*byteLock, legacy []LegacyDomain, verifyDrain, recheck func() error) (*Maintenance, error) {
	m := &Maintenance{install: install, domains: domains, sources: make(map[sourceKey]*object)}
	if err := m.pinLegacyDomains(legacy); err != nil {
		return nil, errors.Join(err, m.Close())
	}
	slices.SortFunc(m.domains, func(a, b *byteLock) int { return a.file.id.File.compare(b.file.id.File) })
	for _, l := range m.domains {
		if err := l.take(admissionByte, true); err != nil {
			return nil, errors.Join(err, m.Close())
		}
	}
	if err := m.AcquireActive(verifyDrain, recheck); err != nil {
		return nil, errors.Join(err, m.Close())
	}
	return m, nil
}

func (m *Maintenance) releaseActive() error {
	m.active = false
	var err error
	for i := len(m.domains) - 1; i >= 0; i-- {
		err = errors.Join(err, m.domains[i].release(activeByte))
	}
	return err
}

// ReleaseActive permits a controlled recovery handoff; X1 is retained.
func (m *Maintenance) ReleaseActive() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.active {
		return fs.ErrInvalid
	}
	return m.releaseActive()
}

func (m *Maintenance) AcquireActive(verifyDrain, recheck func() error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active || len(m.domains) == 0 || verifyDrain == nil || recheck == nil {
		return fs.ErrInvalid
	}
	if err := verifyDrain(); err != nil {
		return err
	}
	for _, l := range m.domains {
		if err := l.take(activeByte, true); err != nil {
			return errors.Join(err, m.releaseActive())
		}
	}
	if err := recheck(); err != nil {
		return errors.Join(err, m.releaseActive())
	}
	m.active = true
	return nil
}

// Close only releases kernel locks. Admission still depends on the durable
// transaction and service authorization gate after exit, crash or restart.
func (m *Maintenance) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var err error
	for _, source := range m.sources {
		err = errors.Join(err, source.Close())
	}
	m.sources = nil
	err = errors.Join(err, m.releaseActive())
	for i := len(m.domains) - 1; i >= 0; i-- {
		err = errors.Join(err, m.domains[i].close())
	}
	m.domains = nil
	if m.install != nil {
		err = errors.Join(err, m.install.Close())
		m.install = nil
	}
	return err
}
