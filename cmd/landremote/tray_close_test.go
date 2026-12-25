package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestManagerClosePreference(t *testing.T) {
	dir := t.TempDir()
	assertMode := func(want managerCloseMode) {
		t.Helper()
		got, err := managerCloseSetting(dir)
		if err != nil || got != want {
			t.Fatalf("close mode: got %v (%v), want %v", got, err, want)
		}
	}
	assertMode(hideManager)
	for _, mode := range []managerCloseMode{quitManager, quitManager, hideManager, hideManager} {
		if err := setManagerCloseSetting(dir, mode); err != nil {
			t.Fatal(err)
		}
		assertMode(mode)
	}
	if err := setManagerCloseSetting(dir, 99); err == nil {
		t.Fatal("accepted unknown preference")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("hide should not change another setting: entries=%d, err=%v", len(entries), err)
	}
	if hideManager.exits(true) || !hideManager.exits(false) || !quitManager.exits(true) || !quitManager.exits(false) {
		t.Fatal("incorrect close action")
	}
}

func TestManagerClosePreferenceFailsSafe(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, quitOnManagerCloseFile)
	if err := os.WriteFile(path, []byte("unrelated"), 0600); err != nil {
		t.Fatal(err)
	}
	mode, err := managerCloseSetting(dir)
	if err == nil || !mode.exits(true) {
		t.Fatal("bad preference would leave the host hidden")
	}
	if err := setManagerCloseSetting(dir, hideManager); err == nil {
		t.Fatal("overwrote invalid entry")
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "unrelated" {
		t.Fatal("unrelated data changed")
	}
}
