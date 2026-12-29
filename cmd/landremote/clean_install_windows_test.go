package main

import "testing"

func TestCleanProgramScope(t *testing.T) {
	for _, name := range []string{".local", "DisplayRecovery", "display-restore-journal.json", "super-screen-restore-journal.json", "sas-policy-journal.json", "device-key.json", "my.exe", "custom.dll", "custom-user-note.txt", "0.2.6", "unins123.exe.bak"} {
		if packagedEntry(name, false) || packagedEntry(name, true) {
			t.Errorf("unsafe cleanup of %s", name)
		}
	}
	for _, name := range []string{"landremote.exe", "landremote-qt.exe", "landremote-update.exe", "landremote-service.exe", "b2-setup.exe", "Qt6Quick.dll", "dxcompiler.dll", "dxil.dll", "unins000.dat"} {
		if !packagedEntry(name, false) || packagedEntry(name, true) {
			t.Errorf("program file %s", name)
		}
	}
}
