package main

import (
	"errors"

	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
)

type ManagedMode uint8

const (
	Unknown ManagedMode = iota
	Standalone
	ManagedClient
	ManagedWorker
	ManagedUnavailable
	Maintenance
	RecoveryRequired
	UpgradeRequired
)

type presence uint8

const (
	undetermined presence = iota
	absent
	present
)

type startupRole uint8

const (
	clientRole startupRole = iota + 1
	workerRole
	managerRole
	offlineRole
)

// ModeProbe contains observations, never paths to discover or callbacks into
// the legacy host. Absence must be positively established by both probes.
// RootError is supplied only by a trusted reader (or authenticated status).
type ModeProbe struct {
	Anchor, Service                                     presence
	Role                                                startupRole
	InstallationID, ServiceInstallationID               string
	SupportedImage, ProtectedAnchor                     bool
	ServiceRunning, ServiceStarting, MaintenancePending bool
	MinimumReader                                       uint32
	ProbeError, RootError                               error
}

func DetectManagedMode(p ModeProbe) ManagedMode {
	switch {
	case errors.Is(p.RootError, managedstate.ErrUpgrade) || p.MinimumReader > managedstate.MinimumReader:
		return UpgradeRequired
	case p.RootError != nil:
		return RecoveryRequired
	case p.ProbeError != nil:
		return ManagedUnavailable
	case p.Anchor == undetermined || p.Service == undetermined || p.Role == 0:
		return Unknown
	case p.Role > offlineRole || p.Service > present || p.ServiceRunning && p.ServiceStarting ||
		p.Service == absent && (p.ServiceInstallationID != "" || p.ServiceRunning || p.ServiceStarting):
		return RecoveryRequired
	case p.Anchor == absent && p.Service == absent:
		if p.Role == clientRole && p.InstallationID == "" && !p.MaintenancePending &&
			!p.ProtectedAnchor && !p.SupportedImage && p.MinimumReader == 0 {
			return Standalone
		}
		return RecoveryRequired
	case p.Anchor != present || !p.ProtectedAnchor || !manageipc.ValidID(p.InstallationID) ||
		p.MinimumReader != managedstate.MinimumReader || !p.SupportedImage:
		return RecoveryRequired
	case p.Service == present && p.InstallationID != p.ServiceInstallationID:
		return RecoveryRequired
	case p.MaintenancePending:
		return Maintenance
	case p.Service != present:
		return RecoveryRequired
	case p.Role == managerRole && (p.ServiceStarting || p.ServiceRunning):
		// The manager has no desktop role. It starts closed, verifies CURRENT
		// and the runtime journal, then admits only authenticated channels.
		return Maintenance
	case !p.ServiceRunning:
		return ManagedUnavailable
	case p.Role == workerRole:
		return ManagedWorker
	case p.Role == clientRole:
		return ManagedClient
	default:
		return RecoveryRequired
	}
}

var errManagedUnavailable = errors.New("managed service unavailable")

// Only the positive Standalone case may fall through to the legacy CLI.
// Discovery, identity provisioning and writable probes all live behind it.
func selectStartup(p ModeProbe, standalone func() error, managed func(ManagedMode) error) error {
	mode := DetectManagedMode(p)
	switch mode {
	case Standalone:
		return standalone()
	case ManagedClient, ManagedWorker, Maintenance:
		return managed(mode)
	case UpgradeRequired:
		return managedstate.ErrUpgrade
	case RecoveryRequired:
		return managedstate.ErrRecovery
	default:
		return errManagedUnavailable
	}
}
