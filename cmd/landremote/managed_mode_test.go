package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
)

func TestManagedModeBeforeStateDiscovery(t *testing.T) {
	id := manageipc.NewID()
	installed := ModeProbe{Anchor: present, Service: present, Role: clientRole,
		InstallationID: id, ServiceInstallationID: id, MinimumReader: managedstate.MinimumReader,
		ProtectedAnchor: true, SupportedImage: true, ServiceRunning: true}
	for _, tc := range []struct {
		name   string
		change func(*ModeProbe)
		want   ManagedMode
	}{
		{"client", func(*ModeProbe) {}, ManagedClient},
		{"worker", func(p *ModeProbe) { p.Role = workerRole }, ManagedWorker},
		{"service", func(p *ModeProbe) { p.Role = managerRole; p.ServiceRunning = false; p.ServiceStarting = true }, Maintenance},
		{"offline", func(p *ModeProbe) { p.MaintenancePending = true; p.Role = offlineRole; p.ServiceRunning = false }, Maintenance},
		{"stopped", func(p *ModeProbe) { p.ServiceRunning = false }, ManagedUnavailable},
		{"denied", func(p *ModeProbe) { p.ProbeError = os.ErrPermission }, ManagedUnavailable},
		{"unprotected", func(p *ModeProbe) { p.ProtectedAnchor = false }, RecoveryRequired},
		{"conflict", func(p *ModeProbe) { p.ServiceInstallationID = manageipc.NewID() }, RecoveryRequired},
		{"image", func(p *ModeProbe) { p.SupportedImage = false }, RecoveryRequired},
		{"missing SCM", func(p *ModeProbe) { p.Service = absent }, RecoveryRequired},
		{"missing anchor", func(p *ModeProbe) { p.Anchor = absent }, RecoveryRequired},
		{"corrupt root", func(p *ModeProbe) { p.RootError = managedstate.ErrRecovery }, RecoveryRequired},
		{"reader", func(p *ModeProbe) { p.MinimumReader++ }, UpgradeRequired},
		{"manifest reader", func(p *ModeProbe) { p.RootError = managedstate.ErrUpgrade }, UpgradeRequired},
		{"unknown", func(p *ModeProbe) { *p = ModeProbe{} }, Unknown},
		{"unknown role", func(p *ModeProbe) { p.Role = 99 }, RecoveryRequired},
		{"ambiguous SCM state", func(p *ModeProbe) { p.ServiceStarting = true }, RecoveryRequired},
		{"only image evidence", func(p *ModeProbe) {
			*p = ModeProbe{Role: clientRole, Anchor: absent, Service: absent, SupportedImage: true}
		}, RecoveryRequired},
		{"absent with stale ID", func(p *ModeProbe) {
			*p = ModeProbe{Role: clientRole, Anchor: absent, Service: absent, ServiceInstallationID: id}
		}, RecoveryRequired},
		{"failure is not absence", func(p *ModeProbe) {
			*p = ModeProbe{Role: clientRole, Anchor: absent, Service: absent, ProbeError: os.ErrPermission}
		}, ManagedUnavailable},
		{"worker without installation", func(p *ModeProbe) { *p = ModeProbe{Role: workerRole, Anchor: absent, Service: absent} }, RecoveryRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := installed
			tc.change(&probe)
			if got := DetectManagedMode(probe); got != tc.want {
				t.Fatalf("mode %d, want %d", got, tc.want)
			}
			dir := t.TempDir()
			discover := func() error {
				// A real write canary also catches a discovery probe that returns an error.
				return os.WriteFile(filepath.Join(dir, "device-key.json"), []byte("unexpected"), 0600)
			}
			blocked := errors.New("managed entry")
			err := selectStartup(probe, discover, func(m ManagedMode) error {
				if m != tc.want {
					t.Fatalf("dispatched %d", m)
				}
				return blocked
			})
			if err == nil {
				t.Fatal("entered legacy CLI")
			}
			files, err := os.ReadDir(dir)
			if err != nil || len(files) != 0 {
				t.Fatalf("state discovery ran: %v %v", files, err)
			}
		})
	}
	called := false
	if err := selectStartup(ModeProbe{Anchor: absent, Service: absent, Role: clientRole}, func() error { called = true; return nil }, nil); err != nil || !called {
		t.Fatal("private standalone was blocked", err)
	}
}
