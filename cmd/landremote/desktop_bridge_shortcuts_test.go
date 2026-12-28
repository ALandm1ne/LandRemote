package main

import (
	"testing"

	"landremote/internal/prefs"
)

func TestDesktopViewerShortcuts(t *testing.T) {
	b := desktopBridge{dir: t.TempDir()}
	parse := func(key string) (desktopRequest, bool) {
		return parseDesktopRequest([]byte(`{"v":1,"op":"set-viewer-shortcuts","viewerShortcuts":{"fullscreen":"` + key + `","mute":"disabled","sas":"Win+Home"}}`))
	}
	for _, key := range []string{"Win+Home", "Ctrl+Alt+Delete", "Alt", ""} {
		if _, ok := parse(key); ok {
			t.Fatal(key)
		}
	}
	q, ok := parse("Ctrl+Shift+F11")
	if !ok {
		t.Fatal("shortcut request rejected")
	}
	if handled, err := b.handleUIPreference(q); !handled || err != nil {
		t.Fatal(handled, err)
	}
	if err := saveControllerUIConfig(b.dir, controllerUIConfig{ThemeMode: "dark"}); err != nil {
		t.Fatal(err)
	}
	var r desktopReply
	if err := b.readUI(&r); err != nil || r.ViewerShortcuts != (prefs.ViewerShortcuts{Fullscreen: "Ctrl+Shift+F11", Mute: "disabled", SAS: "Win+Home"}) {
		t.Fatal(r.ViewerShortcuts, err)
	}
}
