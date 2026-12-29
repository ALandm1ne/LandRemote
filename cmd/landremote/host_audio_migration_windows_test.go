package main

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/winmanage"
	"landremote/internal/winsecurestore"
	"landremote/internal/winservice"
)

func TestHostAudioPolicyStrict(t *testing.T) {
	const valid = `{"version":1,"generation":"1","mode":"off","crossDeviceConsentVersion":0,"allowLanPcm":false}`
	for _, raw := range []string{
		valid,
		valid + strings.Repeat(" ", 4096-len(valid)),
		`{"allowLanPcm":false, "mode":"process","generation":"18446744073709551615","crossDeviceConsentVersion":1, "version":1}`,
		strings.Replace(valid, `"off"`, `"endpoint"`, 1),
	} {
		if _, err := parseHostAudioPolicy([]byte(raw)); err != nil {
			t.Fatal(raw, err)
		}
	}
	reject := func(raw string) {
		t.Helper()
		if _, err := parseHostAudioPolicy([]byte(raw)); err == nil {
			t.Errorf("accepted invalid record %q", raw)
		}
	}
	for _, raw := range []string{
		"", "null", "{}", "[" + valid + "]", valid + "{}", valid + " null", valid + "\xff",
		valid + strings.Repeat(" ", 4097-len(valid)), `{"mode":"off",` + valid[1:],
		`{"\u006dode":"off",` + valid[1:], `{"x":true,` + valid[1:],
		strings.Replace(valid, "mode", "Mode", 1),
		strings.Replace(valid, "off", "\xff", 1),
		strings.Replace(valid, `,"allowLanPcm":false`, "", 1),
		strings.Replace(valid, `,"crossDeviceConsentVersion":0`, "", 1),
		strings.Replace(valid, `"off"`, `"process"`, 1),
		strings.Replace(valid, `"off"`, `"auto"`, 1),
		strings.Replace(valid, `"off"`, `null`, 1),
		strings.Replace(valid, `:0,`, `:1,`, 1),
		strings.Replace(valid, `:0,`, `:null,`, 1),
		strings.Replace(valid, `:1,`, `:1.0,`, 1),
		strings.Replace(valid, `:1,`, `:1e0,`, 1),
		strings.Replace(valid, `:1,`, `:0,`, 1),
		strings.Replace(valid, `:1,`, `:2,`, 1),
		strings.Replace(valid, "false", "true", 1),
		strings.Replace(valid, "false", "null", 1),
		strings.Replace(valid, "false", `"false"`, 1),
	} {
		reject(raw)
	}
	for _, n := range []string{`""`, `"0"`, `"01"`, `"-1"`, `"+1"`, `" 1"`, `"1e9"`, `"18446744073709551616"`, "1", "null"} {
		reject(strings.Replace(valid, `"1"`, n, 1))
	}
}

const testAudioSID = "S-1-5-21-101-202-303-1001"

type memoryAudioFiles struct {
	data   map[string][]byte
	writes []string
	failAt int
}

func (m *memoryAudioFiles) read(leaf string) ([]byte, error) {
	b, ok := m.data[leaf]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return bytes.Clone(b), nil
}

func (m *memoryAudioFiles) publish(leaf string, raw []byte) error {
	m.writes = append(m.writes, leaf)
	if m.failAt == len(m.writes) {
		return fs.ErrPermission
	}
	m.data[leaf] = bytes.Clone(raw)
	return nil
}

func (m *memoryAudioFiles) db() audioDB { return audioDB{install: "installation", files: m} }
func (m *memoryAudioFiles) store() *hostAudioStore {
	return &hostAudioStore{
		canElevate:  func() bool { return true },
		transaction: func(run func(audioDB) error) error { return run(m.db()) },
	}
}

func TestAudioPolicyDirtyRecovery(t *testing.T) {
	const other = "S-1-5-21-101-202-303-1002"
	for failure := 1; failure <= 3; failure++ {
		m := &memoryAudioFiles{data: make(map[string][]byte)}
		s := m.store()
		if r, dirty, err := s.read(testAudioSID); err != nil || dirty || r.Mode != "off" || r.Generation != "0" {
			t.Fatal("fresh policy", r, dirty, err)
		}
		enable := hostAudioPolicyRecord{Version: 1, Generation: "1", Mode: "endpoint"}
		if err := s.write(testAudioSID, "0", enable); err != nil {
			t.Fatal(err)
		}
		if strings.Join(m.writes, "/") != audioFloorName+"/"+testAudioSID+".json/"+audioFloorName {
			t.Fatal("wrong publication order", m.writes)
		}
		f, err := m.db().floor()
		if err != nil || !f.Dirty || !f.MigrationDone || f.MinimumHostCapability != 1 || f.Generation != 1 {
			t.Fatal("unsafe floor", f, err)
		}
		if r, dirty, err := m.store().read(testAudioSID); err != nil || !dirty || r != enable {
			t.Fatal("reopen washed dirty", r, dirty, err)
		}
		if r, dirty, err := s.read(other); err != nil || !dirty || r.Mode != "off" {
			t.Fatal("cross-user allow", r, dirty, err)
		}
		disable := hostAudioPolicyRecord{Version: 1, Generation: "2", Mode: "off"}
		if err := s.write(testAudioSID, "0", disable); !errors.Is(err, managedstate.ErrConflict) {
			t.Fatal("accepted stale generation", err)
		}
		m.failAt = len(m.writes) + failure
		if err := s.write(testAudioSID, "1", disable); !errors.Is(err, fs.ErrPermission) {
			t.Fatal("stop failure not surfaced", failure, err)
		}
		s = m.store()
		r, dirty, err := s.read(testAudioSID)
		if err != nil || !dirty || (failure > 1 && (r.Generation != "2" || r.Mode != "off")) {
			t.Fatal("unconfirmed stop auto-restored", failure, r, dirty, err)
		}
		if r.Generation == "2" {
			disable.Generation = "3"
		}
		if err := s.write(testAudioSID, r.Generation, disable); err != nil {
			t.Fatal(err)
		}
		if got, dirty, err := m.store().read(testAudioSID); err != nil || dirty || got != disable {
			t.Fatal("stop not durable", got, dirty, err)
		}
	}
}

func TestHostAudioStoreCASAndPreservation(t *testing.T) {
	m := &memoryAudioFiles{data: make(map[string][]byte)}
	s := m.store()
	for _, v := range []string{"", "BA", "S-1-5-18.json", testAudioSID + ":stream", testAudioSID + "/../x", testAudioSID + "\x00"} {
		if _, err := audioUserLeaf(v); err == nil {
			t.Errorf("accepted unsafe user %q", v)
		}
	}
	p := hostAudioPolicyRecord{Version: 1, Generation: "1", Mode: "process", CrossDeviceConsentVersion: 1}
	s.canElevate = func() bool { return false }
	if err := s.write(testAudioSID, "0", p); !errors.Is(err, managedstate.ErrRecovery) || len(m.writes) != 0 {
		t.Fatal("published during maintenance", err)
	}
	s = m.store()
	result := make(chan error, 2)
	for range 2 {
		go func() { result <- s.write(testAudioSID, "0", p) }()
	}
	a, b := <-result, <-result
	if (a == nil) == (b == nil) || !errors.Is(errors.Join(a, b), managedstate.ErrConflict) {
		t.Fatal("single writer CAS failed", a, b)
	}
	if r, dirty, err := s.read(testAudioSID); err != nil || !dirty || r != p {
		t.Fatal(r, dirty, err)
	}
	const leaf = testAudioSID + ".json"
	for _, future := range []string{
		strings.Replace(string(m.data[leaf]), `"version":1`, `"version":2`, 1),
		`{"version":2,"future":true}`,
	} {
		m.data[leaf] = []byte(future)
		if r, _, err := s.read(testAudioSID); err == nil || r.Mode != "off" {
			t.Fatal("future policy active", r, err)
		}
		if err := s.write(testAudioSID, "1", hostAudioPolicyRecord{Version: 1, Generation: "2", Mode: "off"}); err == nil ||
			string(m.data[leaf]) != future || len(m.writes) != 3 {
			t.Fatal("newer record overwritten", err)
		}
	}
}

func TestHostAudioMigrationOnce(t *testing.T) {
	for _, failure := range []int{0, 2, 3, 4} {
		m := &memoryAudioFiles{data: make(map[string][]byte), failAt: failure}
		db := m.db()
		err := db.migrate(func() string { return testAudioSID })
		if (err == nil) != (failure == 0) {
			t.Fatal(failure, err)
		}
		if err := db.migrate(func() string { t.Fatal("migration replay"); return "" }); err != nil {
			t.Fatal(err)
		}
		r, dirty, err := m.store().read(testAudioSID)
		if err != nil || !dirty || (r.Mode == "endpoint") != (failure == 0) {
			t.Fatal("unexpected entitlement", failure, r, dirty, err)
		}
		delete(m.data, testAudioSID+".json")
		if err := db.migrate(func() string { t.Fatal("missing record remigrated"); return "" }); err != nil {
			t.Fatal(err)
		}
		if r, _, err := m.store().read(testAudioSID); err != nil || r.Mode != "off" {
			t.Fatal(r, err)
		}
	}
	m := &memoryAudioFiles{data: make(map[string][]byte)}
	if err := m.db().migrate(func() string { return "" }); err != nil {
		t.Fatal(err)
	}
	if err := m.db().migrate(func() string { t.Fatal("later login gained entitlement"); return "" }); err != nil {
		t.Fatal(err)
	}
}

func TestHostAudioInvalidFloor(t *testing.T) {
	m := &memoryAudioFiles{data: make(map[string][]byte)}
	s := m.store()
	if err := s.write(testAudioSID, "0", hostAudioPolicyRecord{Version: 1, Generation: "1", Mode: "endpoint"}); err != nil {
		t.Fatal(err)
	}
	raw := string(m.data[audioFloorName])
	for _, bad := range []string{
		strings.Replace(raw, `"version":1`, `"version":2`, 1),
		strings.Replace(raw, `"minimumHostCapability":1`, `"minimumHostCapability":0`, 1),
		strings.Replace(raw, `"dirty":true`, `"dirty":null`, 1),
		strings.Replace(raw, `"committed"`, `"migrating"`, 1),
		strings.Replace(raw, `"installation"`, `"other"`, 1),
	} {
		m.data[audioFloorName] = []byte(bad)
		if r, dirty, err := s.read(testAudioSID); err == nil || !dirty || r.Mode != "off" {
			t.Fatal("invalid floor accepted", r, err)
		}
		if err := m.db().migrate(func() string { return testAudioSID }); err == nil || string(m.data[audioFloorName]) != bad {
			t.Fatal("invalid floor replaced", err)
		}
	}
}

func TestHostAudioMigrationArm(t *testing.T) {
	for _, failure := range []string{"", "admission", "storage"} {
		m := &memoryAudioFiles{data: make(map[string][]byte)}
		if err := m.db().migrate(func() string { return testAudioSID }); err != nil {
			t.Fatal(err)
		}
		if failure == "storage" {
			m.failAt = len(m.writes) + 1 // fail at the arm, before any new floor bytes
		}
		user := winmanage.ConsoleUser{UserSID: testAudioSID, LogonSID: "S-1-5-5-1-1", SessionID: 1, AuthID: 2}
		pendingHostAudioMigration.Store(&user)
		var attempts, releases int
		start := func() *hostAudioAuthority {
			a := newAudioAuthority(t.Context(), user.UserSID, manageipc.NewID(), m.store(),
				func() bool { return true }, func(r hostAudioPolicyRecord) bool { return consumeHostAudioMigration(user, r) })
			a.admit = func() (func(), error) {
				attempts++
				if failure == "admission" {
					return nil, manageipc.ErrBusy
				}
				return func() { releases++ }, nil
			}
			if a.snapshot().Mode != "off" {
				t.Fatal("authorized before worker capability ACK")
			}
			if err := a.acknowledge(a.snapshot(), "off"); err != nil {
				t.Fatal(err)
			}
			a.join.Wait()
			return a
		}
		first := start()
		frame := first.snapshot()
		if failure != "" && frame.Mode != "off" || failure == "" && (frame.Mode != "endpoint" || *frame.Generation != 2) {
			t.Fatal("incorrect result after migration arm", failure, frame)
		}
		if f, err := m.db().floor(); err != nil || !f.Dirty || f.MinimumHostCapability != 1 {
			t.Fatal("arm did not retain dirty floor", f, err)
		}
		if restarted := start(); restarted.snapshot().Mode != "off" || restarted.view().Saved {
			t.Fatal("worker restart silently rearmed migrated endpoint")
		}
		if attempts != 1 || failure == "admission" && releases != 0 || failure != "admission" && releases != 1 {
			t.Fatal("migration did not enforce one admission", failure, attempts, releases)
		}
	}
}

func TestHostAudioLegacyProof(t *testing.T) {
	c := managedstate.CurrentGeneration{InstallationID: "install", TransactionID: "transaction", ManifestSHA256: "manifest", Generation: 1}
	r := managedstate.MigrationRecord{
		InstallationID: c.InstallationID, TransactionID: c.TransactionID, ManifestSHA256: c.ManifestSHA256,
		Candidate: 1, Phase: managedstate.Completed, ApprovalID: "approval", SourceDigest: "source", SourceFormat: "v0.2.0",
		PreviousService: managedstate.ServiceIntent{Installed: true, AccountClass: "LocalSystem", StartType: "auto"},
	}
	u := winmanage.ConsoleUser{UserSID: testAudioSID, LogonSID: "S-1-5-5-1-1", SessionID: 1, AuthID: 2}
	record := hostAudioPolicyRecord{Version: 1, Generation: "1", Mode: "endpoint"}
	next := u
	next.AuthID++
	pendingHostAudioMigration.Store(&u)
	if consumeHostAudioMigration(next, record) || consumeHostAudioMigration(u, record) {
		t.Fatal("a late or different login inherited migration")
	}
	pendingHostAudioMigration.Store(&u)
	if !consumeHostAudioMigration(u, record) || consumeHostAudioMigration(u, record) {
		t.Fatal("expected exactly one migration receipt")
	}
	p := legacyAudioProof{
		InstallationID: c.InstallationID, TransactionID: c.TransactionID, ApprovalID: r.ApprovalID, SourceDigest: r.SourceDigest,
		UserSID: u.UserSID, LogonSID: u.LogonSID, SessionID: u.SessionID, AuthID: u.AuthID, ManagedEndpointEnabled: true,
	}
	if !p.eligible(c, r, u) || (legacyAudioProof{}).eligible(c, r, u) || p.eligible(c, r, winmanage.ConsoleUser{}) {
		t.Fatal("missing proof or login")
	}
	r.SourceFormat = "v0.2.1"
	if p.eligible(c, r, u) {
		t.Fatal("version alone restored entitlement")
	}
	p.InheritedEndpointVerified = true
	if !p.eligible(c, r, u) {
		t.Fatal("lineage rejected")
	}
	p.ManagedEndpointEnabled = false
	if p.eligible(c, r, u) {
		t.Fatal("disabled audio restored")
	}
	p.ManagedEndpointEnabled = true
	r.Phase = managedstate.CommitIntent
	if p.eligible(c, r, u) {
		t.Fatal("interrupted upgrade restored")
	}
}

func TestHostAudioDirectoryBinding(t *testing.T) {
	for _, acl := range []string{
		winsecurestore.DirectorySDDL, winsecurestore.MachineFileSDDL,
		winsecurestore.MachineFileSDDL + "(A;;GR;;;BU)", winsecurestore.DirectorySDDL + "(A;OICI;GR;;;AU)",
		"O:SY" + winsecurestore.MachineLockDACL, "O:BAD:(A;;FA;;;SY)(A;;FA;;;BA)",
	} {
		sd, err := windows.SecurityDescriptorFromString(acl)
		if err != nil {
			t.Fatal(err)
		}
		if audioDescriptorValid(sd, true) != (acl == winsecurestore.DirectorySDDL) ||
			audioDescriptorValid(sd, false) != (acl == winsecurestore.MachineFileSDDL) {
			t.Fatal("unexpected audio descriptor verdict", acl)
		}
	}
	base := t.TempDir()
	if d, err := bindAudioDirectory(base, winsecurestore.FileIdentity{}); err == nil {
		d.close()
		t.Fatal("accepted an unbound directory")
	}
	if _, err := os.Stat(filepath.Join(base, audioFloorName)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Log("BA-owned directory round trip requires an elevated test token")
		return
	}
	dir := filepath.Join(base, "audio")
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
	h, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		t.Fatal(err)
	}
	id := winsecurestore.FileIdentity{VolumeSerialNumber: info.VolumeSerialNumber, FileIndexHigh: info.FileIndexHigh, FileIndexLow: info.FileIndexLow}
	s := &hostAudioStore{canElevate: func() bool { return true }, transaction: func(run func(audioDB) error) (err error) {
		d, err := bindAudioDirectory(dir, id)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, d.close()) }()
		return run(audioDB{install: "machine", files: d})
	}}
	if err := s.write(testAudioSID, "0", hostAudioPolicyRecord{Version: 1, Generation: "1", Mode: "endpoint"}); err != nil {
		t.Fatal(err)
	}
	if err := s.write(testAudioSID, "1", hostAudioPolicyRecord{Version: 1, Generation: "2", Mode: "off"}); err != nil {
		t.Fatal(err)
	}
	if r, dirty, err := s.read(testAudioSID); err != nil || dirty || r.Generation != "2" || r.Mode != "off" {
		t.Fatal(r, dirty, err)
	}
	if err := os.Remove(filepath.Join(dir, audioFloorName)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.read(testAudioSID); !errors.Is(err, managedstate.ErrRecovery) {
		t.Fatal("accepted missing floor", err)
	}
}

func TestAudioInstallRollback(t *testing.T) {
	target := audioRelease{currentAppVersion(), strings.Repeat("a", 64)}
	k1 := hostAudioFloor{Version: 1, InstallationID: "installation", MigrationDone: true,
		MinimumHostCapability: 1, Transaction: "committed"}
	dirty := k1
	dirty.Dirty, dirty.Transaction = true, "migrating"
	for _, tc := range []struct {
		name, phase string
		floor       int
		record      *hostAudioFloor
		storeErr    error
		recovery    audioRelease
		want        error
	}{
		{"pre-K1 in-place upgrade", "prepare", 0, nil, errAudioUnmanaged, audioRelease{}, nil},
		{"first managed baseline", "prepare", 0, nil, nil, audioRelease{}, nil},
		{"unreadable store", "prepare", 0, nil, os.ErrPermission, audioRelease{}, errAudioRecovery},
		{"dirty store", "prepare", 0, &dirty, nil, audioRelease{}, errAudioRecovery},
		{"floor changed", "prepare", 0, &k1, nil, audioRelease{}, errAudioRecovery},
		{"dirty K1", "prepare", 1, &dirty, nil, target, errAudioRecovery},
		{"missing recovery", "prepare", 1, &k1, nil, audioRelease{}, errAudioRecovery},
		{"verified recovery", "prepare", 1, &k1, nil, target, nil},
		{"installed needs recovery", "installed", 0, nil, nil, audioRelease{}, errAudioRecovery},
		{"installed must match", "installed", 0, nil, nil, audioRelease{"0.3.0", target.seal}, errAudioRecovery},
		{"recover needs recovery", "recover", 0, nil, nil, audioRelease{}, errAudioRecovery},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withStore := func(run func(audioDB) error) error {
				if tc.storeErr != nil {
					return tc.storeErr
				}
				db := (&memoryAudioFiles{data: make(map[string][]byte)}).db()
				if tc.record != nil {
					if err := db.saveFloor(*tc.record); err != nil {
						t.Fatal(err)
					}
				}
				return run(db)
			}
			err := checkAudioInstallRollback(tc.phase, tc.floor, target, withStore, func() audioRelease {
				if tc.phase == "prepare" && tc.floor == 0 {
					t.Fatal("looked for a recovery package before the first K1 baseline")
				}
				return tc.recovery
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestAudioRollbackFloor(t *testing.T) {
	const dir = `C:\Program Files\LandRemote`
	const cmd = `"C:\Program Files\LandRemote\landremote.exe" service-run --state-dir C:\State`
	if !audioServiceMatches(cmd, dir, false) || audioServiceMatches(cmd+` --worker C:\Other.exe`, dir, false) || audioServiceMatches(cmd, dir, true) {
		t.Fatal("accepted a mismatched SCM worker or manager")
	}
	// Inno's K1 seal for the four staged image slots. The last slot is
	// absent only for an installation with no B2 manager.
	images := [4]string{
		"876d01e12c0e417f52cd863162df7da03e7eeb05dc3c6bb2801d2fcaa2ed62f5",
		"e329d4cf70622e0ff624df90492b0a6cb155d7ee36a8f9eb06010808f28de561",
		"d5b510a26a617bbb6c69a757d20a20cc365d2030924576ba48d1be5e40d7fd4d",
		"-",
	}
	run := audioRelease{"0.2.3", "1b32e2d1465dd8bc0715e52150f76a162f36b907ef84bd311c3ba160cfb91655"}
	if !run.matches(images) || !audioRollbackAllowed(1, run, run) || audioRollbackAllowed(2, run, run) {
		t.Fatal("K1 must accept only a supported floor and verified staged images")
	}
	for i := range images {
		changed := images
		changed[i] = run.seal
		if run.matches(changed) {
			t.Fatalf("mixed release accepted for role %d", i)
		}
	}
	for _, bad := range []audioRelease{{}, {"0.2.0", run.seal}, {"0.2.1", run.seal}, {"0.4.0", ""}, {"0.4.0", "corrupt"}} {
		if audioRollbackAllowed(1, bad, run) || audioRollbackAllowed(1, run, bad) {
			t.Fatalf("target or fallback below required capability: %q", bad.version)
		}
	}
}

func TestHostAudioServiceAuthorization(t *testing.T) {
	service, worker := manageipc.NewID(), manageipc.NewID()
	user := winmanage.ConsoleUser{UserSID: testAudioSID, LogonSID: "S-1-5-5-1-1", SessionID: 1, AuthID: 2}
	w := &workerControl{serviceEpoch: service, consoleEpoch: 3, user: user, audio: new(hostAudioAuthority),
		gate: newRevocationBarrier(1, windows.DurationSinceBoot, nil, nil)}
	w.worker.WorkerEpoch = worker
	if !w.gate.BindWorker(service, worker) {
		t.Fatal("cannot bind worker")
	}
	dispatch := &workbenchAuthority{serviceDispatch: serviceDispatch{w}}
	client := winmanage.Caller{ProcessClass: winmanage.ConsoleProcess, UserSID: user.UserSID, LogonSID: user.LogonSID,
		SessionID: user.SessionID, AuthID: user.AuthID, ConsoleEpoch: w.consoleEpoch, PID: 11, ProcessCreated: 12}
	admin := client
	admin.ProcessClass, admin.AdminEnabled, admin.Elevated = winmanage.ApprovalProcess, true, true
	command := func(channel manageipc.Channel, op string) manageipc.Command {
		t.Helper()
		rule, ok := manageipc.Lookup(channel, manageipc.ToServer, op)
		if !ok {
			t.Fatal("unregistered operation", op)
		}
		req := manageipc.Request{Operation: op, ServiceEpoch: service}
		if rule.Idempotent {
			req.OperationID = manageipc.NewID()
		}
		return manageipc.Command{Request: req, Rule: rule, Body: manageipc.Empty{}}
	}
	status := command(manageipc.Control, "audio.status")
	stop := command(manageipc.Emergency, "audio.stop")
	apply := command(manageipc.Admin, "audio.apply")
	apply.Request.IfRevision = new(uint64(0))
	choice := manageipc.AudioChoice{Worker: worker, Mode: "endpoint", Consent: new(uint32(0))}
	apply.Body = choice
	check := func(c winmanage.Caller, cmd manageipc.Command, want bool) {
		t.Helper()
		if _, err := dispatch.Authorize(t.Context(), c, cmd); (err == nil) != want {
			t.Fatalf("%s on %s authorized=%v, want %v", cmd.Request.Operation, cmd.Rule.Channel, err == nil, want)
		}
	}
	for _, cmd := range []manageipc.Command{status, stop, apply} {
		c := client
		if cmd.Rule.Channel == manageipc.Admin {
			c = admin
		}
		check(c, cmd, true)
		for _, change := range []func(*winmanage.Caller){
			func(c *winmanage.Caller) { c.UserSID = "other" },
			func(c *winmanage.Caller) { c.SessionID++ },
			func(c *winmanage.Caller) { c.AuthID = 0 },
			func(c *winmanage.Caller) { c.ConsoleEpoch++ },
			func(c *winmanage.Caller) { c.ProcessCreated = 0 },
			func(c *winmanage.Caller) { c.ProcessClass = winmanage.ViewerProcess },
		} {
			stale := c
			change(&stale)
			check(stale, cmd, false)
		}
		wrong := cmd
		wrong.Request.ServiceEpoch = manageipc.NewID()
		check(c, wrong, false)
		wrong = cmd
		wrong.Rule.Channel = manageipc.Control
		if cmd.Rule.Channel == manageipc.Control {
			wrong.Rule.Channel = manageipc.Emergency
		}
		check(c, wrong, false)
	}
	other := client
	other.AuthID++
	check(other, stop, false)
	other = client
	other.LogonSID = "S-1-5-5-1-2"
	check(other, status, false)
	check(client, apply, false)
	unelevated := admin
	unelevated.Elevated = false
	check(unelevated, apply, false)
	stale := apply
	choice.Worker = manageipc.NewID()
	stale.Body = choice
	check(admin, stale, false)
	stale = apply
	stale.Request.IfRevision = nil
	check(admin, stale, false)
	w.gate.ApplyDenial(2, revokeSession)
	check(admin, apply, false)
	check(client, stop, true)
	check(client, status, true)
}

func TestHostAudioWorkerAuthorization(t *testing.T) {
	h := workerEndpoint{service: manageipc.NewID(), epoch: manageipc.NewID()}
	rule, ok := manageipc.Lookup(manageipc.Worker, manageipc.ToClient, "audio.snapshot")
	if !ok {
		t.Fatal("missing audio snapshot")
	}
	cmd := manageipc.Command{Rule: rule, Request: manageipc.Request{Operation: rule.Operation,
		ServiceEpoch: h.service, WorkerEpoch: h.epoch}, Body: manageipc.AudioSnapshot{Revision: 1, Generation: new(uint64(1)), Mode: "endpoint"}}
	manager := winmanage.Caller{ProcessClass: winmanage.ServiceProcess}
	if _, err := h.Authorize(t.Context(), manager, cmd); err != nil {
		t.Fatal(err)
	}
	for _, c := range []winmanage.Caller{{ProcessClass: winmanage.ApprovalProcess}, {ProcessClass: winmanage.ServiceProcess, SessionID: 1}} {
		if _, err := h.Authorize(t.Context(), c, cmd); err == nil {
			t.Fatal("non-SCM caller could change worker policy")
		}
	}
	for _, change := range []func(*manageipc.Command){
		func(c *manageipc.Command) { c.Request.WorkerEpoch = manageipc.NewID() },
		func(c *manageipc.Command) { c.Request.ServiceEpoch = manageipc.NewID() },
		func(c *manageipc.Command) { c.Rule.Channel = manageipc.Control },
		func(c *manageipc.Command) { c.Rule.Direction = manageipc.ToServer },
	} {
		stale := cmd
		change(&stale)
		if _, err := h.Authorize(t.Context(), manager, stale); err == nil {
			t.Fatal("unbound audio snapshot")
		}
	}
	now := windows.DurationSinceBoot()
	h.last = winservice.WorkerLease{ServiceEpoch: h.service, WorkerEpoch: h.epoch, IssuedAt: now, Deadline: now + winservice.WorkerLeaseMaxAge}
	if r := h.Execute(t.Context(), manager, cmd); r.Code != "access-denied" {
		t.Fatal("worker without audio capability acknowledged snapshot")
	}
	h.audio = newHostAudioRuntime(hostConsoleIdentity{}, func() bool { return true })
	view, cancel := context.WithCancel(t.Context())
	defer cancel()
	endpoint := managedWorkerEndpoint{workerEndpoint: &h, live: &managedWorkerViewer{ctx: view, cancel: cancel}}
	if r := endpoint.Execute(t.Context(), manager, cmd); r.Code != "ok" || r.Phase != "ready" || view.Err() != nil {
		t.Fatalf("audio snapshot disrupted managed viewer: %+v, viewer: %v", r, view.Err())
	}
	h.last = winservice.WorkerLease{}
	h.audio = newHostAudioRuntime(hostConsoleIdentity{}, func() bool { return true })
	if r := h.Execute(t.Context(), manager, cmd); r.Code != "access-denied" || h.audio.ceiling().Enabled {
		t.Fatal("worker without a current B2 lease armed capture")
	}
}
