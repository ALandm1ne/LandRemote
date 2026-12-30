package prefs

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestStoreConnectionSummary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prefs.json")
	const legacy = `{"version":1,"peers":{"host":{"transfer":{"clipboardSync":false}}}}`
	if err := os.WriteFile(path, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	read := func() PeerOverride {
		t.Helper()
		cfg, err := NewStore(path).LoadExisting()
		if err != nil || cfg.ForPeer("host").Transfer.ClipboardSync {
			t.Fatalf("lost sharing restriction, err=%v", err)
		}
		return cfg.Peers["host"]
	}
	o := read()
	if o.LastConnectedAt != 0 || o.LastRoute != "" || o.LastRTTMs != 0 {
		t.Fatal("legacy peer unexpectedly has history")
	}
	save := func() error {
		return NewStore(path).Update(func(cfg *Config) error {
			cfg.SetPeer("host", o)
			return nil
		})
	}
	o.LastConnectedAt, o.LastRTTMs = 1730000000, 21
	for _, route := range []string{"", "lan", "mesh", "direct", "signal"} {
		o.LastRoute = route
		if err := save(); err != nil || !reflect.DeepEqual(read(), o) {
			t.Fatalf("route %q did not round-trip, err=%v", route, err)
		}
	}
	o.LastRoute = "signal/untrusted"
	before := readFile(t, path)
	if save() == nil || !bytes.Equal(before, readFile(t, path)) {
		t.Fatal("saved a noncanonical route")
	}
	if err := os.WriteFile(path, bytes.Replace(before, []byte(`"signal"`), []byte(`"signal/untrusted"`), 1), 0600); err != nil {
		t.Fatal(err)
	}
	if got := read(); got.LastConnectedAt != 0 || got.LastRoute != "" || got.LastRTTMs != 0 {
		t.Fatal("untrusted history was projected")
	}
}

func TestStoreRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "prefs.json")
	s := NewStore(path)
	c, err := s.Load()
	if err != nil || !reflect.DeepEqual(c, DefaultConfig()) {
		t.Fatalf("missing: %+v %v", c, err)
	}
	c.Global.Media.BitrateMbps = 99
	c.Global.Media.HDR = true
	c.Global.Audio.Muted = true
	c.Global.Viewport.SavedWindowRect = &WindowRect{-1600, -200, 1000, 720}
	c.Global.Display.DPIByResolution = map[string]int{"1920x1080": 125}
	c.Peers["peer"] = PeerOverride{
		Media:    MediaOverride{BitrateMbps: new(0), HDR: new(false)},
		Audio:    AudioOverride{Volume: new(0), Muted: new(false), OutputDeviceID: new("")},
		Viewport: ViewportOverride{RememberWindowBounds: new(false)},
		Display:  DisplayOverride{DPIByResolution: map[string]int{}},
		Transfer: TransferOverride{ClipboardSync: new(false), FileDropEnabled: new(false)},
	}
	if err := s.Save(c); err != nil {
		t.Fatal(err)
	}
	loaded, err := NewStore(path).Load()
	if err != nil || !reflect.DeepEqual(c, loaded) {
		t.Fatalf("lost overrides: %s, %v", readFile(t, path), err)
	}
	p := loaded.ForPeer("peer")
	if p.Media.BitrateMbps != 0 || p.Media.HDR || p.Audio.Muted || p.Audio.Volume != 0 ||
		p.Viewport.SavedWindowRect != nil || len(p.Display.DPIByResolution) != 0 ||
		p.Transfer.ClipboardSync || p.Transfer.FileDropEnabled {
		t.Fatalf("override changed: %+v", p)
	}
	if !reflect.DeepEqual(loaded.ForPeer("unknown"), c.Global) {
		t.Fatal("new peer did not inherit")
	}
	before := readFile(t, path)
	abort := errors.New("abort")
	err = s.Update(func(c *Config) error { delete(c.Peers, "peer"); return abort })
	if !errors.Is(err, abort) {
		t.Fatal(err)
	}
	c.Peers["bad"] = PeerOverride{Media: MediaOverride{FPSCap: new(1)}}
	if s.Save(c) == nil {
		t.Fatal("saved invalid peer")
	}
	if s.Update(func(c *Config) error { c.Global.Audio.Volume = 101; return nil }) == nil {
		t.Fatal("saved invalid global")
	}
	if !bytes.Equal(before, readFile(t, path)) {
		t.Fatal("failed edit replaced snapshot")
	}
}

func TestStoreV1AudioOutputRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prefs.json")
	const old = `{"version":1,"global":{"audio":{"outputDeviceId":"old-global"}},"peers":{
		"omitted":{"audio":{"volume":0}},
		"cleared":{"audio":{"outputDeviceId":null}},
		"default":{"audio":{"outputDeviceId":""}},
		"pinned":{"audio":{"outputDeviceId":"\ud83c\udfa7"}}
	}}`
	if err := os.WriteFile(path, []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	check := func(global string) {
		t.Helper()
		cfg, err := NewStore(path).LoadExisting()
		if err != nil || cfg.Version != 1 || cfg.ForPeer("omitted").Audio.Volume != 0 {
			t.Fatalf("invalid V1 snapshot: %+v %v", cfg, err)
		}
		for peer, want := range map[string]*string{"omitted": nil, "cleared": nil, "default": new(""), "pinned": new("🎧")} {
			if got := cfg.Peers[peer].Audio.OutputDeviceID; !reflect.DeepEqual(got, want) {
				t.Fatalf("%s lost override: %s", peer, readFile(t, path))
			}
			effective := global
			if want != nil {
				effective = *want
			}
			if got := cfg.ForPeer(peer).Audio.OutputDeviceID; got != effective {
				t.Fatalf("%s resolved %q, want %q", peer, got, effective)
			}
		}
	}
	check("old-global")
	boundary := strings.Repeat("音", 170) + "ab"
	if err := NewStore(path).Update(func(c *Config) error {
		c.Global.Audio.OutputDeviceID = boundary
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	check(boundary)
	for _, bad := range []string{boundary + "x", "bad\x00id", "\xff"} {
		if err := NewStore(path).Update(func(c *Config) error {
			c.Peers["pinned"] = PeerOverride{Audio: AudioOverride{OutputDeviceID: &bad}}
			return nil
		}); err == nil {
			t.Fatal("saved malformed output ID")
		}
	}
	check(boundary)
}

func TestPartialAndFutureSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prefs.json")
	s := NewStore(path)
	const partial = `{"version":1,"newKey":{},"global":{"audio":{"volume":0,"future":true}},"peers":{"a":{"media":{"fpsCap":15},"future":true}}}`
	if err := os.WriteFile(path, []byte(partial), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := s.Load()
	want := Defaults()
	want.Audio.Volume, want.Media.FPSCap = 0, 15
	if err != nil || !reflect.DeepEqual(c.ForPeer("a"), want) {
		t.Fatalf("%+v %v", c, err)
	}
	const future = `{"version":2,"global":"different format"}`
	if err := os.WriteFile(path, []byte(future), 0600); err != nil {
		t.Fatal(err)
	}
	c, err = s.Load()
	if !errors.Is(err, ErrVersion) || c.Global.Transfer.ClipboardSync || c.Global.Transfer.FileDropEnabled {
		t.Fatalf("future format: %+v %v", c, err)
	}
	if !errors.Is(s.Save(DefaultConfig()), ErrVersion) || string(readFile(t, path)) != future {
		t.Fatal("overwrote unknown version")
	}
}

func TestStoreCorruptRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prefs.json")
	s := NewStore(path)
	for i, bad := range []string{
		`{`, `null`, `{}`, `{"version":1}{}`, `{"version":1,"global":{"audio":{"volume":1e80}}}`,
		`{"version":1,"global":{"transfer":{"clipboardSync":"false"}}}`,
		`{"version":1,"global":null}`, `{"version":1,"peers":null}`,
		`{"version":1,"peers":{"x":null}}`,
		`{"version":1,"global":{"transfer":{"clipboardSync":null}}}`,
		`{"version":1,"peers":{"a":{"transfer":null}}}`,
		`{"version":1,"peers":{"a":{"transfer":{"fileDropEnabled":null}}}}`,
		`{"version":1,"peers":{"":{"media":{"hdr":true}}}}`,
		`{"version":1,"peers":{"a":{"viewport":{"defaultWindowed":3}}}}`,
		`{"version":1,"peers":{"a":{"audio":{"outputDeviceId":"\ud83c"}}}}`,
		`{"version":1,"global":{"audio":{"outputDeviceId":"\udfa7"}}}`,
		"{\"version\":1,\"name\":\"\xff\"}",
	} {
		if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		c, err := s.Load()
		if !errors.Is(err, ErrCorrupt) || c.Global.Transfer.ClipboardSync || c.Global.Transfer.FileDropEnabled ||
			c.Global.Viewport != Defaults().Viewport || len(c.Peers) != 0 {
			t.Fatalf("%q: %+v %v", bad, c, err)
		}
		files, err := filepath.Glob(path + ".corrupt-*")
		if err != nil || len(files) != i+1 {
			t.Fatalf("missing backups: %v %v", files, err)
		}
		found := false
		for _, name := range files {
			found = found || string(readFile(t, name)) == bad
		}
		if !found {
			t.Fatal("backup did not retain original bytes")
		}
		repaired, err := s.Load()
		if err != nil || !reflect.DeepEqual(repaired, c) {
			t.Fatal("recovery was not durable")
		}
	}
	for _, invalid := range []string{"", filepath.Dir(path)} {
		got, err := NewStore(invalid).Load()
		if err == nil || errors.Is(err, ErrCorrupt) || got.Global.Transfer.ClipboardSync || got.Global.Transfer.FileDropEnabled {
			t.Fatalf("unexpected I/O fallback: %v", err)
		}
	}
}

func TestPublicationFailureRemovesTemporaryFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "destination")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	// Force the final rename to fail after the temporary file has synced.
	if err := NewStore(path).save(DefaultConfig()); err == nil {
		t.Fatal("replaced a directory")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "destination" || !entries[0].IsDir() {
		t.Fatalf("failed publication changed destination or left temporary files: %v %v", entries, err)
	}
}

func TestStoreConcurrentUpdates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prefs.json")
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			s := NewStore(path)
			if err := s.Update(func(c *Config) error {
				c.Global.Media.BitrateMbps++
				return nil
			}); err != nil {
				t.Error(err)
			}
			c, err := s.Load()
			if err != nil || c.Global.Media.BitrateMbps < 1 {
				t.Errorf("reader observed partial update: %+v %v", c, err)
			}
		})
	}
	wg.Wait()
	c, err := NewStore(path).Load()
	if err != nil || c.Global.Media.BitrateMbps != 16 {
		t.Fatalf("lost update: %+v %v", c, err)
	}
	files, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(files) != 1 {
		t.Fatalf("left temporary files: %v %v", files, err)
	}
}
