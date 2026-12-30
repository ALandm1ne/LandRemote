package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"crypto/tls"
	"landremote/internal/assist"
	"landremote/internal/input/inputtest"
	"landremote/internal/rendezvous"
)

func startAssistTestSignalServer(t *testing.T, maxFailures uint8) (string, string) {
	t.Helper()
	dir := t.TempDir()
	certPath := filepath.Join(dir, "server.crt")
	keyPath := filepath.Join(dir, "server.key")
	pin, err := rendezvous.GenerateSelfSignedCert(certPath, keyPath, []string{"127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	tlsCfg, err := rendezvous.ServerTLSConfig(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	srv := rendezvous.NewServer(rendezvous.ServerConfig{
		AssistEnable:             true,
		AssistMaxConns:           64,
		AssistMaxSlots:           32,
		AssistMaxReservations:    16,
		AssistCreateRatePerMin:   6000,
		AssistJoinRatePerMin:     6000,
		AssistMaxFailuresPerSlot: maxFailures,
		AssistReservationTTL:     5 * time.Second,
	})
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := tls.NewListener(tcp, tlsCfg)
	hs := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = hs.Serve(ln) }()
	t.Cleanup(func() {
		srv.CloseAll()
		_ = hs.Close()
		_ = ln.Close()
	})
	return "wss://" + tcp.Addr().String() + "/v1/ws", pin
}

func loopbackAssistEndpoints(ctx context.Context) ([]endpoint, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ip := netip.MustParseAddr("127.0.0.1")
	filter, err := rendezvous.NewCandidateFilter(rendezvous.CandidatePolicy{AllowedCIDRs: []string{"127.0.0.0/8"}})
	if err != nil {
		return nil, err
	}
	row := adapterCandidate{Candidate: rendezvous.Candidate{Interface: "lo", Physical: true, IP: ip}, index: 1, prefix: 8}
	policy := rendezvous.EgressPolicyV2{
		Class:       rendezvous.EgressPhysical,
		LocalCIDRs:  []string{"127.0.0.0/8"},
		RemoteCIDRs: []string{"127.0.0.0/8"},
	}
	set := &candidateSet{local: []adapterCandidate{row}, filter: filter, v1Media: &policy, loopback: true}
	return []endpoint{{Interface: "lo", IP: ip, Index: 1, PrefixLen: 8, candidates: set}}, nil
}

func newAssistTestBridge(t *testing.T, ctx context.Context, signalURL, pin string) (*desktopBridge, string) {
	t.Helper()
	dir := t.TempDir()
	if signalURL != "" {
		if err := rendezvous.NewProfileStore(dir).Save(rendezvous.ProfileConfig{
			Version:          1,
			DefaultProfileID: "test-signal",
			Profiles: []rendezvous.SignalProfile{{
				ID:            "test-signal",
				Name:          "Test Assist Signal",
				Mode:          rendezvous.ModeSignalServer,
				URL:           signalURL,
				TLSPolicy:     rendezvous.TLSPinnedCert,
				CertPinSHA256: pin,
			}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	m := initTrayModel(ctx, residentOptions{dir: dir, redact: true}, nil, nil)
	m.qtViewers = true
	m.qtLaunch = &qtViewerLaunch{parent: localViewerTestIdentity(t), enhanced: true}
	b := &desktopBridge{dir: dir, model: m, launch: m.qtLaunch}
	t.Cleanup(func() {
		done := make(chan struct{})
		go func() {
			b.Close()
			m.close()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("desktopBridge.Close() exceeded 3s budget")
		}
	})
	return b, dir
}

func dispatchBridgeJSON(t *testing.T, b *desktopBridge, raw string) (desktopReply, []byte) {
	t.Helper()
	req, ok := parseDesktopRequest([]byte(raw))
	if !ok {
		t.Fatalf("parseDesktopRequest rejected %s", raw)
	}
	reply := b.handle(t.Context(), req)
	encoded, err := json.Marshal(reply)
	if err != nil {
		t.Fatalf("marshal reply: %v", err)
	}
	return reply, encoded
}

func waitAssistState(t *testing.T, b *desktopBridge, timeout time.Duration, pred func(*desktopAssistState) bool) *desktopAssistState {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		reply, _ := dispatchBridgeJSON(t, b, `{"v":1,"op":"snapshot"}`)
		if reply.Assist != nil && pred(reply.Assist) {
			return reply.Assist
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for assist state; last=%+v", reply.Assist)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestAssistEndToEndControlRevokeDisconnectAndRotate(t *testing.T) {
	signalURL, pin := startAssistTestSignalServer(t, 5)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	hostBridge, hostDir := newAssistTestBridge(t, ctx, signalURL, pin)
	helperBridge, helperDir := newAssistTestBridge(t, ctx, signalURL, pin)

	// Initialize both assist runtimes via snapshot and verify schema invariants.
	hostSnap, hostRaw := dispatchBridgeJSON(t, hostBridge, `{"v":1,"op":"snapshot"}`)
	if hostSnap.Assist == nil || !hostSnap.Assist.Available || hostSnap.Assist.AllowIncoming || hostSnap.Assist.Code != "" {
		t.Fatalf("unexpected initial host assist state: %+v", hostSnap.Assist)
	}
	if !bytes.Contains(hostRaw, []byte(`"recentIds":[]`)) {
		t.Fatalf("expected non-null empty recentIds array in JSON: %s", hostRaw)
	}
	hostID := hostSnap.Assist.DeviceID
	if len(hostID) != 9 || hostSnap.Assist.FormattedDeviceID != assist.FormatID(hostID) {
		t.Fatalf("invalid host assist ID: %q / %q", hostID, hostSnap.Assist.FormattedDeviceID)
	}

	helperSnap, _ := dispatchBridgeJSON(t, helperBridge, `{"v":1,"op":"snapshot"}`)
	if helperSnap.Assist == nil || !helperSnap.Assist.Available {
		t.Fatalf("unexpected initial helper assist state: %+v", helperSnap.Assist)
	}

	// Inject loopback endpoints and fake host capture/input hooks.
	dev := new(inputtest.Memory)
	hostBridge.assist.endpoints = loopbackAssistEndpoints
	hostBridge.assist.media = assistTestMedia(dev)
	helperBridge.assist.endpoints = loopbackAssistEndpoints

	// Self-ID connection must be rejected cleanly with outboundPhase=failed without corrupting Mode.
	selfReply, _ := dispatchBridgeJSON(t, helperBridge,
		`{"v":1,"op":"assist-connect","targetId":"`+helperSnap.Assist.DeviceID+`","code":"WUQ4HACF","readOnly":false}`)
	if selfReply.OK || selfReply.Mode != "resident" || !selfReply.ControllerAvailable {
		t.Fatalf("unexpected self-connect reply metadata: ok=%v mode=%s avail=%v", selfReply.OK, selfReply.Mode, selfReply.ControllerAvailable)
	}
	if selfReply.Assist == nil || selfReply.Assist.OutboundPhase != "failed" || !strings.Contains(selfReply.Assist.OutboundError, "不能连接本机") {
		t.Fatalf("expected outboundPhase=failed on self-connect, got %+v", selfReply.Assist)
	}

	// Enable incoming assistance on host and wait until slot is published & ready.
	enReply, _ := dispatchBridgeJSON(t, hostBridge, `{"v":1,"op":"assist-set-enabled","enabled":true}`)
	if !enReply.OK || enReply.Assist == nil || !enReply.Assist.AllowIncoming || len(enReply.Assist.Code) != 8 {
		t.Fatalf("assist-set-enabled failed: %+v", enReply.Assist)
	}
	readyHost := waitAssistState(t, hostBridge, 5*time.Second, func(s *desktopAssistState) bool {
		return s.HostPhase == "ready" && len(s.Code) == 8
	})
	initialCode := readyHost.Code

	// Helper initiates connection (readOnly=false -> direct control without host accept popup).
	connReply, connRaw := dispatchBridgeJSON(t, helperBridge,
		`{"v":1,"op":"assist-connect","targetId":"`+hostID+`","code":"`+initialCode+`","readOnly":false}`)
	if !connReply.OK || connReply.ViewerSession == nil {
		t.Fatalf("assist-connect failed: code=%s msg=%s", connReply.Code, connReply.Message)
	}
	if !bytes.Contains(connRaw, []byte(`"ephemeral":true`)) ||
		!bytes.Contains(connRaw, []byte(`"hostUpdateControls":false`)) ||
		!bytes.Contains(connRaw, []byte(`"clipboardControls":false`)) ||
		!bytes.Contains(connRaw, []byte(`"fileManager":false`)) ||
		!bytes.Contains(connRaw, []byte(`"display":false`)) {
		t.Fatalf("ephemeral viewer descriptor leaked forbidden capabilities: %s", connRaw)
	}

	// Attach synthetic Qt viewer over the real named pipe and receive tagged video frames.
	viewer := openAssistTestViewer(t, *connReply.ViewerSession)
	viewer.waitVideo(t, false)
	viewer.waitVideo(t, true)

	// Host must report active inbound assist with control allowed (zero accept popup).
	activeHost := waitAssistState(t, hostBridge, 5*time.Second, func(s *desktopAssistState) bool {
		return s.InboundActive && s.InboundControlPolicy == "allowed" && s.InboundCanRevoke && s.InboundCanDisconnect
	})
	if activeHost.HostPhase != "active" {
		t.Fatalf("expected hostPhase=active, got %+v", activeHost)
	}

	// Send keystroke from helper and confirm it reaches host's input device.
	viewer.key(t, 0x04, true)
	viewer.key(t, 0x04, false)
	deadline := time.Now().Add(5 * time.Second)
	for dev.State().Applied == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if dev.State().Applied == 0 {
		t.Fatal("expected direct keyboard input to be delivered without host accept popup")
	}

	// Host revokes control to read-only via JSONL.
	revReply, _ := dispatchBridgeJSON(t, hostBridge, `{"v":1,"op":"assist-set-inbound-control","mode":"read-only"}`)
	if !revReply.OK || revReply.Assist == nil || !revReply.Assist.InboundActive ||
		revReply.Assist.InboundControlPolicy != "read-only" || revReply.Assist.InboundCanRevoke {
		t.Fatalf("unexpected revoke reply: %+v", revReply.Assist)
	}
	viewer.waitReadOnly(t)
	beforeApplied := dev.State().Applied
	viewer.key(t, 0x05, true)
	viewer.key(t, 0x05, false)
	time.Sleep(150 * time.Millisecond)
	if dev.State().Applied != beforeApplied {
		t.Fatalf("revoked assist session still delivered input (%d -> %d)", beforeApplied, dev.State().Applied)
	}

	// Host disconnects inbound assist; after_session policy must rotate the 8-char code and re-publish.
	discReply, _ := dispatchBridgeJSON(t, hostBridge, `{"v":1,"op":"assist-disconnect-inbound"}`)
	if !discReply.OK {
		t.Fatalf("assist-disconnect-inbound failed: %s %s", discReply.Code, discReply.Message)
	}
	rotatedHost := waitAssistState(t, hostBridge, 5*time.Second, func(s *desktopAssistState) bool {
		return !s.InboundActive && s.HostPhase == "ready" && len(s.Code) == 8 && s.Code != initialCode
	})
	rotatedCode := rotatedHost.Code

	// Helper outbound must return to idle and record hostID (and only hostID) in recentIds.
	helperIdle := waitAssistState(t, helperBridge, 5*time.Second, func(s *desktopAssistState) bool {
		return s.OutboundPhase == "idle"
	})
	if len(helperIdle.RecentIDs) != 1 || helperIdle.RecentIDs[0] != hostID {
		t.Fatalf("expected recentIds=[%s], got %v", hostID, helperIdle.RecentIDs)
	}

	// Verify ZERO long-term peers.json writes and ZERO verification codes on disk.
	for name, dir := range map[string]string{"host": hostDir, "helper": helperDir} {
		if _, err := os.Stat(filepath.Join(dir, "peers.json")); !os.IsNotExist(err) {
			t.Fatalf("%s unexpectedly created peers.json (err=%v)", name, err)
		}
		rawPrefs, err := os.ReadFile(filepath.Join(dir, "assist_prefs.json"))
		if err != nil {
			t.Fatalf("read %s assist_prefs.json: %v", name, err)
		}
		if strings.Contains(string(rawPrefs), initialCode) || strings.Contains(string(rawPrefs), rotatedCode) {
			t.Fatalf("%s assist_prefs.json leaked verification code: %s", name, rawPrefs)
		}
	}

	// Verify refresh policy, manual refresh, remove recent, and clear recent ops.
	polReply, _ := dispatchBridgeJSON(t, hostBridge, `{"v":1,"op":"assist-set-refresh-policy","policy":"hourly"}`)
	if !polReply.OK || polReply.Assist.RefreshPolicy != "hourly" {
		t.Fatalf("set refresh policy failed: %+v", polReply.Assist)
	}
	refReply, _ := dispatchBridgeJSON(t, hostBridge, `{"v":1,"op":"assist-refresh-code"}`)
	if !refReply.OK || len(refReply.Assist.Code) != 8 || refReply.Assist.Code == rotatedCode {
		t.Fatalf("manual refresh code failed: %+v", refReply.Assist)
	}
	rmReply, _ := dispatchBridgeJSON(t, helperBridge, `{"v":1,"op":"assist-remove-recent","targetId":"`+hostID+`"}`)
	if !rmReply.OK || len(rmReply.Assist.RecentIDs) != 0 {
		t.Fatalf("remove recent failed: %+v", rmReply.Assist)
	}
	clrReply, _ := dispatchBridgeJSON(t, helperBridge, `{"v":1,"op":"assist-clear-recent"}`)
	if !clrReply.OK || len(clrReply.Assist.RecentIDs) != 0 {
		t.Fatalf("clear recent failed: %+v", clrReply.Assist)
	}
}

func TestAssistFiveFailedAuthAttemptsRotateCode(t *testing.T) {
	signalURL, pin := startAssistTestSignalServer(t, 5)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	hostBridge, _ := newAssistTestBridge(t, ctx, signalURL, pin)
	_, _ = dispatchBridgeJSON(t, hostBridge, `{"v":1,"op":"snapshot"}`)
	hostBridge.assist.endpoints = loopbackAssistEndpoints
	hostBridge.assist.media = assistTestMedia(new(inputtest.Memory))

	_, _ = dispatchBridgeJSON(t, hostBridge, `{"v":1,"op":"assist-set-enabled","enabled":true}`)
	readyHost := waitAssistState(t, hostBridge, 5*time.Second, func(s *desktopAssistState) bool {
		return s.HostPhase == "ready" && len(s.Code) == 8
	})
	initialCode := readyHost.Code
	wrongCode := "AAAAAAAA"
	if initialCode == wrongCode {
		wrongCode = "BBBBBBBB"
	}

	origin, wsURL, err := assist.CanonicalOrigin(signalURL)
	if err != nil {
		t.Fatal(err)
	}
	route := assist.RouteKey(origin, readyHost.DeviceID)
	for i := 0; i < 5; i++ {
		if i > 0 {
			time.Sleep(25 * time.Millisecond)
		}
		attemptCtx, stop := context.WithTimeout(ctx, 5*time.Second)
		client, err := rendezvous.DialAssistHelper(attemptCtx, rendezvous.AssistDialConfig{
			URL: wsURL, CertPin: pin, Route: route,
		})
		if err != nil {
			stop()
			t.Fatalf("attempt %d dial failed: %v", i+1, err)
		}
		_, err = assist.HandshakeHelper(attemptCtx, client.Conn(), assist.HandshakeConfig{
			Origin: origin, AssistID: readyHost.DeviceID, Code: wrongCode, Attempt: client.Attempt(),
		})
		_ = client.Close()
		stop()
		if err == nil {
			t.Fatalf("attempt %d unexpectedly authenticated with wrong code", i+1)
		}
	}

	// Host must detect ErrAssistSlotLocked, rotate its 8-char code, and re-publish cleanly.
	rotated := waitAssistState(t, hostBridge, 8*time.Second, func(s *desktopAssistState) bool {
		return s.HostPhase == "ready" && len(s.Code) == 8 && s.Code != initialCode
	})
	if rotated.Code == initialCode {
		t.Fatal("host did not rotate verification code after 5 failed attempts")
	}
}

func TestAssistUnavailablePreservesWorkbenchMode(t *testing.T) {
	t.Setenv("LANDREMOTE_SIGNAL_URL", "")
	t.Setenv("LANDREMOTE_SIGNAL_PIN", "")
	setBuiltinSignalForTest(t, "", "", "")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// Empty signal config (no default signal server).
	b, _ := newAssistTestBridge(t, ctx, "", "")
	snap, _ := dispatchBridgeJSON(t, b, `{"v":1,"op":"snapshot"}`)
	if snap.Assist == nil || snap.Assist.Available || snap.Assist.Reason == "" {
		t.Fatalf("expected unavailable assist state, got %+v", snap.Assist)
	}
	reply, _ := dispatchBridgeJSON(t, b, `{"v":1,"op":"assist-connect","targetId":"976035642","code":"WUQ4HACF","readOnly":false}`)
	if reply.OK || reply.Code != "assist-unavailable" || reply.Mode != "resident" || !reply.ControllerAvailable {
		t.Fatalf("assist-unavailable corrupted workbench mode: ok=%v code=%s mode=%s avail=%v",
			reply.OK, reply.Code, reply.Mode, reply.ControllerAvailable)
	}
}
