package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

func TestViewerIdentityRoles(t *testing.T) {
	qt := qtProcessInfo{11, 1, 10, "user", "logon", `C:\App\landremote-qt.exe`}
	goBridge := qtProcessInfo{12, 1, 20, "user", "logon", `C:\App\landremote.exe`}
	if !qtParentMatches(qt, goBridge, qt.pid) {
		t.Fatal("rejected adjacent roles")
	}
	for _, change := range []func(*qtProcessInfo){
		func(p *qtProcessInfo) { p.pid++ },
		func(p *qtProcessInfo) { p.created = 21 },
		func(p *qtProcessInfo) { p.user = "other" },
		func(p *qtProcessInfo) { p.logon = "other" },
		func(p *qtProcessInfo) { p.session++ },
		func(p *qtProcessInfo) { p.image = goBridge.image },
		func(p *qtProcessInfo) { p.image = `C:\Other\landremote-qt.exe` },
	} {
		bad := qt
		change(&bad)
		if qtParentMatches(bad, goBridge, qt.pid) {
			t.Fatalf("accepted mismatched parent %+v", bad)
		}
	}
	goBridge.image = qt.image
	if qtParentMatches(qt, goBridge, qt.pid) {
		t.Fatal("accepted wrong server role")
	}
}

func localViewerTestIdentity(t *testing.T) *qtViewerIdentity {
	t.Helper()
	info, err := qtProcess(windows.CurrentProcess())
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, info.pid)
	if err != nil {
		t.Fatal(err)
	}
	id := &qtViewerIdentity{handle: h, parent: info}
	t.Cleanup(id.close)
	return id
}

// The pipe reader must not even attempt to fetch a header until it has
// checked the real endpoint and the pinned process incarnation.
type noHelloConn struct {
	net.Conn
	fd uintptr
	t  *testing.T
}

func (c noHelloConn) Fd() uintptr { return c.fd }
func (c noHelloConn) Read([]byte) (int, error) {
	c.t.Fatal("read Hello before verifying the named pipe client")
	return 0, io.EOF
}

func TestViewerIdentityBeforeHello(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	p, err := openQtViewerPipe(strings.Repeat("c", 64), "fixture", false)
	if err != nil {
		t.Fatal(err)
	}
	defer p.ln.Close()
	p.session.ServerPID = uint32(os.Getpid())
	dial := make(chan net.Conn, 1)
	go func() {
		c, _ := winio.DialPipeContext(ctx, p.session.PipeName)
		dial <- c
	}()
	stop := context.AfterFunc(ctx, func() { p.ln.Close() })
	defer stop()
	server, err := p.ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	client := <-dial
	if client == nil {
		t.Fatal("dial failed")
	}
	defer client.Close()
	probe := noHelloConn{server, server.(interface{ Fd() uintptr }).Fd(), t}
	if _, ok := p.authenticate(probe); ok {
		t.Fatal("enhanced descriptor fell back to token-only authentication")
	}
	id := localViewerTestIdentity(t)
	p.parent = id
	if !id.verifyClient(server) {
		t.Fatal("real named pipe client rejected")
	}
	id.parent.created++
	if _, ok := p.authenticate(probe); ok {
		t.Fatal("reused PID accepted")
	}
	id.parent.created--
	id.parent.pid++
	if _, ok := p.authenticate(probe); ok {
		t.Fatal("different client accepted")
	}
	id.close()
	if id.live() || id.verifyClient(server) {
		t.Fatal("closed identity still authorized")
	}
}

// Run a genuine two-process launch with the release role names. The helper
// lives only under the test directory and never starts a resident or a GUI.
func TestViewerIdentityLaunch(t *testing.T) {
	const key = "LR_TEST_QT_LAUNCH"
	switch os.Getenv(key) {
	case "bridge":
		id, err := pinQtParent()
		if err != nil {
			t.Fatal(err)
		}
		defer id.close()
		if !id.live() || int(id.parent.pid) != os.Getppid() {
			t.Fatal("wrong process pinned")
		}
		return
	case "parent":
		exe, _ := os.Executable()
		c := exec.CommandContext(t.Context(), filepath.Join(filepath.Dir(exe), "landremote.exe"), "-test.run=^TestViewerIdentityLaunch$")
		c.Env = append(os.Environ(), key+"=bridge")
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v", out, err)
		}
		return
	}
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	image, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(dir, "landremote-qt.exe")
	for _, file := range []string{parent, filepath.Join(dir, "landremote.exe")} {
		if err := os.WriteFile(file, image, 0700); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, parent, "-test.run=^TestViewerIdentityLaunch$")
	c.Env = append(os.Environ(), key+"=parent")
	out, err := c.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	c.Stderr = c.Stdout
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(c.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	id := &qtViewerIdentity{handle: h}
	defer id.close()
	result, _ := io.ReadAll(out)
	if err := c.Wait(); err != nil {
		t.Fatalf("%s: %v", result, err)
	}
	if id.live() {
		t.Fatal("process exit failed to invalidate its pinned handle")
	}
}

func TestViewerPipeViewportSession(t *testing.T) {
	dir, peer := t.TempDir(), strings.Repeat("d", 64)
	p, err := openQtViewerPipe(peer, "fixture", false)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	p.parent = localViewerTestIdentity(t)
	p.viewport, p.viewerCtx = newViewportService(dir, peer), ctx
	initial, err := p.viewport.readViewport()
	if err != nil {
		t.Fatal(err)
	}
	p.session.ServerPID, p.session.ViewportState = uint32(os.Getpid()), qtViewportStateFor(initial, nil)
	wire, err := json.Marshal(p.snapshot())
	var desc struct {
		Capabilities  map[string]bool
		ServerPID     uint32
		ViewportState *qtViewportStateMsg
	}
	if err != nil || json.Unmarshal(wire, &desc) != nil || desc.ServerPID != uint32(os.Getpid()) ||
		len(desc.Capabilities) != 4 || !desc.Capabilities["viewportControls"] || desc.ViewportState == nil ||
		desc.ViewportState.Revision != initial.Revision {
		t.Fatalf("descriptor %s", wire)
	}
	for _, k := range []string{"frameGeometryV1", "renderResizeV1", "mappedFileDropV1"} {
		if enabled, ok := desc.Capabilities[k]; !ok || enabled {
			t.Fatalf("unsafe offer %s", k)
		}
	}
	go p.serve(cancel)
	defer p.finish("test")
	c, err := winio.DialPipeContext(ctx, p.session.PipeName)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	deadline, _ := ctx.Deadline()
	c.SetDeadline(deadline)
	hello := fmt.Sprintf(`{"version":2,"token":"%s","capabilities":{"viewportControls":true},"decodeCaps":{"codecs":{"h264":{"nv12":true}}}}`, p.session.Token)
	if err = writeQtFrame(c, qtFrame{kind: qtHello, data: []byte(hello)}); err != nil {
		t.Fatal(err)
	}
	read := func(kind qtFrameType) qtFrame {
		t.Helper()
		f, err := readQtFrame(c, func(k qtFrameType) bool { return k == kind })
		if err != nil {
			t.Fatalf("read kind %d: %v", kind, err)
		}
		return f
	}
	state := func() qtViewportStateMsg {
		t.Helper()
		var msg qtViewportStateMsg
		if err := decodeQtJSON(read(qtViewportState).data, &msg); err != nil {
			t.Fatal(err)
		}
		return msg
	}
	read(qtSessionState)
	if got := state(); got.Revision != initial.Revision || got.Result != "ok" {
		t.Fatal(got)
	}
	read(qtMsgMediaState)
	if p.permitsFrame(qtFrameGeometry, false) || p.permitsFrame(qtMappedFileDrop, true) || p.permitsFrame(qtRenderDemand, true) ||
		p.permitsFrame(qtViewportState, true) || p.permitsFrame(qtSetViewportPrefs, false) {
		t.Fatal("unnegotiated capability or wrong direction")
	}
	edit := func() qtViewportStateMsg {
		t.Helper()
		payload := fmt.Sprintf(`{"scope":"peer","expectedRevision":"%d","patch":{"edgePanEnabled":false}}`, initial.Revision)
		if err := writeQtFrame(c, qtFrame{kind: qtSetViewportPrefs, data: []byte(payload)}); err != nil {
			t.Fatal(err)
		}
		return state()
	}
	if got := edit(); got.Result != "ok" || got.Override.EdgePanEnabled == nil || *got.Override.EdgePanEnabled {
		t.Fatal(got)
	}
	if got := edit(); got.Result != "conflict" || got.Revision == initial.Revision {
		t.Fatal(got)
	}
	global := newViewportService(dir, "")
	g, err := global.readViewport()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = global.updateViewport(viewportScopeGlobal, g.Revision, viewportPatch{EdgePanEnabled: new(true)}, nil); err != nil {
		t.Fatal(err)
	}
	p.refreshViewport()
	if got := state(); !got.Global.EdgePanEnabled || got.Effective.EdgePanEnabled {
		t.Fatal("explicit false lost on global push", got)
	}
}
