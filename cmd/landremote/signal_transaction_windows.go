package main

import (
	"context"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/windows"
	"landremote/internal/rendezvous"
	"landremote/internal/winsecurestore"
)

func readStandaloneSignalFile(dir, name string, limit int) ([]byte, error) {
	root, err := signalStatePath(dir)
	if err != nil {
		return nil, errSignalConfig
	}
	return winsecurestore.ReadSignalFile(root, name, limit)
}

// canonicalStorePath returns the local DOS path with an extended-length
// prefix. Accept only that drive-letter form, never UNC or device paths.
func signalStatePath(dir string) (string, error) {
	if strings.HasPrefix(dir, `\\?\`) {
		dir = dir[4:]
		if len(dir) < 3 || dir[1:3] != `:\` || filepath.Clean(dir) != dir {
			return "", errSignalConfig
		}
	}
	return filepath.Abs(dir)
}

func openStandaloneSignalFiles(ctx context.Context, dir, secrets string) (signalFiles, error) {
	return winsecurestore.OpenSignalFiles(ctx, dir, secrets)
}

func standaloneSignalOwner() bool {
	probe, _ := processProbe(nil)
	return DetectManagedMode(probe) == Standalone
}

func signalSubject(namespace string, managed bool) (string, error) {
	sid, err := signalProcessSID()
	if err != nil || managed != sid.IsWellKnown(windows.WinLocalSystemSid) {
		return "", errSignalSecret
	}
	return signalDigest([]byte("LandRemote/signaling/v2\x00" + strings.ToLower(namespace) + "\x00" + sid.String())), nil
}

// The lease is bound to the protected installation's directory FileID.
// The worker and Session 0 use the same LocalSystem DPAPI scope.
func managedSignalStore(machine *winsecurestore.Store) signalStore {
	binding := machine.Binding()
	subject := func() (string, error) {
		p, loc := processProbe(startupArgs)
		mode := DetectManagedMode(p)
		if loc.ID != binding.InstallationID || loc.State != "active" || !(p.Role == managerRole && mode == Maintenance || p.Role == workerRole && mode == ManagedWorker) {
			return "", errManagedUnavailable
		}
		return signalSubject("LandRemoteService/signaling/"+binding.InstallationID, true)
	}
	return signalStore{
		subject: subject,
		open: func(ctx context.Context) (signalFiles, error) {
			if _, err := subject(); err != nil {
				return nil, err
			}
			return machine.OpenSignalFiles(ctx)
		},
	}
}

// The original B2 generation is the only fallback, and only if the
// installation has no signaling file. Do not resolve any user paths.
func managedWorkerSignal(ctx context.Context) (*signalRuntimeSnapshot, error) {
	probe, loc := processProbe(startupArgs)
	if DetectManagedMode(probe) == Standalone {
		return nil, nil
	}
	if DetectManagedMode(probe) != ManagedWorker {
		return nil, errManagedUnavailable
	}
	machine, err := openMachineStore(loc)
	if err != nil {
		return nil, errManagedUnavailable
	}
	transferred := false
	defer func() {
		if !transferred {
			machine.Close()
		}
	}()
	// Decide absence under the writer lock, together with journal recovery.
	r, err := managedSignalStore(machine).startRuntime(ctx)
	if err != nil {
		return nil, err
	}
	if r.State != rendezvous.ConfigStateConfigured {
		r.release()
		if r.State == rendezvous.ConfigStateAbsent {
			return nil, nil
		}
		return nil, errMissingSignal
	}
	release := r.release
	r.release = sync.OnceFunc(func() { release(); machine.Close() })
	transferred = true
	return &r, nil
}
