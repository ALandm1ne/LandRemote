package prefs

import (
	"os"
	"path/filepath"
	"testing"
)

func TestViewerShortcuts(t *testing.T) {
	for _, v := range []string{"", "F", "Space", "Enter", "Escape", "Tab", "Delete", "Ctrl", "Ctrl+Alt", "Ctrl+Alt+Delete", "Ctrl+Alt+Shift+Delete", "Ctrl+F13", "Ctrl+Ctrl+F", "Alt+Ctrl+F", "Ctrl+Alt+M"} {
		s := DefaultViewerShortcuts()
		s.Fullscreen = v
		if s.Validate() == nil {
			t.Errorf("accepted %q", v)
		}
	}
	path := filepath.Join(t.TempDir(), "prefs.json")
	store := NewStore(path)
	for _, raw := range []string{`{"mute":"disabled","sas":null}`, `{"fullscreen":9,"mute":"disabled","sas":""}`, `{"fullscreen":"Ctrl+Alt+Delete","mute":"disabled","sas":{}}`, `{"fullscreen":"Win+1","mute":"disabled","sas":"Win+1"}`} {
		if err := os.WriteFile(path, []byte(`{"version":1,"global":{"viewerShortcuts":`+raw+`}}`), 0600); err != nil {
			t.Fatal(err)
		}
		c, err := store.LoadExisting()
		if err != nil || c.Global.ViewerShortcuts != (ViewerShortcuts{"Ctrl+Alt+F", "disabled", "Ctrl+Alt+End"}) {
			t.Fatal(c, err)
		}
		c.Global.ViewerShortcuts = ViewerShortcuts{"Ctrl+Shift+F11", "disabled", "disabled"}
		if err := store.Save(c); err != nil {
			t.Fatal(err)
		}
		got, err := store.LoadExisting()
		if err != nil || got.ForPeer("peer").ViewerShortcuts != c.Global.ViewerShortcuts {
			t.Fatal(got, err)
		}
	}
}
