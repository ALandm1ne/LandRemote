package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"landremote/internal/prefs"
)

func viewportRead(t *testing.T, s *viewportService) viewportSnapshot {
	t.Helper()
	v, err := s.readViewport()
	if err != nil || v.Revision == 0 {
		t.Fatal(v, err)
	}
	return v
}

func viewportWrite(t *testing.T, s *viewportService, scope viewportScope, rev uint64, patch viewportPatch) viewportSnapshot {
	t.Helper()
	v, err := s.updateViewport(scope, rev, patch, nil)
	if err != nil || v.Revision == 0 {
		t.Fatal(v, err)
	}
	return v
}

func TestViewportPrefsFirstWriteImportsAudio(t *testing.T) {
	dir, id, other := t.TempDir(), strings.Repeat("ab", 32), strings.Repeat("cd", 32)
	files := map[string]string{
		"controller-ui.json":               `{"experimentalFeatures":true,"audioVolume":0,"audioOutputDeviceId":"speakers","hudVisible":false}`,
		"peer-media-" + id + ".json":       `{"videoCodec":"hevc","chroma444":false,"fpsCap":60,"audioBitrateKbps":192,"audioOutputDeviceId":""}`,
		"peer-audio-" + id + ".json":       `{"audioVolume":17,"audioMuted":true}`,
		"peer-display-" + id + ".json":     `{"refreshHz":120,"restoreOnDisconnect":false}`,
		"peer-transfer-" + id + ".json":    `{"clipboardSync":false,"fileTransfer":true}`,
		"peer-media-" + other + ".json":    `{"bitrateMbps":49,"audioJitterMode":"smooth"}`,
		"peer-transfer-" + other + ".json": `{"fileTransfer":false,"fileTransfer":true}`,
	}
	for name, raw := range files {
		putPrefsFixture(t, filepath.Join(dir, name), raw)
	}
	s := newViewportService(dir, strings.ToUpper(id))
	before := viewportRead(t, s)
	if before.Effective != prefs.Defaults().Viewport {
		t.Fatal("wrong defaults", before)
	}
	permissions := preferencesFor(dir, id)
	sharing := permissions.current.Load()
	if _, err := os.Stat(s.key.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("read created a file", err)
	}
	after := viewportWrite(t, s, viewportScopePeer, before.Revision, viewportPatch{EdgePanEnabled: new(false)})
	c := readSessionPrefs(t, dir)
	a, b := c.ForPeer(id), c.ForPeer(other)
	if c.Version != 1 || !c.Global.ExperimentalFeatures || c.Global.Audio.Volume != 0 || c.Global.Audio.OutputDeviceID != "speakers" ||
		!a.Audio.Muted || a.Audio.Volume != 17 || a.Audio.OutputDeviceID != "" || a.Audio.OpusBitrateKbps != 192 ||
		a.Media.Codec != "hevc" || a.Media.FPSCap != 60 || !reflect.DeepEqual(c.Peers[id].Media.Chroma444, new(false)) ||
		a.Display.RefreshHz != 120 || a.Display.RestoreOnDisconnect || a.Transfer.ClipboardSync || !a.Transfer.FileDropEnabled ||
		b.Media.BitrateMbps != 49 || b.Audio.JitterMode != "smooth" || b.Audio.OutputDeviceID != "speakers" ||
		b.Transfer.ClipboardSync || b.Transfer.FileDropEnabled {
		t.Fatalf("incomplete migration %+v %+v %+v", c, a, b)
	}
	if permissions.current.Load() != sharing || !reflect.DeepEqual(after.Override.EdgePanEnabled, new(false)) {
		t.Fatal("viewport changed authorization or lost explicit false")
	}
	for name, want := range files {
		if raw, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(raw) != want {
			t.Fatal("legacy file changed", name, err)
		}
	}
}

func TestViewportConflictingRevision(t *testing.T) {
	dir, id, other := t.TempDir(), strings.Repeat("a", 64), strings.Repeat("b", 64)
	s, second := newViewportService(dir, id), newViewportService(dir, id)
	g, unrelated := newViewportService(dir, ""), newViewportService(dir, other)
	initial, foreign := viewportRead(t, s), viewportRead(t, second)
	patch := viewportPatch{DefaultWindowed: new(false)}
	for _, rev := range []uint64{0, foreign.Revision, ^uint64(0)} {
		fresh, err := s.updateViewport(viewportScopePeer, rev, patch, nil)
		if !errors.Is(err, errViewportConflict) || !reflect.DeepEqual(fresh, initial) {
			t.Fatal("accepted foreign baseline", fresh, err)
		}
	}
	if _, err := updateControllerUI(dir, func(ui *controllerUIConfig) { ui.AudioVolume = 42 }); err != nil {
		t.Fatal(err)
	}
	viewportWrite(t, unrelated, viewportScopePeer, viewportRead(t, unrelated).Revision, viewportPatch{ScaleMode: new(prefs.ScaleFill)})
	a := viewportWrite(t, s, viewportScopePeer, initial.Revision, patch)
	c := readSessionPrefs(t, dir)
	if c.Global.Audio.Volume != 42 || c.ForPeer(other).Viewport.ScaleMode != prefs.ScaleFill || a.Effective.DefaultWindowed {
		t.Fatal("lost unrelated edits", c)
	}
	changed, err := second.updateViewport(viewportScopePeer, foreign.Revision, viewportPatch{EdgePanEnabled: new(true)}, nil)
	if !errors.Is(err, errViewportConflict) || changed.Effective.DefaultWindowed || changed.Revision == 0 {
		t.Fatal("lost relevant peer conflict", changed, err)
	}
	viewportWrite(t, g, viewportScopeGlobal, viewportRead(t, g).Revision, viewportPatch{EdgePanEnabled: new(true)})
	changed, err = s.updateViewport(viewportScopePeer, a.Revision, patch, nil)
	if !errors.Is(err, errViewportConflict) || !changed.Effective.EdgePanEnabled {
		t.Fatal("lost global conflict", changed, err)
	}
	// The caller owns its copies, including pointed-to override values.
	*changed.Override.DefaultWindowed = true
	for range 10 {
		if r := viewportRead(t, s); r.Revision != changed.Revision || *r.Override.DefaultWindowed {
			t.Fatal("poll evicted or mutated the baseline", r)
		}
	}
	current := changed
	for i := range 8 {
		current = viewportWrite(t, s, viewportScopePeer, current.Revision, viewportPatch{DefaultWindowed: new(i%2 == 0)})
	}
	// State has returned to the same value, but the old baseline has expired.
	fresh, err := s.updateViewport(viewportScopePeer, changed.Revision, patch, nil)
	if !errors.Is(err, errViewportConflict) || !reflect.DeepEqual(fresh, current) {
		t.Fatal("accepted expired revision", fresh, err)
	}
	viewportWrite(t, s, viewportScopePeer, current.Revision, viewportPatch{ResetFields: []string{"defaultWindowed"}})
	if _, ok := readSessionPrefs(t, dir).Peers[id]; ok {
		t.Fatal("reset retained an empty override")
	}
}

func TestViewportFirstSaveAcrossDomainsAndDowngrade(t *testing.T) {
	id := strings.Repeat("a", 64)
	writers := map[string]func(string) error{
		"audio": func(dir string) error {
			_, err := updateControllerUI(dir, func(ui *controllerUIConfig) { ui.HudExpanded = true })
			return err
		},
		"media":    func(dir string) error { return savePeerMediaConfig(dir, id, defaultPeerMediaConfig()) },
		"display":  func(dir string) error { return savePeerDisplayConfig(dir, id, defaultPeerDisplayConfig()) },
		"transfer": func(dir string) error { return preferencesFor(dir, id).set(false, false) },
		"viewport": func(dir string) error {
			s := newViewportService(dir, id)
			_, err := s.updateViewport(viewportScopePeer, viewportRead(t, s).Revision, viewportPatch{EdgePanEnabled: new(false)}, nil)
			return err
		},
	}
	ini := json.RawMessage(`{"scaleMode":"actual_1to1","edgePanEnabled":true,"savedWindowRect":{"x":-1400,"y":26,"width":1100,"height":700}}`)
	for name, save := range writers {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			putPrefsFixture(t, filepath.Join(dir, "controller-ui.json"), `{"audioVolume":12,"audioOutputDeviceId":"legacy"}`)
			if err := stageLegacyViewport(dir, ini); err != nil {
				t.Fatal(err)
			}
			s := newViewportService(dir, "")
			start := viewportRead(t, s)
			if start.Global.ScaleMode != prefs.ScaleActual1To1 || !start.Global.EdgePanEnabled || start.Global.SavedWindowRect.X != -1400 {
				t.Fatal("missing INI preview", start)
			}
			bad := filepath.Join(dir, "peer-media-"+strings.Repeat("c", 64)+".json")
			putPrefsFixture(t, bad, "{")
			if err := save(dir); err == nil {
				t.Fatal("first save ignored unsafe media")
			}
			if _, err := os.Stat(s.key.path); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("failed import was published", err)
			}
			putPrefsFixture(t, bad, `{"bitrateMbps":54}`)
			if err := save(dir); err != nil {
				t.Fatal(err)
			}
			c := readSessionPrefs(t, dir)
			if c.Global.Audio.Volume != 12 || c.Global.Audio.OutputDeviceID != "legacy" || !reflect.DeepEqual(c.Global.Viewport, start.Global) {
				t.Fatal("first publish dropped legacy settings", c)
			}
			// A reset followed by running an old Qt build cannot revive stale INI.
			reset := viewportWrite(t, s, viewportScopeGlobal, start.Revision, viewportPatch{ResetFields: []string{"scaleMode", "edgePanEnabled", "savedWindowRect"}})
			if err := stageLegacyViewport(dir, ini); err != nil {
				t.Fatal(err)
			}
			reopened := newViewportService(dir, "")
			if got := viewportRead(t, reopened); got.Global != prefs.Defaults().Viewport {
				t.Fatal("reset was lost", got)
			}
			manual, err := decodeViewportPatch(ini)
			if err != nil {
				t.Fatal(err)
			}
			viewportWrite(t, reopened, viewportScopeGlobal, viewportRead(t, reopened).Revision, viewportPatch{ScaleMode: new(prefs.ScaleFill)})
			if _, err := s.updateViewport(viewportScopeGlobal, reset.Revision, manual, nil); !errors.Is(err, errViewportConflict) {
				t.Fatal("manual import bypassed conflict", err)
			}
		})
	}
}

func TestViewportCanceledAndReadOnly(t *testing.T) {
	dir, id := t.TempDir(), strings.Repeat("a", 64)
	s := newViewportService(dir, id)
	before := viewportRead(t, s)
	patch := viewportPatch{ScaleMode: new(prefs.ScaleFill)}
	allowed := func() bool {
		files, err := filepath.Glob(filepath.Join(dir, ".prefs-*"))
		if err != nil {
			t.Fatal(err)
		}
		return len(files) == 0
	}
	if _, err := s.updateViewport(viewportScopePeer, before.Revision, patch, allowed); !errors.Is(err, context.Canceled) {
		t.Fatal("missed pre-publication cancellation", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
	for _, raw := range []string{`{"version":2}`, `{"version":1,"global":{"viewport":{"unknown":1}}}`,
		`{"version":1,"peers":{"p":{"transfer":{"clipboardSync":true,"clipboardSync":false}}}}`,
		`{"version":1,"global":{"audio":null}}`, `{"version":1,"global":{"viewport":{"savedWindowRect":{"width":1,"height":2}}}}`,
		`{"version":1,"global":{"viewport":{"edgePanEnabled":true,"edgePanEnabled":false}}}`} {
		putPrefsFixture(t, s.key.path, raw)
		if _, err := s.updateViewport(viewportScopePeer, before.Revision, patch, nil); !errors.Is(err, prefs.ErrCorrupt) && !errors.Is(err, prefs.ErrVersion) {
			t.Fatal("unsafe preferences accepted", raw, err)
		}
		if b, err := os.ReadFile(s.key.path); err != nil || string(b) != raw {
			t.Fatal("input changed", string(b), err)
		}
	}
}

func TestViewportPatchWireValidation(t *testing.T) {
	for _, raw := range []string{`{}`, `{"scaleMode":"auto"}`, `{"edgePanEnabled":0}`, `{"edgePanEnabled":null}`,
		`{"defaultWindowed":false,"defaultWindowed":true}`, `{"savedWindowRect":{"x":0,"x":1,"y":0,"width":5,"height":5}}`,
		`{"savedWindowRect":{"width":5,"height":5}}`, `{"savedWindowRect":{"x":0,"y":0,"width":1,"height":-5}}`,
		`{"defaultWindowed":false,"resetFields":["defaultWindowed"]}`, `{"resetFields":["deviceId"]}`, `{"stateDir":"other"}`,
		`{"resetFields":["scaleMode","scaleMode"]}`, `{"resetFields":[]}`, `{"ScaleMode":"fill"}`} {
		if _, err := decodeViewportPatch([]byte(raw)); !errors.Is(err, errViewportInvalid) {
			t.Fatal("accepted", raw, err)
		}
	}
	if err := stageLegacyViewport(t.TempDir(), []byte(`{"defaultWindowed":false}`)); !errors.Is(err, errViewportInvalid) {
		t.Fatal("unapproved INI keys", err)
	}
	if _, err := newViewportService(t.TempDir(), "../peer").readViewport(); err == nil {
		t.Fatal("invalid peer")
	}
}

func TestViewportStateDirectoryIsolationAndConcurrentEdits(t *testing.T) {
	dir, other, peer := t.TempDir(), t.TempDir(), strings.Repeat("b", 64)
	if err := stageLegacyViewport(dir, []byte(`{"scaleMode":"fill"}`)); err != nil {
		t.Fatal(err)
	}
	a, b := newViewportService(dir, peer), newViewportService(dir, peer)
	c := newViewportService(other, peer)
	first, second, independent := viewportRead(t, a), viewportRead(t, b), viewportRead(t, c)
	if first.Global.ScaleMode != prefs.ScaleFill || independent.Global.ScaleMode != prefs.ScaleFit {
		t.Fatal("staged legacy data crossed state directories")
	}
	patch := viewportPatch{EdgePanEnabled: new(true)}
	if _, err := c.updateViewport(viewportScopePeer, first.Revision, patch, nil); !errors.Is(err, errViewportConflict) {
		t.Fatal("accepted a revision from another state directory", err)
	}
	type outcome struct {
		snapshot viewportSnapshot
		err      error
	}
	outcomes := make(chan outcome, 2)
	start := make(chan struct{})
	for s, rev := range map[*viewportService]uint64{a: first.Revision, b: second.Revision} {
		go func() {
			<-start
			result, err := s.updateViewport(viewportScopePeer, rev, patch, nil)
			outcomes <- outcome{result, err}
		}()
	}
	close(start)
	var saved, conflicts int
	for range 2 {
		r := <-outcomes
		if !r.snapshot.Effective.EdgePanEnabled || r.snapshot.Revision == 0 {
			t.Fatal(r)
		}
		switch {
		case r.err == nil:
			saved++
		case errors.Is(r.err, errViewportConflict):
			conflicts++
		default:
			t.Fatal(r.err)
		}
	}
	if saved != 1 || conflicts != 1 || !reflect.DeepEqual(viewportRead(t, c), independent) {
		t.Fatal("concurrent saves or state directory isolation failed", saved, conflicts)
	}
}

func TestViewportUnsafeLegacyValues(t *testing.T) {
	peer := strings.Repeat("d", 64)
	for _, bad := range []struct{ name, raw string }{
		{"controller-ui.json", `{"audioVolume":101}`},
		{"controller-ui.json", `{"audioOutputDeviceId":"a\u0000b"}`},
		{"controller-ui.json", `{"audioVolume":0,"audioVolume":10}`},
		{"peer-media-" + peer + ".json", `{"videoCodec":"future"}`},
		{"peer-media-" + peer + ".json", `{"fpsCap":14}`},
		{"peer-audio-" + peer + ".json", `{"audioJitterMode":"future"}`},
		{"peer-display-" + peer + ".json", `{"dpiMode":"custom"}`},
	} {
		dir := t.TempDir()
		path := filepath.Join(dir, bad.name)
		putPrefsFixture(t, path, bad.raw)
		s := newViewportService(dir, "")
		if _, err := s.updateViewport(viewportScopeGlobal, viewportRead(t, s).Revision, viewportPatch{ScaleMode: new(prefs.ScaleFill)}, nil); err == nil {
			t.Fatal("accepted", bad)
		}
		if _, err := os.Stat(s.key.path); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("unsafe legacy data published", err)
		}
		if raw, err := os.ReadFile(path); err != nil || string(raw) != bad.raw {
			t.Fatal("legacy input modified", bad, err)
		}
	}
}
