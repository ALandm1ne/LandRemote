package rendezvous

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestAppVersionLocalFailure(t *testing.T) {
	for _, raw := range []string{`null`, `""`, `false`, `123`, `{"unknown":0}`, `[]`, `"01.2.3"`, `"v1.0.0-04"`, `"1.2.3+` + strings.Repeat("x", 121) + `"`} {
		var hello VideoHello
		hello.AppVersion = "previous"
		if err := json.Unmarshal([]byte(`{"video":true,"app_version":`+raw+`}`), &hello); err != nil || !hello.Video || hello.AppVersion != "" {
			t.Fatal(raw, err)
		}
	}
	var ready VideoReady
	if json.Unmarshal([]byte(`{"app_version":"v0.2.0-beta+build"}`), &ready) != nil || ready.AppVersion != "0.2.0-beta+build" || !ready.AppVersion.BelowMinCompatible(MinCompatibleAppVersion) || AppVersion("").BelowMinCompatible(MinCompatibleAppVersion) {
		t.Fatal(ready)
	}
	if json.Unmarshal([]byte(`{"app_version":{]`), &ready) == nil {
		t.Fatal("invalid outer JSON")
	}
}

func TestSameBaselineSessionScope(t *testing.T) {
	r := VideoReady{AppVersion: "0.2.0", VideoReadyPayload: VideoReadyPayload{VideoV2: &VideoReadyV2{}}}
	other := r
	other.AppVersion = "0.2.1"
	other.VideoV2 = &VideoReadyV2{SelectionID: "new"}
	if !r.SameBaselineSessionScope(other) {
		t.Fatal("metadata or selection affected scope")
	}
	for _, change := range []func(*VideoReady){
		func(v *VideoReady) { v.Display = true }, func(v *VideoReady) { v.ControlMode = "desktop" }, func(v *VideoReady) { v.Audio = true }, func(v *VideoReady) { v.Clipboard = true }, func(v *VideoReady) { v.ClipboardVersion++ }, func(v *VideoReady) { v.FileTransfer = true }, func(v *VideoReady) { v.FileTransferVersion++ }, func(v *VideoReady) { v.ClipboardLazyFiles = true },
	} {
		v := other
		change(&v)
		if r.SameBaselineSessionScope(v) {
			t.Fatal("scope change accepted")
		}
	}
}
