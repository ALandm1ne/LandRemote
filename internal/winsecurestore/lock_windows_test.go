package winsecurestore

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestLegacyHandleBlocksCutover(t *testing.T) {
	base, dir := tempPin(t)
	name := string(ActivityLock)
	path := filepath.Join(base, name)
	must(t, os.WriteFile(path, []byte{0, 0}, 0600))
	n, err := windows.UTF16PtrFromString(path)
	must(t, err)
	// Exact LAB-B02 positive control. No WRITE_DATA, APPEND or DELETE.
	h, err := windows.CreateFile(n, windows.GENERIC_READ, sharePinned, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	must(t, err)
	id, err := identify(h, File)
	must(t, err)
	legacy := &byteLock{file: &object{h: h, id: id}}
	defer legacy.close()
	old, err := ntChild(dir, name, File, fileWrite, sharePinned, nil)
	must(t, err)
	other := &byteLock{file: old}
	defer other.close()
	restore := protectTestFile(t, dir, name)
	must(t, legacy.take(admissionByte, true))
	if err := other.take(admissionByte, false); !errors.Is(err, ErrBusy) {
		t.Fatalf("read-only legacy X1 did not block S1: %v", err)
	}
	must(t, legacy.release(admissionByte))
	must(t, other.close())
	restore()
	// No lock held, yet the old handle is still dangerous. The no-share
	// pin is required independently of the byte and DACL checks.
	if f, err := pinLegacyFile(dir, name, id.File, fileWrite); !errors.Is(err, ErrBusy) {
		if f != nil {
			f.Close()
		}
		t.Fatalf("cutover admitted an unlocked old handle: %v", err)
	}
	must(t, legacy.close())
	f, err := pinLegacyFile(dir, name, id.File, fileWrite)
	must(t, err)
	if reopened, err := ntChild(dir, name, File, fileRead, sharePinned, nil); err == nil {
		reopened.Close()
		t.Fatal("legacy domain reopened during fence")
	}
	must(t, f.Close())
	t.Log("GENERIC_READ acquired X1 after DACL tightening. A residual unlocked handle also blocked cutover.")
	t.Run("two-byte-order", testActivityOrder)
	t.Run("multi-domain-order", testMaintenanceOrder)
}

func testLock(t *testing.T, dir *object, name string) *byteLock {
	t.Helper()
	file, err := ntChild(dir, name, MachineLock, fileWrite, sharePinned, nil)
	must(t, err)
	l := &byteLock{file: file}
	t.Cleanup(func() { must(t, l.close()) })
	return l
}

func testActivityOrder(t *testing.T) {
	base, dir := tempPin(t)
	name := "lease"
	must(t, os.WriteFile(filepath.Join(base, name), nil, 0600))
	first := testLock(t, dir, name)
	probe := testLock(t, dir, name)
	session, err := admit(first, func() error {
		if first.held != [2]bool{false, true} {
			t.Fatal("check without S1 alone")
		}
		must(t, probe.take(activeByte, true))
		must(t, probe.release(activeByte))
		return nil
	}, func() error {
		if first.held != [2]bool{true, true} {
			t.Fatal("register without S0 and S1")
		}
		if err := probe.take(admissionByte, true); !errors.Is(err, ErrBusy) {
			t.Fatal("S1 released early", err)
		}
		return nil
	})
	must(t, err)
	defer session.Close()
	if first.held != [2]bool{true, false} {
		t.Fatal("did not retain just S0")
	}
	must(t, session.TryReconnect(func() error {
		if first.held != [2]bool{true, true} {
			t.Fatal("reconnect missing S1")
		}
		return nil
	}))
	// A second activity may hold shared 0 at the same time.
	second, err := admit(testLock(t, dir, name), allowTest, allowTest)
	must(t, err)
	must(t, second.Close())
	must(t, probe.take(admissionByte, true))
	if _, err := admit(testLock(t, dir, name), allowTest, allowTest); !errors.Is(err, ErrBusy) {
		t.Fatal("admitted under X1", err)
	}
	if err := session.TryReconnect(func() error { t.Fatal("checked before S1"); return nil }); !errors.Is(err, ErrBusy) {
		t.Fatal("reconnect did not fail immediately under X1", err)
	}
	if err := probe.take(activeByte, true); !errors.Is(err, ErrBusy) {
		t.Fatal("S0 released before cleanup", err)
	}
	must(t, probe.release(admissionByte))
	if !errors.Is(session.TryReconnect(allowTest), fs.ErrClosed) {
		t.Fatal("reconnected a sealed lease")
	}
	must(t, session.Close())
	must(t, probe.take(activeByte, true))
	must(t, probe.release(activeByte))
	denied := errors.New("denied")
	if _, err := admit(testLock(t, dir, name), func() error { return denied }, allowTest); !errors.Is(err, denied) {
		t.Fatal(err)
	}
	must(t, probe.take(admissionByte, true))
}

func allowTest() error { return nil }

func testMaintenanceOrder(t *testing.T) {
	base, dir := tempPin(t)
	var domains, probes []*byteLock
	for _, name := range []string{"one", "two"} {
		must(t, os.WriteFile(filepath.Join(base, name), nil, 0600))
		domains = append(domains, testLock(t, dir, name))
		probes = append(probes, testLock(t, dir, name))
	}
	if domains[0].file.id.File.compare(domains[1].file.id.File) < 0 {
		domains[0], domains[1] = domains[1], domains[0]
	}
	verify := func() error {
		if domains[0].file.id.File.compare(domains[1].file.id.File) >= 0 {
			t.Fatal("unsorted domains")
		}
		for _, p := range probes {
			if err := p.take(admissionByte, false); !errors.Is(err, ErrBusy) {
				t.Fatal("X1 missing", err)
			}
			must(t, p.take(activeByte, false))
			must(t, p.release(activeByte))
		}
		return nil
	}
	recheck := func() error {
		for _, p := range probes {
			for _, off := range []uint32{activeByte, admissionByte} {
				if err := p.take(off, false); !errors.Is(err, ErrBusy) {
					t.Fatal("missing exclusive lock", off, err)
				}
			}
		}
		return nil
	}
	m, err := beginMaintenance(nil, domains, nil, verify, recheck)
	must(t, err)
	defer m.Close()
	must(t, m.ReleaseActive())
	must(t, verify())
	must(t, m.AcquireActive(verify, recheck))
	must(t, m.Close())
	for _, p := range probes {
		must(t, p.take(admissionByte, true))
		must(t, p.take(activeByte, true))
	}
}
