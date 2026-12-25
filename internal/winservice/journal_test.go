package winservice

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFilePolicyJournalRoundTripAndFailClosed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "sas-journal.json")
	j := &FilePolicyJournal{Path: path}

	if orig, pending, err := j.Load(); err != nil || orig || pending {
		t.Fatalf("missing file load = (%t, %t, %v)", orig, pending, err)
	}
	if err := j.Save(false); err != nil {
		t.Fatalf("save(false): %v", err)
	}
	if orig, pending, err := j.Load(); err != nil || orig || !pending {
		t.Fatalf("load(false) = (%t, %t, %v)", orig, pending, err)
	}
	// Overwrite atomically with originalExisted=true.
	if err := j.Save(true); err != nil {
		t.Fatalf("save(true): %v", err)
	}
	if orig, pending, err := j.Load(); err != nil || !orig || !pending {
		t.Fatalf("load(true) = (%t, %t, %v)", orig, pending, err)
	}
	if err := j.Clear(); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if err := j.Clear(); err != nil {
		t.Fatalf("idempotent clear: %v", err)
	}
	if orig, pending, err := j.Load(); err != nil || orig || pending {
		t.Fatalf("after clear load = (%t, %t, %v)", orig, pending, err)
	}

	// Corrupt or invalid pending=false records must fail closed.
	for _, raw := range []string{"{broken", `{"pending":false,"original_existed":true}`, `{"pending":true,"extra":1}`} {
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := j.Load(); err == nil {
			t.Fatalf("accepted invalid journal %q", raw)
		}
	}
	var empty FilePolicyJournal
	if err := empty.Save(false); err == nil {
		t.Fatal("empty path save succeeded")
	}
}

func TestSASControllerWithFileJournalCrashRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sas-journal.json")
	j := &FilePolicyJournal{Path: path}
	b := &sasMemory{exists: false}
	// Simulate crash after Save(false) + WritePolicy(1) before restore.
	if err := j.Save(false); err != nil {
		t.Fatal(err)
	}
	b.exists, b.value = true, 1
	c := &SASController{Backend: b, Journal: j, AllowTemporaryPolicy: true}
	if err := c.Reconcile(); err != nil {
		t.Fatalf("reconcile after crash: %v", err)
	}
	if b.exists {
		t.Fatal("temporary policy was not deleted on reconcile")
	}
	if _, pending, err := j.Load(); err != nil || pending {
		t.Fatalf("journal not cleared: pending=%t err=%v", pending, err)
	}
}
