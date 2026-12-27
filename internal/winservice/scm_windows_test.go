//go:build windows

package winservice

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"landremote/internal/winsecurestore"
)

func TestRunJournalDurableRecord(t *testing.T) {
	const install = "33333333333333333333333333333333"
	state := RunState{ServiceEpoch: leaseService, WorkerEpoch: leaseWorker, ProcessCreated: 42, Dirty: true}
	raw, err := encodeRunRecord(install, state)
	if err != nil {
		t.Fatal(err)
	}
	for _, invalid := range [][]byte{
		nil, raw[:len(raw)-1], append(bytes.Clone(raw), ' '), bytes.Repeat([]byte{' '}, maxRunRecord+1),
		bytes.Replace(raw, []byte("true"), []byte("false"), 1),
		bytes.Replace(raw, []byte(`"dirty":true`), []byte(`"dirty":false,"dirty":true`), 1),
		bytes.Replace(raw, []byte(`"42"`), []byte(`"43"`), 1),
	} {
		if _, err := decodeRunRecord(install, invalid); !errors.Is(err, ErrRunState) {
			t.Fatal("accepted invalid or torn journal", err)
		}
	}
	if _, err := decodeRunRecord(leaseWorker, raw); !errors.Is(err, ErrRunState) {
		t.Fatal("accepted another installation's record", err)
	}

	// Exercise real seek, truncate, bounded read and flush without requiring
	// permission to assign a machine owner to the fixture.
	f, err := os.CreateTemp(t.TempDir(), "record-*")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := windows.Handle(f.Fd())
	clean := state
	clean.Dirty = false
	for _, want := range []RunState{{}, state, clean} {
		if err := writeRunRecord(h, install, want); err != nil {
			t.Fatal(err)
		}
		if got, err := readRunRecord(h, install); err != nil || got != want {
			t.Fatal("readback", got, err)
		}
	}
	if err := f.Truncate(9); err != nil {
		t.Fatal(err)
	}
	if _, err := readRunRecord(h, install); !errors.Is(err, ErrRunState) {
		t.Fatal("accepted torn on-disk record", err)
	}
}

func TestRunJournalProtectedBinding(t *testing.T) {
	for _, sddl := range []string{
		winsecurestore.MachineFileSDDL, winsecurestore.DirectorySDDL,
		"O:SY" + winsecurestore.MachineLockDACL, "O:BA", "O:BAD:P(A;;FA;;;SY)",
		winsecurestore.MachineFileSDDL + "(A;;GR;;;AU)",
	} {
		sd, err := windows.SecurityDescriptorFromString(sddl)
		if err != nil {
			t.Fatal(err)
		}
		if (verifyRunDescriptor(sd, false) == nil) != (sddl == winsecurestore.MachineFileSDDL) ||
			(verifyRunDescriptor(sd, true) == nil) != (sddl == winsecurestore.DirectorySDDL) {
			t.Fatalf("unexpected descriptor verdict on %s (%s)", sddl, sd.String())
		}
	}
	base := t.TempDir()
	if j, err := bindRunJournal(base, winsecurestore.FileIdentity{}, leaseService, true); err == nil {
		j.Close()
		t.Fatal("created run journal under unbound directory")
	}
	if _, err := os.Stat(filepath.Join(base, runFileName)); !os.IsNotExist(err) {
		t.Fatal("unbound directory was modified", err)
	}
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Log("standard token verified descriptor rejection and parent binding; BA owner creation requires elevation")
		return
	}
	dir := filepath.Join(base, "runtime")
	name, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		t.Fatal(err)
	}
	sd, err := windows.SecurityDescriptorFromString(winsecurestore.DirectorySDDL)
	if err != nil {
		t.Fatal(err)
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	if err := windows.CreateDirectory(name, &sa); err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		t.Fatal(err)
	}
	id := winsecurestore.FileIdentity{VolumeSerialNumber: info.VolumeSerialNumber, FileIndexHigh: info.FileIndexHigh, FileIndexLow: info.FileIndexLow}
	j, err := bindRunJournal(dir, id, leaseService, true)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if other, err := bindRunJournal(dir, id, leaseService, false); err == nil {
		other.Close()
		t.Fatal("second writer admitted")
	}
	if err := j.WriteRunState(RunState{ServiceEpoch: leaseService, WorkerEpoch: leaseWorker, ProcessCreated: 42, Dirty: true}); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	if other, err := bindRunJournal(dir, id, leaseService, true); err == nil {
		other.Close()
		t.Fatal("accepted existing journal during fresh creation")
	}
	reopened, err := bindRunJournal(dir, id, leaseService, false)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if got, err := reopened.ReadRunState(); err != nil || !got.Dirty {
		t.Fatal("dirty marker lost across reopen", got, err)
	}
}

type fakeSCM struct {
	service                        fakeSCMService
	managerAccess, serviceAccess   uint32
	name, exe                      string
	config                         mgr.Config
	args                           []string
	calls                          []string
	connectErr, createErr, openErr error
}

func (m *fakeSCM) connect(access uint32) (scmOps, error) {
	m.calls = append(m.calls, "connect")
	m.managerAccess = access
	m.service.calls = &m.calls
	return m, m.connectErr
}

func (m *fakeSCM) create(name, exe string, cfg mgr.Config, args ...string) (scmService, error) {
	m.calls = append(m.calls, "create")
	m.name, m.exe, m.config, m.args = name, exe, cfg, args
	return &m.service, m.createErr
}

func (m *fakeSCM) open(name string, access uint32) (scmService, error) {
	m.calls = append(m.calls, "open")
	m.name, m.serviceAccess = name, access
	return &m.service, m.openErr
}

func (m *fakeSCM) close() error {
	m.calls = append(m.calls, "close-manager")
	return nil
}

type fakeSCMService struct {
	calls     *[]string
	states    []svc.State
	config    mgr.Config
	startErr  error
	updateErr error
}

func (s *fakeSCMService) UpdateConfig(c mgr.Config) error {
	s.record("update")
	s.config = c
	return s.updateErr
}

func (s *fakeSCMService) record(op string)            { *s.calls = append(*s.calls, op) }
func (s *fakeSCMService) Start(...string) error       { s.record("start"); return s.startErr }
func (s *fakeSCMService) Delete() error               { s.record("delete"); return nil }
func (s *fakeSCMService) Close() error                { s.record("close-service"); return nil }
func (s *fakeSCMService) Config() (mgr.Config, error) { s.record("config"); return s.config, nil }
func (s *fakeSCMService) Control(c svc.Cmd) (svc.Status, error) {
	if c != svc.Stop {
		return svc.Status{}, errors.New("unexpected control")
	}
	s.record("stop")
	return svc.Status{State: svc.StopPending}, nil
}

func (s *fakeSCMService) Query() (svc.Status, error) {
	s.record("query")
	state := s.states[0]
	if len(s.states) > 1 {
		s.states = s.states[1:]
	}
	return svc.Status{State: state}, nil
}

func TestSCMInstallValidatesBeforeConnect(t *testing.T) {
	for _, spec := range []ServiceSpec{
		{Name: " ", ExePath: "C:\\Program Files\\LandRemote\\landremote.exe"},
		{Name: "LandRemote", ExePath: "landremote.exe"},
	} {
		if err := installService(nil, spec, false); err == nil {
			t.Errorf("accepted invalid service spec %+v", spec)
		}
	}
}

func TestSCMInstall(t *testing.T) {
	for _, tc := range []struct {
		name                string
		automatic, start    bool
		startType           uint32
		createErr, startErr error
		calls               []string
	}{
		{"manual", false, false, mgr.StartManual, nil, nil, []string{"connect", "create", "close-service", "close-manager"}},
		{"automatic and start", true, true, mgr.StartAutomatic, nil, nil, []string{"connect", "create", "start", "query", "query", "close-service", "close-manager"}},
		{"upgrade", false, false, mgr.StartManual, windows.ERROR_SERVICE_EXISTS, nil, []string{"connect", "create", "open", "config", "update", "close-service", "close-manager"}},
		{"repeat start", true, true, mgr.StartAutomatic, windows.ERROR_SERVICE_EXISTS, windows.ERROR_SERVICE_ALREADY_RUNNING, []string{"connect", "create", "open", "config", "update", "start", "query", "query", "close-service", "close-manager"}},
		{"installed but start failed", false, true, mgr.StartManual, nil, windows.ERROR_ACCESS_DENIED, []string{"connect", "create", "start", "close-service", "close-manager"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := fakeSCM{createErr: tc.createErr, service: fakeSCMService{
				startErr: tc.startErr, states: []svc.State{svc.StartPending, svc.Running},
			}}
			spec := ServiceSpec{Name: "LandRemote", DisplayName: "LandRemote Service", Description: "Fixture",
				ExePath: "C:\\Program Files\\LandRemote\\landremote.exe", Args: []string{"service-run", "--state-dir", "C:\\Device State"},
				StartAutomatic: tc.automatic}
			err := installService(m.connect, spec, tc.start)
			switch {
			case tc.startErr != nil && tc.startErr != windows.ERROR_SERVICE_ALREADY_RUNNING:
				if !errors.Is(err, tc.startErr) || !strings.Contains(err.Error(), "installed but") {
					t.Fatal(err)
				}
			case err != nil:
				t.Fatal(err)
			}
			if tc.createErr == windows.ERROR_SERVICE_EXISTS {
				c := m.service.config
				if c.BinaryPathName != `"C:\Program Files\LandRemote\landremote.exe" service-run --state-dir "C:\Device State"` ||
					c.StartType != tc.startType || c.DisplayName != spec.DisplayName || c.Description != spec.Description {
					t.Fatalf("wrong replacement config: %+v", c)
				}
			}
			if m.name != spec.Name || m.exe != spec.ExePath || !slices.Equal(m.args, spec.Args) ||
				m.config.ServiceStartName != "" || m.config.StartType != tc.startType ||
				m.config.DisplayName != spec.DisplayName || m.config.Description != spec.Description ||
				m.managerAccess != windows.SC_MANAGER_CONNECT|windows.SC_MANAGER_CREATE_SERVICE ||
				!slices.Equal(m.calls, tc.calls) {
				t.Fatalf("SCM spec/configuration = %+v", m)
			}
		})
	}
}

func TestSCMUpgradeFailureDoesNotStartOrDelete(t *testing.T) {
	m := fakeSCM{createErr: windows.ERROR_SERVICE_EXISTS, service: fakeSCMService{updateErr: windows.ERROR_ACCESS_DENIED}}
	err := installService(m.connect, ServiceSpec{Name: "LandRemote", ExePath: `C:\App\landremote.exe`}, true)
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) || !slices.Equal(m.calls, []string{"connect", "create", "open", "config", "update", "close-service", "close-manager"}) {
		t.Fatal(err, m.calls)
	}
}

func TestSCMUpgradePreservesStartupPolicy(t *testing.T) {
	for _, cfg := range []mgr.Config{
		{StartType: mgr.StartManual},
		{StartType: mgr.StartAutomatic},
		{StartType: mgr.StartAutomatic, DelayedAutoStart: true},
		{StartType: mgr.StartDisabled},
	} {
		m := fakeSCM{service: fakeSCMService{states: []svc.State{svc.Stopped}, config: cfg}}
		spec := ServiceSpec{Name: "LandRemote", ExePath: `C:\App\landremote.exe`, PreserveStartType: true}
		if err := installService(m.connect, spec, false); err != nil {
			t.Fatal(err)
		}
		if m.managerAccess != windows.SC_MANAGER_CONNECT || slices.Contains(m.calls, "create") ||
			slices.Contains(m.calls, "start") || m.service.config.StartType != cfg.StartType ||
			m.service.config.DelayedAutoStart != cfg.DelayedAutoStart {
			t.Fatalf("changed policy %#v -> %#v, calls %v", cfg, m.service.config, m.calls)
		}
		got, err := queryServiceStatus(m.connect, spec.Name)
		if err != nil || got.StartType != serviceStartTypeName(cfg) || got.DelayedAutoStart != cfg.DelayedAutoStart {
			t.Fatal(got, err)
		}
		m.openErr = windows.ERROR_SERVICE_DOES_NOT_EXIST
		if err := installService(m.connect, spec, false); !errors.Is(err, m.openErr) {
			t.Fatal("recreated missing service", err)
		}
	}
}

func TestSCMStartAndStop(t *testing.T) {
	const startAccess = windows.SERVICE_QUERY_STATUS | windows.SERVICE_QUERY_CONFIG | windows.SERVICE_START
	const stopAccess = windows.SERVICE_QUERY_STATUS | windows.SERVICE_STOP
	for _, tc := range []struct {
		name    string
		control func(connectSCM, string, time.Duration) error
		access  uint32
		states  []svc.State
		calls   []string
	}{
		{"start", startService, startAccess, []svc.State{svc.Stopped, svc.StartPending, svc.Running},
			[]string{"connect", "open", "config", "query", "start", "query", "query", "close-service", "close-manager"}},
		{"already running", startService, startAccess, []svc.State{svc.Running},
			[]string{"connect", "open", "config", "query", "close-service", "close-manager"}},
		{"already starting", startService, startAccess, []svc.State{svc.StartPending, svc.Running},
			[]string{"connect", "open", "config", "query", "query", "close-service", "close-manager"}},
		{"stop", stopServiceByName, stopAccess, []svc.State{svc.Running, svc.StopPending, svc.Stopped},
			[]string{"connect", "open", "query", "stop", "query", "query", "close-service", "close-manager"}},
		{"already stopped", stopServiceByName, stopAccess, []svc.State{svc.Stopped},
			[]string{"connect", "open", "query", "close-service", "close-manager"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := fakeSCM{service: fakeSCMService{states: tc.states, config: mgr.Config{StartType: mgr.StartManual}}}
			if err := tc.control(m.connect, "Custom", time.Second); err != nil {
				t.Fatal(err)
			}
			if m.name != "Custom" || m.managerAccess != windows.SC_MANAGER_CONNECT ||
				m.serviceAccess != tc.access || !slices.Equal(m.calls, tc.calls) {
				t.Fatalf("SCM control = %+v", m)
			}
		})
	}
}

func TestSCMStartRefusesDisabled(t *testing.T) {
	m := fakeSCM{service: fakeSCMService{config: mgr.Config{StartType: mgr.StartDisabled}}}
	err := startService(m.connect, "Custom", time.Second)
	if !errors.Is(err, windows.ERROR_SERVICE_DISABLED) || !strings.Contains(err.Error(), "disabled") ||
		!slices.Equal(m.calls, []string{"connect", "open", "config", "close-service", "close-manager"}) {
		t.Fatal(err, m.calls)
	}
}

func TestSCMStartAndStopMissing(t *testing.T) {
	for _, control := range []func(connectSCM, string, time.Duration) error{startService, stopServiceByName} {
		if err := control(nil, " ", time.Second); err == nil {
			t.Fatal("accepted empty service name")
		}
		m := fakeSCM{openErr: windows.ERROR_SERVICE_DOES_NOT_EXIST}
		if err := control(m.connect, "Missing", time.Second); !errors.Is(err, m.openErr) ||
			!slices.Equal(m.calls, []string{"connect", "open", "close-manager"}) {
			t.Fatal(err, m.calls)
		}
	}
}

func TestSCMUninstall(t *testing.T) {
	for _, tc := range []struct {
		name    string
		states  []svc.State
		openErr error
		timeout time.Duration
		calls   []string
	}{
		{"running", []svc.State{svc.Running, svc.StopPending, svc.Stopped}, nil, time.Second,
			[]string{"connect", "open", "query", "stop", "query", "query", "delete", "close-service", "close-manager"}},
		{"already stopped", []svc.State{svc.Stopped}, nil, time.Second,
			[]string{"connect", "open", "query", "delete", "close-service", "close-manager"}},
		{"missing", nil, windows.ERROR_SERVICE_DOES_NOT_EXIST, time.Second, []string{"connect", "open", "close-manager"}},
		{"timeout", []svc.State{svc.Running}, nil, 0, []string{"connect", "open", "query", "stop", "query", "close-service", "close-manager"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := fakeSCM{openErr: tc.openErr, service: fakeSCMService{states: tc.states}}
			err := uninstallService(m.connect, "LandRemote", tc.timeout)
			switch {
			case tc.openErr != nil:
				if !errors.Is(err, tc.openErr) {
					t.Fatal(err)
				}
			case tc.timeout == 0:
				if err == nil || !strings.Contains(err.Error(), "timed out") {
					t.Fatal(err)
				}
			case err != nil:
				t.Fatal(err)
			}
			if m.managerAccess != windows.SC_MANAGER_CONNECT || m.serviceAccess != windows.SERVICE_QUERY_STATUS|windows.SERVICE_STOP|windows.DELETE ||
				!slices.Equal(m.calls, tc.calls) {
				t.Fatalf("SCM uninstall = %+v", m)
			}
		})
	}
}

func TestSCMQueryStatusUsesReadOnlyRights(t *testing.T) {
	m := fakeSCM{service: fakeSCMService{
		states: []svc.State{svc.StartPending},
		config: mgr.Config{BinaryPathName: "\"C:\\LandRemote.exe\" service-run", StartType: mgr.StartAutomatic},
	}}
	got, err := queryServiceStatus(m.connect, "LandRemote")
	want := ServiceStatusInfo{Installed: true, State: "start-pending", BinaryPath: m.service.config.BinaryPathName, StartType: "auto"}
	if err != nil || got != want || m.managerAccess != windows.SC_MANAGER_CONNECT ||
		m.serviceAccess != windows.SERVICE_QUERY_STATUS|windows.SERVICE_QUERY_CONFIG ||
		!slices.Equal(m.calls, []string{"connect", "open", "query", "config", "close-service", "close-manager"}) {
		t.Fatalf("query status = %+v, %v, SCM = %+v", got, err, m)
	}
	m.openErr = windows.ERROR_SERVICE_DOES_NOT_EXIST
	if got, err := queryServiceStatus(m.connect, "missing"); got.Installed || err != nil {
		t.Fatalf("query missing = %+v, %v", got, err)
	}
	m.openErr = windows.ERROR_ACCESS_DENIED
	if _, err := queryServiceStatus(m.connect, "private"); !errors.Is(err, m.openErr) || !strings.Contains(err.Error(), "for status") {
		t.Fatalf("query permission error = %v", err)
	}
}
