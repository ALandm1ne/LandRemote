package main

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"landremote/internal/prefs"
)

func TestMediaPreferences(t *testing.T) {
	dir, id := t.TempDir(), strings.Repeat("ab", 32)
	defaults := defaultPeerMediaConfig()
	if got, err := loadPeerMediaConfig(dir, id); err != nil || got != defaults {
		t.Fatal(got, err)
	}
	if err := savePeerMediaConfig(dir, "../"+id, defaults); err == nil {
		t.Fatal("invalid peer accepted")
	}
	path := filepath.Join(dir, "peer-media-"+id+".json")
	if err := os.WriteFile(path, []byte(`{"fpsCap":15}`), 0600); err != nil {
		t.Fatal(err)
	}
	want := defaults
	want.FPSCap = 15
	if got, err := loadPeerMediaConfig(dir, strings.ToUpper(id)); err != nil || got != want {
		t.Fatal(got, err)
	}
	for _, invalid := range []string{`{"bitrateMbps":-1}`, `{"bitrateMbps":301}`, `{"fpsCap":241}`, `{"encoderMode":"fast"}`, `{"audioBitrateKbps":100}`, `{"audioBitrateKbps":511}`, `{"audioJitterMode":"fast"}`} {
		if err := os.WriteFile(path, []byte(invalid), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadPeerMediaConfig(dir, id); err == nil {
			t.Fatal(invalid)
		}
	}
	for _, rate := range []uint32{256, 320, 510} {
		high := peerMediaConfig{BitrateMbps: 80, FPSCap: 30, EncoderMode: "software", AudioBitrateKbps: rate, AudioJitterMode: "smooth"}
		if err := savePeerMediaConfig(dir, strings.ToUpper(id), high); err != nil {
			t.Fatal(rate, err)
		}
		if got, err := loadPeerMediaConfig(dir, id); err != nil || got != high {
			t.Fatal(rate, got, err)
		}
	}
	want = peerMediaConfig{BitrateMbps: 80, FPSCap: 30, EncoderMode: "software", AudioBitrateKbps: 192, AudioJitterMode: "smooth"}
	if err := savePeerMediaConfig(dir, strings.ToUpper(id), want); err != nil {
		t.Fatal(err)
	}
	if got, err := loadPeerMediaConfig(dir, id); err != nil || got != want {
		t.Fatal(got, err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := updateMediaPrefs(dir, id, func(c peerMediaConfig) (peerMediaConfig, error) { c.BitrateMbps++; return c, nil })
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	want.BitrateMbps += 8
	if got, err := loadPeerMediaConfig(dir, id); err != nil || got != want {
		t.Fatal(got, err)
	}
}

func TestControllerUISettings(t *testing.T) {
	dir := t.TempDir()
	want := defaultControllerUIConfig()
	check := func() {
		t.Helper()
		if got, err := loadControllerUIConfig(dir); err != nil || got != want {
			t.Fatal(got, want, err)
		}
	}
	check()
	if err := os.WriteFile(filepath.Join(dir, "controller-ui.json"), []byte(`{"audioVolume":0,"hudVisible":false}`), 0600); err != nil {
		t.Fatal(err)
	}
	want.AudioVolume, want.HudVisible = 0, false
	check()
	want.HudExpanded, want.HudPosX, want.HudPosY = true, 0, 1
	if err := saveControllerUIConfig(dir, want); err != nil {
		t.Fatal(err)
	}
	check()
	for _, bad := range []controllerUIConfig{{AudioVolume: -1}, {AudioVolume: 101}, {HudPosX: -.1}, {HudPosY: 1.1}, {HudPosX: math.NaN()}, {HudPosY: math.Inf(1)}} {
		if err := saveControllerUIConfig(dir, bad); err == nil {
			t.Fatal("invalid UI saved", bad)
		}
	}
	check()
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := updateControllerUI(dir, func(c *controllerUIConfig) { c.AudioVolume++ })
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	want.AudioVolume += 8
	check()
}

func TestAudioOutputPreferences(t *testing.T) {
	dir, id := t.TempDir(), strings.Repeat("ab", 32)
	for _, device := range []string{"", "音频 {opaque}"} {
		p := defaultPeerMediaConfig()
		p.AudioOutputDeviceID = &device
		if err := savePeerMediaConfig(dir, id, p); err != nil {
			t.Fatal(err)
		}
		got, err := loadPeerMediaConfig(dir, id)
		if err != nil || got.AudioOutputDeviceID == nil || *got.AudioOutputDeviceID != device {
			t.Fatal("lost selection", err)
		}
	}
	for _, bad := range []string{"bad\x00id", "\xff", strings.Repeat("音", 171)} {
		p := defaultPeerMediaConfig()
		p.AudioOutputDeviceID = &bad
		if validateControllerUI(controllerUIConfig{AudioOutputDeviceID: bad}) == nil || validatePeerMediaConfig(p) == nil {
			t.Fatal("invalid id accepted")
		}
	}
}

func TestMediaPrefsAudioOutputRestartAndReplay(t *testing.T) {
	dir, id := t.TempDir(), strings.Repeat("ab", 32)
	putPrefsFixture(t, filepath.Join(dir, "prefs.json"), `{"version":1,"global":{"audio":{"outputDeviceId":"global"}},"peers":{"`+id+`":{"media":{"fpsCap":60}}}}`)
	reopen := func(want *string, effective string) {
		t.Helper()
		media, err := loadPeerMediaConfig(dir, id)
		if err != nil || media.FPSCap != 60 || !reflect.DeepEqual(media.AudioOutputDeviceID, want) {
			t.Fatalf("lost override on restart: %+v %v", media, err)
		}
		ui, err := loadControllerUIConfig(dir)
		if err != nil {
			t.Fatal(err)
		}
		// A fresh media binding must replay the current choice even when
		// enumeration has not completed, including a disconnected pin.
		v := &localViewer{peer: id, media: media, ui: ui}
		var sent []outputRequest
		for range 2 {
			v.liveMedia = &viewerMediaControls{setOutputDevice: func(r outputRequest) { sent = append(sent, r) }}
			v.requestOutput(outputList{})
			v.liveMedia = nil
		}
		if len(sent) != 2 || sent[0].id != effective || sent[1].id != effective || sent[1].seq <= sent[0].seq {
			t.Fatalf("unexpected replay: %+v, want %q", sent, effective)
		}
	}
	reopen(nil, "global")
	for _, choice := range []*string{new(""), new("offline-headphones"), nil} {
		_, err := updateMediaPrefs(dir, id, func(c peerMediaConfig) (peerMediaConfig, error) {
			c.AudioOutputDeviceID = choice
			return c, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		ui, err := updateControllerUI(dir, func(c *controllerUIConfig) { c.AudioOutputDeviceID += "-new" })
		if err != nil {
			t.Fatal(err)
		}
		effective := ui.AudioOutputDeviceID
		if choice != nil {
			effective = *choice
		}
		reopen(choice, effective)
	}
}

func TestMediaPrefsCanceledOutputCannotReplacePin(t *testing.T) {
	dir, id := t.TempDir(), strings.Repeat("ab", 32)
	pinned := defaultPeerMediaConfig()
	pinned.AudioOutputDeviceID = new("headphones")
	if err := savePeerMediaConfig(dir, id, pinned); err != nil {
		t.Fatal(err)
	}
	allowed := func() bool {
		// Simulate supersession after sync, immediately before publication.
		files, err := filepath.Glob(filepath.Join(dir, ".prefs-*"))
		if err != nil {
			t.Fatal(err)
		}
		return len(files) == 0
	}
	_, err := updateMediaPrefsIf(dir, id, allowed, func(c peerMediaConfig) (peerMediaConfig, error) {
		c.AudioOutputDeviceID = new("")
		return c, nil
	})
	if !errors.Is(err, context.Canceled) || !allowed() {
		t.Fatalf("stale edit was published or left staging files: %v", err)
	}
	if got, err := loadPeerMediaConfig(dir, id); err != nil || !reflect.DeepEqual(got, pinned) {
		t.Fatalf("pin changed after cancellation: %+v %v", got, err)
	}
}

func putPrefsFixture(t *testing.T, path, raw string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
}

func readSessionPrefs(t *testing.T, dir string) prefs.Config {
	t.Helper()
	path, err := prefsStorePath(dir)
	if err != nil {
		t.Fatal(err)
	}
	var c prefs.Config
	err = withLockedPrefs(path, nil, func(s *lockedPrefs) error {
		if s.missing {
			return os.ErrNotExist
		}
		c = s.config
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSessionPrefsLazyMigration(t *testing.T) {
	dir, id, other := t.TempDir(), strings.Repeat("ab", 32), strings.Repeat("cd", 32)
	legacy := map[string]string{
		"peer-media-" + id + ".json":    `{"bitrateMbps":80,"fpsCap":60,"encoderMode":"software","audioBitrateKbps":192,"audioJitterMode":"smooth","audioOutputDeviceId":"音频 {opaque}"}`,
		"peer-display-" + id + ".json":  `{"superScreenOnConnect":true,"resolutionMode":"custom","customWidth":1920,"customHeight":1080,"refreshHz":120,"dpiMode":"custom","dpiByResolution":{"1920x1080":150},"restoreOnDisconnect":false}`,
		"peer-transfer-" + id + ".json": `{"clipboardSync":false,"fileTransfer":false}`,
		"peer-media-" + other + ".json": `{"fpsCap":30,"audioOutputDeviceId":""}`,
	}
	for name, raw := range legacy {
		putPrefsFixture(t, filepath.Join(dir, name), raw)
	}
	uiPath := filepath.Join(dir, "controller-ui.json")
	putPrefsFixture(t, uiPath, `{"audioVolume":23,"audioOutputDeviceId":"global","themeMode":"dark","hudVisible":false}`)
	wantMedia := peerMediaConfig{BitrateMbps: 80, FPSCap: 60, EncoderMode: "software", AudioBitrateKbps: 192, AudioJitterMode: "smooth", AudioOutputDeviceID: new("音频 {opaque}")}
	wantDisplay := peerDisplayConfig{SuperScreenOnConnect: true, ResolutionMode: "custom", CustomWidth: 1920, CustomHeight: 1080, RefreshHz: 120, DPIMode: "custom", DPIByResolution: map[string]uint32{"1920x1080": 150}, RestoreOnDisconnect: new(false)}
	wantUI := defaultControllerUIConfig()
	wantUI.AudioVolume, wantUI.AudioOutputDeviceID, wantUI.ThemeMode, wantUI.HudVisible = 23, "global", "dark", false
	p := preferencesFor(dir, id)
	if p != preferencesFor(dir, strings.ToUpper(id)) {
		t.Fatal("split authorization state")
	}
	check := func() {
		t.Helper()
		if got, err := loadPeerMediaConfig(dir, id); err != nil || !reflect.DeepEqual(got, wantMedia) {
			t.Fatal(got, err)
		}
		if got, err := loadPeerDisplayConfig(dir, id); err != nil || !reflect.DeepEqual(got, wantDisplay) {
			t.Fatal(got, err)
		}
		if got, err := loadControllerUIConfig(dir); err != nil || got != wantUI {
			t.Fatal(got, err)
		}
		if got, err := p.read(); err != nil || got != (peerFeatures{}) {
			t.Fatal(got, err)
		}
	}
	check()
	if _, err := os.Stat(filepath.Join(dir, "prefs.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("read created store", err)
	}
	if _, err := updateMediaPrefs(dir, id, func(c peerMediaConfig) (peerMediaConfig, error) { c.FPSCap = 90; return c, nil }); err != nil {
		t.Fatal(err)
	}
	wantMedia.FPSCap = 90
	check()
	c := readSessionPrefs(t, dir)
	if len(c.Peers) != 2 || c.Global.Audio.Volume != 23 || c.Global.Audio.OutputDeviceID != "global" ||
		c.ForPeer(other).Media.FPSCap != 30 || !reflect.DeepEqual(c.Peers[other].Audio.OutputDeviceID, new("")) {
		t.Fatal(c)
	}
	if err := saveControllerUIConfig(dir, wantUI); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(uiPath)
	var shell map[string]any
	if err != nil || json.Unmarshal(data, &shell) != nil || shell["themeMode"] != "dark" || shell["hudVisible"] != false {
		t.Fatal(string(data), err)
	}
	for key := range shell {
		switch key {
		case "themeMode", "closeModeConfigured", "hudVisible", "hudExpanded", "hudPosX", "hudPosY":
		default:
			t.Fatal("unexpected UI field", key)
		}
	}
	for name, raw := range legacy {
		path := filepath.Join(dir, name)
		if data, err := os.ReadFile(path); err != nil || string(data) != raw {
			t.Fatal("legacy changed", name, err)
		}
		putPrefsFixture(t, path, "{")
	}
	putPrefsFixture(t, uiPath, `{"themeMode":"dark","hudVisible":false,"audioVolume":"stale","audioOutputDeviceId":"stale"}`)
	check()
	if err := removePeerDisplayConfig(dir, id); err != nil {
		t.Fatal(err)
	}
	wantDisplay = defaultPeerDisplayConfig()
	check()
}

func TestSessionPrefsSparseOverrides(t *testing.T) {
	dir, id := t.TempDir(), strings.Repeat("ab", 32)
	path, _ := prefsStorePath(dir)
	want := prefs.PeerOverride{
		Media:    prefs.MediaOverride{Codec: new("av1"), Chroma444: new(true), HDR: new(true), QualityPreset: new("high")},
		Viewport: prefs.ViewportOverride{ScaleMode: new(prefs.ScaleFill)},
		Display:  prefs.DisplayOverride{RefreshHz: new(144)},
		Audio:    prefs.AudioOverride{Volume: new(0), Muted: new(true)},
		Transfer: prefs.TransferOverride{ClipboardSync: new(false), FileDropEnabled: new(false)},
	}
	err := withLockedPrefs(path, nil, func(s *lockedPrefs) error {
		s.config.Global.Media.FPSCap = 60
		s.config.Global.Audio.OutputDeviceID = "global"
		s.config.Peers[id] = want
		return s.store.Save(s.config)
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, device := range []*string{new(""), new("音频 {opaque}"), nil} {
		got, err := updateMediaPrefs(dir, id, func(c peerMediaConfig) (peerMediaConfig, error) {
			c.BitrateMbps = 70
			c.AudioOutputDeviceID = device
			return c, nil
		})
		if err != nil || got.FPSCap != 60 {
			t.Fatal(got, err)
		}
		want.Media.BitrateMbps = new(70)
		want.Audio.OutputDeviceID = device
		cfg := readSessionPrefs(t, dir)
		if !reflect.DeepEqual(cfg.Peers[id], want) || cfg.Global.Audio.OutputDeviceID != "global" {
			t.Fatal(cfg)
		}
		loaded, err := loadPeerMediaConfig(dir, id)
		if err != nil || !reflect.DeepEqual(loaded, got) {
			t.Fatal(loaded, err)
		}
	}
	if err := savePeerMediaConfig(dir, id, defaultPeerMediaConfig()); err != nil {
		t.Fatal(err)
	}
	p := readSessionPrefs(t, dir).ForPeer(id)
	if p.Media.FPSCap != 0 || p.Media.Codec != "av1" || !p.Media.HDR || !p.Media.Chroma444 || p.Media.QualityPreset != "high" ||
		p.Viewport.ScaleMode != prefs.ScaleFill || p.Transfer.ClipboardSync || p.Transfer.FileDropEnabled || p.Display.RefreshHz != 144 || !p.Audio.Muted || p.Audio.Volume != 0 {
		t.Fatal(p)
	}
}

func TestSessionPrefsLegacyErrors(t *testing.T) {
	dir, id, other := t.TempDir(), strings.Repeat("a", 64), strings.Repeat("b", 64)
	for _, kind := range []string{"media", "transfer", "display"} {
		path, _ := peerConfigPath(dir, id, kind)
		putPrefsFixture(t, path, "{")
	}
	putPrefsFixture(t, filepath.Join(dir, "peer-media-"+other+".json"), `{"fpsCap":30}`)
	p := preferencesFor(dir, id)
	if v, err := p.read(); err == nil || v != (peerFeatures{}) || p.set(true, true) == nil {
		t.Fatal(v, err)
	}
	if _, err := updateMediaPrefs(dir, id, func(c peerMediaConfig) (peerMediaConfig, error) { return c, nil }); err == nil {
		t.Fatal("updated corrupt media")
	}
	if _, err := updateDisplayPrefs(dir, id, func(c peerDisplayConfig) (peerDisplayConfig, error) { return c, nil }); err == nil {
		t.Fatal("updated corrupt display")
	}
	if _, err := os.Stat(p.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("failed edit created store", err)
	}
	if err := savePeerMediaConfig(dir, id, defaultPeerMediaConfig()); err != nil {
		t.Fatal(err)
	}
	if v, err := p.read(); err != nil || v != (peerFeatures{}) {
		t.Fatal("opened damaged sharing", v, err)
	}
	if got, err := loadPeerMediaConfig(dir, other); err != nil || got.FPSCap != 30 {
		t.Fatal(got, err)
	}
}

func TestSessionPrefsCorruptAndCanceled(t *testing.T) {
	dir, id := t.TempDir(), strings.Repeat("ab", 32)
	for _, bad := range []string{"../" + id, "", strings.Repeat("x", 64), "short"} {
		p := preferencesFor(dir, bad)
		if v, _, _ := p.snapshot(); v != (peerFeatures{}) || p.set(true, true) == nil {
			t.Fatal("invalid ID authorized", bad)
		}
	}
	p := preferencesFor(dir, id)
	before := p.current.Load()
	allowed := func() bool {
		files, err := filepath.Glob(filepath.Join(dir, ".prefs-*"))
		if err != nil {
			t.Fatal(err)
		}
		return len(files) == 0
	}
	if err := p.setIf(true, false, allowed); !errors.Is(err, context.Canceled) || p.current.Load() != before {
		t.Fatal("published canceled edit", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
	if err := p.set(false, false); err != nil {
		t.Fatal(err)
	}
	changed := p.current.Load()
	if err := p.setIf(true, false, allowed); !errors.Is(err, context.Canceled) || p.current.Load() != changed {
		t.Fatal("canceled change published", err)
	}
	if v, err := p.read(); err != nil || v != (peerFeatures{Files: true}) {
		t.Fatal("on-disk change after cancel", v, err)
	}
	if changed.revision != 1 || changed.fileRevision != 0 {
		t.Fatal(changed)
	}
	select {
	case <-before.changed:
	default:
		t.Fatal("missing notification")
	}
	putPrefsFixture(t, p.path, "{")
	p.refresh()
	closed := p.current.Load()
	if closed.features != (peerFeatures{}) || closed.revision != 2 || closed.fileRevision != 1 {
		t.Fatal(closed)
	}
	select {
	case <-changed.changed:
	default:
		t.Fatal("missing revocation")
	}
	if v, err := p.read(); !errors.Is(err, prefs.ErrCorrupt) || v != (peerFeatures{}) || p.set(true, true) == nil {
		t.Fatal(v, err)
	}
	if raw, err := os.ReadFile(p.path); err != nil || string(raw) != "{" {
		t.Fatal("corrupt file overwritten", err)
	}
}

func TestSessionPrefsConcurrentWriters(t *testing.T) {
	dir, id := t.TempDir(), strings.Repeat("ab", 32)
	putPrefsFixture(t, filepath.Join(dir, "controller-ui.json"), `{"audioVolume":0,"audioOutputDeviceId":"default"}`)
	putPrefsFixture(t, filepath.Join(dir, "peer-display-"+id+".json"), `{"resolutionMode":"keep","dpiMode":"keep","refreshHz":60}`)
	p := preferencesFor(dir, id)
	var wg sync.WaitGroup
	const count = 8
	for range count {
		wg.Go(func() {
			_, err := updateMediaPrefs(dir, id, func(c peerMediaConfig) (peerMediaConfig, error) { c.BitrateMbps++; return c, nil })
			if err != nil {
				t.Error(err)
			}
		})
		wg.Go(func() {
			_, err := updateControllerUI(dir, func(c *controllerUIConfig) { c.AudioVolume++ })
			if err != nil {
				t.Error(err)
			}
		})
		wg.Go(func() {
			_, err := updateDisplayPrefs(dir, id, func(c peerDisplayConfig) (peerDisplayConfig, error) { c.RefreshHz++; return c, nil })
			if err != nil {
				t.Error(err)
			}
		})
	}
	for _, files := range []bool{true, false} {
		wg.Go(func() {
			if err := p.set(files, false); err != nil {
				t.Error(err)
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("deadlocked preference writers")
	}
	cfg := readSessionPrefs(t, dir)
	got := cfg.ForPeer(id)
	if got.Media.BitrateMbps != count || got.Display.RefreshHz != 60+count || cfg.Global.Audio.Volume != count ||
		cfg.Global.Audio.OutputDeviceID != "default" || got.Transfer.ClipboardSync || got.Transfer.FileDropEnabled {
		t.Fatal(cfg)
	}
	if state := p.current.Load(); state.revision != 2 || state.fileRevision != 1 || state.features != (peerFeatures{}) {
		t.Fatal(state)
	}
}

func TestSessionPrefsFirstUIWriteAndReset(t *testing.T) {
	dir, id, bad := t.TempDir(), strings.Repeat("a", 64), strings.Repeat("b", 64)
	putPrefsFixture(t, filepath.Join(dir, "peer-display-"+id+".json"), `{"resolutionMode":"keep","dpiMode":"keep","refreshHz":60}`)
	putPrefsFixture(t, filepath.Join(dir, "peer-media-"+bad+".json"), "{")
	putPrefsFixture(t, filepath.Join(dir, "peer-transfer-"+bad+".json"), `{"fileTransfer":null}`)
	path := filepath.Join(dir, "controller-ui.json")
	putPrefsFixture(t, path, "{")
	if _, err := updateControllerUI(dir, func(*controllerUIConfig) { t.Fatal("edited corrupt UI") }); err == nil {
		t.Fatal("accepted corrupt UI")
	}
	if _, err := os.Stat(filepath.Join(dir, "prefs.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("mutated preferences on UI error", err)
	}
	putPrefsFixture(t, path, `{"audioVolume":0,"audioOutputDeviceId":"global"}`)
	if _, err := updateControllerUI(dir, func(c *controllerUIConfig) { c.HudExpanded = true }); err != nil {
		t.Fatal(err)
	}
	cfg := readSessionPrefs(t, dir)
	if cfg.Global.Audio.Volume != 0 || cfg.Global.Audio.OutputDeviceID != "global" || cfg.ForPeer(id).Display.RefreshHz != 60 {
		t.Fatal(cfg)
	}
	if got, err := preferencesFor(dir, bad).read(); err != nil || got != (peerFeatures{}) {
		t.Fatal(got, err)
	}
	if err := removePeerDisplayConfig(dir, id); err != nil {
		t.Fatal(err)
	}
	if _, exists := readSessionPrefs(t, dir).Peers[id]; exists {
		t.Fatal("empty peer retained")
	}
	if got, err := loadPeerDisplayConfig(dir, id); err != nil || !reflect.DeepEqual(got, defaultPeerDisplayConfig()) {
		t.Fatal(got, err)
	}
}

func TestSessionPrefsFirstPeerUpdate(t *testing.T) {
	dir, good, bad := t.TempDir(), strings.Repeat("a", 64), strings.Repeat("b", 64)
	putPrefsFixture(t, filepath.Join(dir, "peer-media-"+bad+".json"), "{")
	putPrefsFixture(t, filepath.Join(dir, "peer-transfer-"+bad+".json"), `{"fileTransfer":false}`)
	putPrefsFixture(t, filepath.Join(dir, "peer-media-"+good+".json"), `{"fpsCap":90}`)
	if _, err := updateDisplayPrefs(dir, good, func(c peerDisplayConfig) (peerDisplayConfig, error) {
		c.RefreshHz = 120
		return c, nil
	}); err != nil {
		t.Fatal(err)
	}
	c := readSessionPrefs(t, dir)
	if c.ForPeer(good).Display.RefreshHz != 120 || c.ForPeer(good).Media.FPSCap != 90 || c.ForPeer(bad).Transfer.FileDropEnabled {
		t.Fatal(c)
	}
	if matches, err := filepath.Glob(filepath.Join(dir, "peer-display-*")); err != nil || len(matches) != 0 {
		t.Fatal("created legacy file", matches, err)
	}
}

func TestSessionPrefsVersionAndUIErrors(t *testing.T) {
	dir, id := t.TempDir(), strings.Repeat("ab", 32)
	path := filepath.Join(dir, "prefs.json")
	uiPath := filepath.Join(dir, "controller-ui.json")
	putPrefsFixture(t, uiPath, `{"themeMode":"dark"}`)
	putPrefsFixture(t, path, `{"version":2}`)
	if _, err := loadPeerMediaConfig(dir, id); !errors.Is(err, prefs.ErrVersion) {
		t.Fatal(err)
	}
	if err := saveControllerUIConfig(dir, defaultControllerUIConfig()); !errors.Is(err, prefs.ErrVersion) {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(uiPath); err != nil || string(raw) != `{"themeMode":"dark"}` {
		t.Fatal("UI changed", err)
	}
	putPrefsFixture(t, path, `{"version":1,"global":{"audio":{"volume":42}}}`)
	putPrefsFixture(t, uiPath, "{")
	if _, err := updateControllerUI(dir, func(c *controllerUIConfig) { c.AudioVolume++ }); err == nil {
		t.Fatal("corrupt shell was ignored")
	}
	if c := readSessionPrefs(t, dir); c.Global.Audio.Volume != 42 {
		t.Fatal("UI error changed audio", c)
	}
}

func TestMediaVideoPrefsSparseOverrides(t *testing.T) {
	dir, id := t.TempDir(), strings.Repeat("ab", 32)
	path, _ := prefsStorePath(dir)
	err := withLockedPrefs(path, nil, func(s *lockedPrefs) error {
		s.config.Global.Media.Codec = "hevc"
		s.config.Global.Media.Chroma444 = true
		return s.store.Save(s.config)
	})
	if err != nil {
		t.Fatal(err)
	}
	saved, err := updateMediaPrefs(dir, id, func(c peerMediaConfig) (peerMediaConfig, error) {
		c.FPSCap = 60
		return c, nil
	})
	if err != nil || saved.VideoCodec != "hevc" || !saved.Chroma444 {
		t.Fatal(saved, err)
	}
	if o := readSessionPrefs(t, dir).Peers[id].Media; o.Codec != nil || o.Chroma444 != nil {
		t.Fatal("pinned inherited video", o)
	}
	saved, err = updateMediaPrefs(dir, id, func(c peerMediaConfig) (peerMediaConfig, error) {
		c.VideoCodec = "auto"
		c.Chroma444 = false
		return c, nil
	})
	if err != nil || saved.VideoCodec != "auto" || saved.Chroma444 {
		t.Fatal(saved, err)
	}
	if o := readSessionPrefs(t, dir).Peers[id].Media; o.Codec == nil || *o.Codec != "auto" || o.Chroma444 == nil || *o.Chroma444 {
		t.Fatal("lost explicit defaults", o)
	}
	saved.VideoCodec = "av1"
	saved.Chroma444 = true
	if err := savePeerMediaConfig(dir, id, saved); err != nil {
		t.Fatal(err)
	}
	if got, err := loadPeerMediaConfig(dir, id); err != nil || got != saved {
		t.Fatal(got, err)
	}
	for _, codec := range []string{"h.264", "H264", "vp9", " h264"} {
		bad := saved
		bad.VideoCodec = codec
		if err := savePeerMediaConfig(dir, id, bad); err == nil {
			t.Fatal("accepted", codec)
		}
	}
	if got, err := loadPeerMediaConfig(dir, id); err != nil || got != saved {
		t.Fatal(got, err)
	}
}

func TestMediaPrefsExplicitDefaultsStayPinned(t *testing.T) {
	dir, peer := t.TempDir(), strings.Repeat("a", 64)
	model := trayModel{o: residentOptions{dir: dir}}
	cmd := defaultPeerMediaConfig()
	cmd.VideoCodec, cmd.chroma444Present = "auto", true
	if err := model.setMediaPrefs(peer, cmd, false); err != nil {
		t.Fatal(err)
	}
	o := readSessionPrefs(t, dir).Peers[peer]
	if !reflect.DeepEqual(o.Media.BitrateMbps, new(0)) || !reflect.DeepEqual(o.Media.FPSCap, new(0)) ||
		!reflect.DeepEqual(o.Media.Codec, new("auto")) || !reflect.DeepEqual(o.Media.Chroma444, new(false)) {
		t.Fatal("lost explicit choices equal to global defaults", o)
	}
}

func TestMediaPrefsHDRSparseOverrides(t *testing.T) {
	dir, id := t.TempDir(), strings.Repeat("ab", 32)
	putPrefsFixture(t, filepath.Join(dir, "prefs.json"), `{"version":1,"global":{"media":{"hdr":true}}}`)
	saved, err := updateMediaPrefs(dir, id, func(c peerMediaConfig) (peerMediaConfig, error) {
		c.FPSCap = 60
		return c, nil
	})
	if err != nil || !saved.HDR || readSessionPrefs(t, dir).Peers[id].Media.HDR != nil {
		t.Fatalf("unrelated edit pinned or lost inherited HDR: %+v %v", saved, err)
	}
	for _, on := range []bool{false, true} {
		saved, err = updateMediaPrefs(dir, id, func(c peerMediaConfig) (peerMediaConfig, error) {
			c.HDR = on
			return c, nil
		})
		if err != nil || saved.HDR != on || saved.FPSCap != 60 {
			t.Fatalf("HDR edit: %+v %v", saved, err)
		}
		got, o, err := loadPeerMediaAndMetadata(dir, id)
		if err != nil || got != saved || o.Media.HDR == nil || *o.Media.HDR != on {
			t.Fatalf("HDR override lost on reload: %+v %v", got, err)
		}
	}
}

func TestMediaPrefsHDRWire(t *testing.T) {
	id := strings.Repeat("ab", 32)
	model := trayModel{o: residentOptions{dir: t.TempDir()}}
	base := `{"v":1,"op":"set-media-prefs","deviceId":"` + id + `","bitrateMbps":0,"fpsCap":0,"encoderMode":"auto","audioBitrateKbps":128,"audioJitterMode":"balanced"`
	for _, tc := range []struct {
		extra string
		pin   *bool
	}{
		{"", nil},
		{`,"hdr":false`, new(false)}, // Explicitly pin even when equal to the global default.
		{`,"hdr":true`, new(true)},
		{`,"videoCodec":"hevc","chroma444":false`, new(true)},
		{`,"hdr":false`, new(false)},
		{"", new(false)},
	} {
		q, ok := parseDesktopRequest([]byte(base + tc.extra + "}"))
		if !ok {
			t.Fatalf("rejected edit %s", tc.extra)
		}
		if err := model.setMediaPrefs(q.DeviceID, q.MediaPrefs, q.OutputPresent); err != nil {
			t.Fatal(err)
		}
		got, o, err := loadPeerMediaAndMetadata(model.o.dir, id)
		if err != nil || got.HDR != (tc.pin != nil && *tc.pin) || !reflect.DeepEqual(o.Media.HDR, tc.pin) {
			t.Fatalf("wrong HDR edit %s: %+v %v", tc.extra, got, err)
		}
	}
	for _, bad := range []string{`"hdr":null`, `"hdr":1`, `"hdr":"on"`, `"HDR":true`, `"hdr":false,"hdr":true`} {
		if _, ok := parseDesktopRequest([]byte(base + "," + bad + "}")); ok {
			t.Fatalf("accepted invalid edit %s", bad)
		}
	}
}
