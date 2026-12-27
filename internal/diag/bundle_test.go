package diag

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRedactText(t *testing.T) {
	for _, tc := range []struct{ in, secret, marker string }{
		{`C:\Users\Example Name\Desktop`, "Example", `C:\Users\<user>\Desktop`},
		{`d:\\USERS\\alice\\prefs`, "alice", "<user>"},
		{"10.23.4.5:1 192.168.0.3 203.0.113.1", "203.0", "<redacted-ip>"},
		{"[2001:db8::a:1]:443 fe80::123%15 ::ffff:192.0.2.1", "db8", "<redacted-ipv6>"},
		{"Authorization: Basic SECRET info", "SECRET", "<redacted>"},
		{"Bearer SECRET", "SECRET", "<redacted>"},
		{"Bea\x00rer \"SECRET\"", "SECRET", "<redacted>"},
		{"ip:2001:db8::1", "db8", "<redacted-ipv6>"},
		{"https://alias:SECRET@host/upload", "SECRET", "<redacted>"},
		{"?token=SECRET&next=x", "SECRET", "<redacted>"},
		{`{"api_key":"SECRET==","peerId":"PEER","device_id":"PEER"}`, "PEER", "<redacted-peer>"},
		{"secret = SECRET==", "SECRET", "<redacted>"},
		{"ghp_SECRET github_pat_SECRET sk-SECRET", "SECRET", "<redacted>"},
		{"clipboard text: SECRET data", "SECRET", "redacted"},
		{"-----BEGIN PRIVATE KEY-----\nSECRET\n-----END PRIVATE KEY-----", "SECRET", "redacted"},
	} {
		got := RedactText(tc.in)
		if strings.Contains(got, tc.secret) || !strings.Contains(got, tc.marker) || strings.Contains(got, "SECRET") {
			t.Errorf("%q -> %q", tc.in, got)
		}
	}
}

func TestRedactTail(t *testing.T) {
	input := strings.Repeat("discard", 100) + "\nrecent token=SECRET\nlast line"
	for _, r := range []io.Reader{bytes.NewBufferString(input), strings.NewReader(input)} {
		data, cut, err := RedactTail(r, 80)
		if err != nil || !cut || len(data) > 80 || !bytes.HasPrefix(data, []byte("[truncated")) || !bytes.HasSuffix(data, []byte("last line")) || bytes.Contains(data, []byte("discard")) || bytes.Contains(data, []byte("SECRET")) {
			t.Fatalf("%q %v %v", data, cut, err)
		}
	}
}

func TestBundle(t *testing.T) {
	dir := t.TempDir()
	file := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	var extras []string
	for _, name := range []string{"identity.key", "identity.log", "secret.pem", "signal-config.json", "signal-secrets.log", "diag-config.json", "update-config.json", "clipboard.log", "token.log"} {
		extras = append(extras, file(name, "EXCLUDED"))
	}
	linked := filepath.Join(dir, "linked.log")
	if err := os.Link(extras[0], linked); err == nil {
		extras = append(extras, linked)
	}
	extras = append(extras, file("viewer.log", "last line peerId=SECRET"))
	file("prefs.json", `{"version":1,"global":{"media":{"fpsCap":60,"unknown":"EXCLUDED"},"audio":{"outputDeviceId":"EXCLUDED"},"transfer":{"conflictPolicy":"EXCLUDED"}},"peers":{"EXCLUDED":{}}}`)
	file("super-screen-journal.json", `{"deviceID":"SECRET","path":"C:\\Users\\alice\\test","ip":"2001:db8::2","nested":{"token":"SECRET"}}`)
	file("host-service.log", strings.Repeat("old line\n", maxLog/9+5)+"new 192.168.2.1 token=SECRET\n")
	stamp := time.Date(2026, 12, 23, 11, 12, 13, 0, time.UTC)
	opts := Options{StateDir: dir, DefaultDir: dir, AppVersion: "1.2.3", AppCommit: "abc", ServiceRunning: true, ExtraLogs: extras,
		Now: func() time.Time { return stamp }, SummaryExtra: map[string]any{"peer_id": "SECRET", "clipboardText": "SECRET", "reason": "Bearer SECRET"}}
	res, err := ExportBundle(opts, "")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(res.Path) != "landremote-diag-20261223-111213.zip" || len(res.Artifacts) != 5 || !res.Artifacts[0].Truncated {
		t.Fatal(res)
	}
	raw, err := os.ReadFile(res.Path)
	if err != nil || res.SHA256 != fmt.Sprintf("%x", sha256.Sum256(raw)) || int64(len(raw)) != res.SizeBytes || len(raw) > maxBundle {
		t.Fatal(res, err)
	}
	z, err := zip.OpenReader(res.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	expected := map[string]string{"summary.json": `"serviceRunning":true`, "host-service.log": "new <redacted-ip>", "viewer.log": "last line", "prefs.json": `"fpsCap":60`, "super-screen-journal.json": "<redacted-ipv6>"}
	for _, entry := range z.File {
		reader, e := entry.Open()
		if e != nil {
			t.Fatal(e)
		}
		data, e := io.ReadAll(reader)
		reader.Close()
		if e != nil || len(data) > maxLog || expected[entry.Name] == "" || !bytes.Contains(data, []byte(expected[entry.Name])) {
			t.Errorf("invalid entry %s (%d) %v", entry.Name, len(data), e)
		}
		if strings.HasSuffix(entry.Name, ".json") && !json.Valid(data) {
			t.Errorf("invalid JSON %s", entry.Name)
		}
		for _, s := range []string{"SECRET", "EXCLUDED", "alice", "192.168", "db8"} {
			if bytes.Contains(data, []byte(s)) {
				t.Errorf("leaked %s in %s", s, entry.Name)
			}
		}
		delete(expected, entry.Name)
	}
	if len(expected) != 0 {
		t.Fatal(expected)
	}
}

func TestBundleFailureIsAtomic(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "keep.zip")
	if err := os.WriteFile(dest, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ExportBundle(Options{SummaryExtra: map[string]any{"bad": make(chan int)}}, dest); err == nil {
		t.Fatal("expected summary failure")
	}
	data, _ := os.ReadFile(dest)
	files, _ := os.ReadDir(dir)
	if string(data) != "original" || len(files) != 1 {
		t.Fatal("partial output")
	}
	w := limitedWriter{io.Discard, maxBundle}
	if _, err := w.Write(make([]byte, maxBundle+1)); err == nil {
		t.Fatal("missing ZIP size limit")
	}
}

func TestBundleAudioOutputPrivacy(t *testing.T) {
	const (
		globalID = "{0.0.0.00000000}.{c7802082-8425-4ff5-a71c-b9d1fc4f7216}"
		peerID   = "{0.0.0.00000000}.{eed832dc-1a05-49f7-9ed3-92d298919093}"
		name     = "嘉宁的 Bluetooth Headphones"
	)
	dir := t.TempDir()
	raw := fmt.Sprintf(`{"version":1,"global":{"audio":{"volume":23,"outputDeviceId":%q,"outputDeviceName":%q}},
		"peers":{"peer":{"audio":{"outputDeviceId":%q,"activeName":%q}}}}`, globalID, name, peerID, name)
	if err := os.WriteFile(filepath.Join(dir, "prefs.json"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "viewer.log")
	line := fmt.Sprintf("audio stage=4 audioOutputDeviceId=%q device=%q\n", peerID, name)
	if err := os.WriteFile(logPath, []byte(line), 0600); err != nil {
		t.Fatal(err)
	}
	res, err := ExportBundle(Options{
		StateDir: dir, DefaultDir: dir, ExtraLogs: []string{logPath},
		SummaryExtra: map[string]any{"audio": map[string]any{
			"deviceSlot": 2, "audioOutputDeviceId": globalID, "device": map[string]string{"id": peerID, "name": name},
		}},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	z, err := zip.OpenReader(res.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	want := map[string]string{"prefs.json": `"volume":23`, "summary.json": `"deviceSlot":2`, "viewer.log": "stage=4"}
	for _, entry := range z.File {
		r, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(r)
		r.Close()
		if err != nil || want[entry.Name] == "" || !bytes.Contains(b, []byte(want[entry.Name])) {
			t.Errorf("missing safe audio fields in %s: %v", entry.Name, err)
		}
		for _, private := range []string{"c7802082", "eed832dc", "嘉宁", "Headphones"} {
			if bytes.Contains(b, []byte(private)) {
				t.Errorf("audio endpoint leaked in %s", entry.Name)
			}
		}
		delete(want, entry.Name)
	}
	if len(want) != 0 {
		t.Fatalf("missing artifacts: %v", want)
	}
}
