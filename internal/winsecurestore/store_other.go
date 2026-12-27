//go:build !windows

// Package winsecurestore provides no filesystem fallback outside Windows.
package winsecurestore

import (
	"errors"
	"fmt"

	"landremote/internal/managedstate"
)

var (
	ErrUnsupported = errors.New("protected machine state requires Windows")
	ErrUntrusted   = errors.New("untrusted machine object")
	ErrConflict    = errors.New("CURRENT changed")
	ErrBusy        = errors.New("machine lock busy")
)

type FileIdentity struct {
	VolumeSerialNumber uint32 `json:"volume_serial"`
	FileIndexHigh      uint32 `json:"file_index_high"`
	FileIndexLow       uint32 `json:"file_index_low"`
}

func (id FileIdentity) ManagedIdentity() managedstate.FileIdentity {
	return managedstate.FileIdentity{VolumeSerial: uint64(id.VolumeSerialNumber),
		FileID: fmt.Sprintf("%032x", uint64(id.FileIndexHigh)<<32|uint64(id.FileIndexLow))}
}

type ObjectKind uint8

const (
	Directory ObjectKind = iota + 1
	File
	MachineLock
)

type ObjectIdentity struct {
	File FileIdentity `json:"file"`
	Kind ObjectKind   `json:"kind"`
}
type VerifiedObject interface {
	Identity() ObjectIdentity
	Close() error
}
type Binding struct {
	InstallationID string                    `json:"installation_id"`
	CreatedAtUnix  int64                     `json:"created_at_unix"`
	Origin         string                    `json:"origin"`
	Parent         FileIdentity              `json:"parent"`
	Objects        map[string]ObjectIdentity `json:"objects"`
}
type LegacyDomain struct {
	Directory string
	Parent    FileIdentity
	Lock      FileIdentity
}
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

type Store struct{}
type Activity struct{}
type Maintenance struct{}

func CreateStore(string) (*Store, error)                           { return nil, ErrUnsupported }
func OpenStore(Binding) (*Store, error)                            { return nil, ErrUnsupported }
func (*Store) Binding() Binding                                    { return Binding{} }
func (*Store) StageObject(string, []byte) error                    { return ErrUnsupported }
func (*Store) ReadObject(string) ([]byte, error)                   { return nil, ErrUnsupported }
func (*Store) StageManifest(string, []byte) error                  { return ErrUnsupported }
func (*Store) ReadManifest(string) ([]byte, error)                 { return nil, ErrUnsupported }
func (*Store) RecordTransaction(string, []byte) error              { return ErrUnsupported }
func (*Store) ReadTransaction(string) ([]byte, error)              { return nil, ErrUnsupported }
func (*Store) PublishCurrent([]byte, []byte) error                 { return ErrUnsupported }
func (*Store) ReadCurrent() ([]byte, error)                        { return nil, ErrUnsupported }
func (*Store) Exclusive(LockName) (VerifiedObject, error)          { return nil, ErrUnsupported }
func (*Store) Admit(func() error, func() error) (*Activity, error) { return nil, ErrUnsupported }
func (*Store) BeginMaintenance([]LegacyDomain, func() error, func() error) (*Maintenance, error) {
	return nil, ErrUnsupported
}
func (*Store) Close() error                       { return ErrUnsupported }
func (*Activity) TryReconnect(func() error) error { return ErrUnsupported }
func (*Activity) Close() error                    { return ErrUnsupported }
func BeginCutover([]LegacyDomain, func() error, func() error) (*Maintenance, error) {
	return nil, ErrUnsupported
}
func (*Maintenance) ReleaseActive() error                     { return ErrUnsupported }
func (*Maintenance) CreateReplacement(string) (*Store, error) { return nil, ErrUnsupported }
func (*Maintenance) ReadLegacy(FileIdentity, string, FileIdentity) (managedstate.SourceFile, error) {
	return managedstate.SourceFile{}, ErrUnsupported
}
func (*Maintenance) AcquireActive(func() error, func() error) error { return ErrUnsupported }
func (*Maintenance) RetireLegacy(FileIdentity, string, FileIdentity, string) error {
	return ErrUnsupported
}
func (*Maintenance) Close() error { return ErrUnsupported }
