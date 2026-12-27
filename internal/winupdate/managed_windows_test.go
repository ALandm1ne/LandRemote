package winupdate

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"landremote/internal/managedstate"
	"landremote/internal/releasesig"
)

func b2Fixture(t *testing.T) (TransactionRequest, []byte) {
	t.Helper()
	const version = "0.2.2"
	installer := []byte("synthetic B2 installer")
	release, err := releasesig.DescribeB2(version, bytes.NewReader(installer))
	if err != nil {
		t.Fatal(err)
	}
	key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	previous := ReleasePublicKeys
	t.Cleanup(func() { ReleasePublicKeys = previous })
	ReleasePublicKeys = releasesig.FormatPublicKey(key.Public().(ed25519.PublicKey))
	descriptor, _ := json.Marshal(release)
	sums := []byte(fmt.Sprintf("%s  %s\n%x  %s\n", release.SHA256, release.Installer, sha256.Sum256(descriptor), releasesig.B2DescriptorName(version)))
	sig, err := releasesig.SignManifestV2(key, version, time.Now(), sums, true)
	if err != nil {
		t.Fatal(err)
	}
	id := randomHex(16)
	dir := t.TempDir()
	hints := []uint32{321}
	r := TransactionRequest{ProtocolVersion: ProtocolVersionV2, TransactionID: id, ReleaseID: randomHex(32), MaintenanceID: randomHex(16),
		ResultPath: filepath.Join(dir, id+".bin"), InstallDir: dir, HelperSourcePath: filepath.Join(dir, helperName),
		InstallerPath: filepath.Join(dir, release.Installer), TargetVersion: version, ExpectedSHA256: release.SHA256,
		QtExeName: "landremote-qt.exe", WatchPIDs: hints, B2Evidence: &B2Evidence{Sums: sums, Signature: sig, Descriptor: descriptor},
		Managed: &ManagedUpdateRequest{Version: ManagedProtocolVersion, OperationID: id, InstallationID: randomHex(16), Kind: "update",
			TargetVersion: version, ReleaseBundleID: fmt.Sprintf("%x", sha256.Sum256(sums)), WatchPIDs: hints}}
	return r, installer
}

func TestB2ReleaseVerificationIsolation(t *testing.T) {
	r, installer := b2Fixture(t)
	e := r.B2Evidence
	d, err := e.verify(r.TargetVersion)
	if err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"0.2.0", "0.2.1", "0.2.3"} {
		if _, err := e.verify(version); err == nil {
			t.Fatalf("accepted B2 release for %s", version)
		}
	}
	for _, change := range []func(*B2Evidence){
		func(e *B2Evidence) { e.Sums = bytes.ReplaceAll(e.Sums, []byte("-B2-"), []byte("-")) },
		func(e *B2Evidence) { e.Sums = make([]byte, (256<<10)+1) },
		func(e *B2Evidence) { e.Signature = make([]byte, (4<<10)+1) },
		func(e *B2Evidence) { e.Descriptor = append(bytes.Clone(e.Descriptor), ' ') },
	} {
		bad := *e
		change(&bad)
		if _, err := bad.verify(r.TargetVersion); err == nil {
			t.Fatal("accepted changed B2 authorization")
		}
	}
	for name, data := range map[string][]byte{
		d.Installer:          installer,
		"SHA256SUMS.txt":     e.Sums,
		"SHA256SUMS.txt.sig": e.Signature,
		releasesig.B2DescriptorName(r.TargetVersion): e.Descriptor,
	} {
		if err = os.WriteFile(filepath.Join(r.InstallDir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err = VerifyB2Directory(r.TargetVersion, r.InstallDir); err != nil {
		t.Fatal(err)
	}
	f, err := VerifyB2Installer(r.InstallerPath, d)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err = os.WriteFile(r.InstallerPath, []byte("tampered"), 0600); err == nil {
		t.Fatal("changed pinned installer")
	}
	if err = os.Rename(r.InstallerPath, r.InstallerPath+".moved"); err == nil {
		t.Fatal("moved pinned installer")
	}
	_, security := stageFixture(t)
	staged, err := stageInstallerAt(r, r.TransactionID, t.TempDir(), security)
	if err != nil {
		t.Fatal(err)
	}
	defer staged.close()
	if filepath.Base(staged.path) != d.Installer || f.Close() != nil {
		t.Fatal("B2 staging")
	}
	if err = os.WriteFile(r.InstallerPath, bytes.Repeat([]byte("x"), len(installer)), 0600); err != nil {
		t.Fatal(err)
	}
	if VerifyB2Directory(r.TargetVersion, r.InstallDir) == nil {
		t.Fatal("verified tampered download")
	}
	if verifyB2Handle(staged.file, d) != nil {
		t.Fatal("staged image changed with download")
	}
	if os.WriteFile(staged.path, []byte("tampered"), 0600) == nil {
		t.Fatal("staged image writable")
	}
	d.SHA256 = strings.Repeat("0", 64)
	if verifyB2Handle(staged.file, d) == nil {
		t.Fatal("accepted changed digest")
	}
	ReleasePublicKeys = ""
	if _, err = e.verify(r.TargetVersion); err == nil {
		t.Fatal("accepted missing embedded trust anchor")
	}
}

func TestManagedRecoveryFailureRoundTrip(t *testing.T) {
	err := fmt.Errorf("private diagnostics: %w", managedstate.ErrRecovery)
	for hop := range 2 {
		var frame bytes.Buffer
		if sendErr := send(&frame, failure(err)); sendErr != nil {
			t.Fatal(sendErr)
		}
		m, readErr := receive(&frame)
		if readErr != nil || m.Kind != "error" || m.Detail != "" || m.FailureKind != failureRecovery {
			t.Fatalf("hop %d: unexpected failure envelope: %+v %v", hop, m, readErr)
		}
		err = m.expect("elevation_ready")
		if !errors.Is(err, managedstate.ErrRecovery) {
			t.Fatalf("hop %d lost recovery disposition: %v", hop, err)
		}
	}
	if err := failure(errors.New("recovery-required")).expect("elevation_ready"); err == nil || errors.Is(err, managedstate.ErrRecovery) {
		t.Fatal("free-form detail changed recovery disposition")
	}
	for _, invalid := range []message{
		{Kind: "error", FailureKind: 2},
		{Kind: "error", FailureKind: failureRecovery, Detail: "ambiguous"},
		{Kind: "elevation_ready", FailureKind: failureRecovery},
	} {
		var frame bytes.Buffer
		if err := send(&frame, invalid); err != nil {
			t.Fatal(err)
		}
		if _, err := receive(&frame); err == nil {
			t.Fatalf("accepted malformed recovery frame: %+v", invalid)
		}
	}
}

func TestManagedUpdateProtocolIsolation(t *testing.T) {
	r, _ := b2Fixture(t)
	if err := validateRequest(r); err != nil {
		t.Fatal(err)
	}
	if r.startKind() == startKind(ProtocolVersionV2) {
		t.Fatal("B2 reused legacy start operation")
	}
	var frame bytes.Buffer
	if err := send(&frame, message{Kind: r.startKind(), Request: &r}); err != nil {
		t.Fatal(err)
	}
	raw := bytes.Clone(frame.Bytes()[4:])
	if got, err := receive(&frame); err != nil || got.Request == nil || validateRequest(*got.Request) != nil {
		t.Fatal("B2 wire roundtrip", err)
	}
	for _, extra := range []string{`"kind":"update",`, `"Kind":"update",`, `"key":"caller",`} {
		bad := bytes.Replace(raw, []byte(`"kind":"update"`), []byte(extra+`"kind":"update"`), 1)
		buf := binary.LittleEndian.AppendUint32(nil, uint32(len(bad)))
		if _, err := receive(bytes.NewReader(append(buf, bad...))); err == nil {
			t.Fatal("accepted additional B2 wire capability")
		}
	}
	for _, change := range []func(*TransactionRequest){
		func(r *TransactionRequest) { r.B2Evidence = nil },
		func(r *TransactionRequest) { r.Managed.InstallationID = "" },
		func(r *TransactionRequest) { r.Managed.Version++ },
		func(r *TransactionRequest) { r.Managed.OperationID = randomHex(16) },
		func(r *TransactionRequest) { r.Managed.Kind = "exec" },
		func(r *TransactionRequest) { r.Managed.ReleaseBundleID = randomHex(32) },
		func(r *TransactionRequest) { r.Managed.WatchPIDs = []uint32{19} },
		func(r *TransactionRequest) { r.LockIDs = []LockIdentity{{Volume: 1, Index: 2}} },
		func(r *TransactionRequest) { r.StateDir = r.InstallDir },
		func(r *TransactionRequest) { r.CustomStateDir = true },
		func(r *TransactionRequest) {
			r.Managed = nil
			r.B2Evidence = nil
			r.StateDir = r.InstallDir
			r.StateDirs = []string{r.InstallDir}
		},
	} {
		bad, m := r, *r.Managed
		bad.Managed = &m
		change(&bad)
		if validateRequest(bad) == nil {
			t.Fatal("accepted unrelated B2 operation or unbound legacy fallback")
		}
	}
	p := make(processSet)
	defer p.close()
	if p.addB2([]uint32{windows.GetCurrentProcessId()}, r.InstallDir) == nil {
		t.Fatal("accepted supervisor as watched desktop")
	}
	if CheckManagedHelper(t.Context(), r.HelperSourcePath) == nil {
		t.Fatal("accepted unprotected helper")
	}
}

func TestMaintenanceLockIdentityRecheck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fixture.lock")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := windows.Handle(f.Fd())
	id, err := identifyFile(h)
	if err != nil {
		t.Fatal(err)
	}
	l := maintenanceLock{file: h, id: id}
	l.id.Index++
	if err = l.tryLock(admissionByte, 0); err == nil {
		t.Fatal("accepted changed lock object")
	}
	l.id = id
	if err = l.tryLock(admissionByte, 0); err != nil {
		t.Fatal(err)
	}
	if err = l.release(admissionByte); err != nil {
		t.Fatal(err)
	}
}

func TestMaintenanceLockReplacedAfterPreflight(t *testing.T) {
	dir := t.TempDir()
	preflight, err := pinDomains([]string{dir}, true)
	if err != nil {
		t.Fatal(err)
	}
	ids := preflight.identities()
	if err = preflight.close(); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(dir, "session-activity.lock")
	if err = os.Rename(lock, lock+".old"); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(lock, []byte{}, 0600); err != nil {
		t.Fatal(err)
	}
	if locks, err := reserveBoundMaintenance(dir, serviceSnapshot{}, ids); err == nil {
		locks.close()
		t.Fatal("accepted same path with a different lock file")
	}
}
