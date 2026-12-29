package clientcore

import (
	"encoding/json"
	"errors"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"landremote/internal/media"
	"landremote/internal/rendezvous"
)

func TestNoWindowsOrCgoDependencies(t *testing.T) {
	// Parse all sources under these roots, including tests and ignored
	// build tags. Follow module imports into production files only. Shared
	// packages can have Windows implementations alongside portable ones,
	// but the mobile roots themselves cannot contain platform adapters.
	type directory struct {
		path string
		root bool
	}
	var pending []directory
	for _, path := range []string{
		"internal/media", "internal/viewerwire", "internal/hid", "internal/inputwire",
		"internal/clientcore", "mobile/controller",
	} {
		pending = append(pending, directory{path, true})
	}
	seen := make(map[directory]bool)
	fset := token.NewFileSet()
	for len(pending) > 0 {
		dir := pending[0]
		pending = pending[1:]
		if seen[dir] {
			continue
		}
		seen[dir] = true
		path := filepath.Join("..", "..", dir.path)
		entries, err := os.ReadDir(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			name := entry.Name()
			if entry.IsDir() {
				if dir.root {
					pending = append(pending, directory{filepath.Join(dir.path, name), true})
				}
				continue
			}
			if !strings.HasSuffix(name, ".go") || !dir.root && strings.HasSuffix(name, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(fset, filepath.Join(path, name), nil, parser.ImportsOnly)
			if err != nil {
				t.Fatal(err)
			}
			for _, imp := range f.Imports {
				pkg, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					t.Fatal(err)
				}
				if forbiddenPortableImport(pkg) {
					// The shared transfer engine has a Windows filesystem
					// adapter. Go excludes *_windows.go on mobile. Continue
					// checking cgo and project imports even in that adapter.
					if !dir.root && dir.path == "internal/transfer" && strings.HasSuffix(name, "_windows.go") &&
						(pkg == "golang.org/x/sys/windows" || pkg == "syscall") {
						continue
					}
					t.Errorf("%s imports %q", fset.Position(imp.Pos()), pkg)
					continue
				}
				if local, ok := strings.CutPrefix(pkg, "landremote/"); ok {
					if !filepath.IsLocal(local) {
						t.Fatalf("invalid module import %q", pkg)
					}
					pending = append(pending, directory{path: local})
				}
			}
		}
	}
}

func forbiddenPortableImport(pkg string) bool {
	if strings.HasPrefix(pkg, "landremote/internal/win") {
		return true
	}
	for _, bad := range []string{"landremote/cmd", "golang.org/x/sys/windows", "github.com/Microsoft/go-winio", "runtime/cgo", "C", "syscall"} {
		if pkg == bad || strings.HasPrefix(pkg, bad+"/") {
			return true
		}
	}
	return false
}

func TestReadOnlyPermissions(t *testing.T) {
	h := ReadOnlyHello()
	wire, err := json.Marshal(h)
	if err != nil || string(wire) != `{"read_only":true,"video":true}` {
		t.Fatalf("hello %s, %v", wire, err)
	}
	if !readOnlyReady(rendezvous.VideoReady{}) {
		t.Fatal("legacy read-only ready rejected")
	}
	for _, change := range []func(*rendezvous.VideoReady){
		func(r *rendezvous.VideoReady) { r.Audio = true },
		func(r *rendezvous.VideoReady) { r.Display = true },
		func(r *rendezvous.VideoReady) { r.Clipboard = true },
		func(r *rendezvous.VideoReady) { r.ClipboardVersion = 1 },
		func(r *rendezvous.VideoReady) { r.ClipboardLazyFiles = true },
		func(r *rendezvous.VideoReady) { r.FileTransfer = true },
		func(r *rendezvous.VideoReady) { r.FileTransferVersion = 1 },
		func(r *rendezvous.VideoReady) { r.ControlMode = "desktop" },
		func(r *rendezvous.VideoReady) { r.ControlMode = "sim" },
		func(r *rendezvous.VideoReady) { r.MobileForegroundV1 = true },
		func(r *rendezvous.VideoReady) { r.TextInputV1 = true },
		func(r *rendezvous.VideoReady) { r.TextTargetV1 = true },
	} {
		var r rendezvous.VideoReady
		change(&r)
		if readOnlyReady(r) {
			t.Errorf("accepted expanded permission %+v", r)
		}
	}
}

func TestVideoOnlySDP(t *testing.T) {
	const video = "v=0\r\nm=video 9 UDP/TLS/RTP/SAVPF 96\r\na=rtpmap:96 H264/90000\r\n"
	if err := ValidateVideoOnlySDP(video); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{"", video + video, video + "m=audio 0 UDP/TLS/RTP/SAVPF 111",
		video + "m=application 9 UDP/DTLS/SCTP webrtc-datachannel", video + "a=sctp-port:5000", video + "a=dcmap:0",
		video + "  M=AUDIO 9 RTP/AVP 0", "m=video 9"} {
		if !errors.Is(ValidateVideoOnlySDP(invalid), ErrReadOnly) {
			t.Errorf("accepted %q", invalid)
		}
	}
	for _, port := range []string{"0", "00", "0/2", "-1", "65536", "bad"} {
		if !errors.Is(ValidateVideoOnlySDP(strings.Replace(video, " 9 ", " "+port+" ", 1)), ErrReadOnly) {
			t.Errorf("accepted malformed video port %s", port)
		}
	}
}

func TestB5ScopeDowngrade(t *testing.T) {
	h := rendezvous.VideoHello{DesktopScope: "ordinary_only", MobileForegroundV1: true, TextInputV1: true, TextTargetV1: true}
	h.Video = true
	r := rendezvous.VideoReady{DesktopScope: "ordinary_only", MobileForegroundV1: true, TextInputV1: true, TextTargetV1: true}
	r.ControlMode = "desktop"
	sdp := func() rendezvous.SDPPayload {
		return rendezvous.SDPPayload{ControlMode: "desktop", Caps: map[string]bool{
			"desktop_scope_ordinary_only": true, "mobile_foreground_v1": true, "text_input_v1": true, "text_target_v1": true,
		}}
	}
	render := media.PresentAttestationCaps{ReliableRenderReceipt: true, SupportsReorderID: true}
	for mask := range 16 {
		hello, ready, offer, answer := h, r, sdp(), sdp()
		if mask&1 == 0 {
			hello.DesktopScope = ""
		}
		if mask&2 == 0 {
			ready.DesktopScope = "policy_default"
		}
		if mask&4 == 0 {
			delete(offer.Caps, "desktop_scope_ordinary_only")
		}
		if mask&8 == 0 {
			answer.Caps["desktop_scope_ordinary_only"] = false
		}
		want := mask == 15
		got := EligibleMobile(hello, ready, offer, answer, render)
		if OrdinaryDesktop(hello, ready, offer, answer) != want || got.Input != want || got.Text != want {
			t.Errorf("scope mask %04b granted %+v", mask, got)
		}
	}
	for _, caps := range []media.PresentAttestationCaps{{}, {ReliableRenderReceipt: true}, {SupportsReorderID: true}} {
		if got := EligibleMobile(h, r, sdp(), sdp(), caps); got != (MobilePermissions{}) {
			t.Errorf("incomplete attestation granted %+v", got)
		}
	}
	for _, cap := range []string{"mobile_foreground_v1", "text_input_v1", "text_target_v1"} {
		offer := sdp()
		delete(offer.Caps, cap)
		if got := EligibleMobile(h, r, offer, sdp(), render); got.Input != (cap != "mobile_foreground_v1") || got.Text {
			t.Errorf("missing %s granted %+v", cap, got)
		}
	}
	h.ReadOnly = true
	if got := EligibleMobile(h, r, sdp(), sdp(), render); got != (MobilePermissions{}) {
		t.Errorf("read-only request granted %+v", got)
	}
}
