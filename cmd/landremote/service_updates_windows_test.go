package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"landremote/internal/displayobserve"
	"landremote/internal/hostaccess"
	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/releasesig"
	"landremote/internal/rendezvous"
	"landremote/internal/windisplay"
	"landremote/internal/winmanage"
	"landremote/internal/winservice"
	"landremote/internal/winupdate"
)

// Exercise the same signed evidence through both desktop and SYSTEM parsers.
// All assets live in a test RoundTripper. No real download or privileged
// action is required to test independent selection and authorization.
func serviceCatalogFixture(t *testing.T) (*verifiedRelease, *appUpdater, map[string][]byte) {
	t.Helper()
	_, _, _ = signedB2Fixture(t)
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	oldKeys, oldBuild, oldRemote := winupdate.ReleasePublicKeys, winupdate.ServiceUpdateBuild, officialRemoteUpdateBuild
	t.Cleanup(func() {
		winupdate.ReleasePublicKeys, winupdate.ServiceUpdateBuild, officialRemoteUpdateBuild = oldKeys, oldBuild, oldRemote
	})
	defaultUpdatePublicKey = releasesig.FormatPublicKey(pub)
	winupdate.ReleasePublicKeys, winupdate.ServiceUpdateBuild, officialRemoteUpdateBuild = defaultUpdatePublicKey, currentAppVersion(), currentAppVersion()
	policy, err := policyFor(updateConfig{Source: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	const version = "1.2.3"
	d, err := releasesig.DescribeB2(version, strings.NewReader(setupBody))
	if err != nil {
		t.Fatal(err)
	}
	descriptor, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	files := make([]map[string]any, 0, 4)
	for _, f := range [][2]string{{"landremote-qt.exe", "qt_frontend"}, {"landremote-service.exe", "backend"}, {"landremote-update.exe", "update_helper"}, {"landremote.exe", "backend"}} {
		files = append(files, map[string]any{"path": f[0], "role": f[1], "version": version, "size": 1, "sha256": revisionOf([]byte("a"))})
	}
	inventory, err := json.Marshal(map[string]any{"schema_version": 1, "product": "LandRemote", "channel": "stable", "platform": "windows", "architecture": "amd64",
		"version": version, "installer_kind": "inno-service-v1", "installer_architecture": "x86", "min_updater": 1, "layout_version": 1, "files": files})
	if err != nil {
		t.Fatal(err)
	}
	descName, invName := releasesig.B2DescriptorName(version), winupdate.ServiceInventoryName(version)
	sums := fmt.Appendf(nil, "%s  %s\n%s  %s\n%s  %s\n", revisionOf(descriptor), descName, d.SHA256, d.Installer, revisionOf(inventory), invName)
	signature, err := releasesig.SignManifestV2(key, version, time.Now(), sums, false)
	if err != nil {
		t.Fatal(err)
	}
	latest := githubRelease{Tag: "v" + version, Body: "security_critical=true"}
	responses := map[string][]byte{}
	for name, data := range map[string][]byte{d.Installer: []byte(setupBody), descName: descriptor, invName: inventory, "SHA256SUMS.txt": sums, "SHA256SUMS.txt.sig": signature} {
		url := "https://updates.example.invalid/releases/b2/" + name
		latest.Assets = append(latest.Assets, releaseAsset{Name: name, Size: int64(len(data)), BrowserURL: url})
		responses[url] = data
	}
	responses[defaultUpdateMirror], err = json.Marshal(latest)
	if err != nil {
		t.Fatal(err)
	}
	v, err := verifyReleaseBundle(policy, latest.Tag, releaseAsset{Name: d.Installer, Size: d.Size}, sums, signature, descriptor)
	if err != nil {
		t.Fatal(err)
	}
	client := serviceDownloader(t.Context())
	transport := client.client.Transport.(*http.Transport)
	if transport.Proxy != nil || !transport.DisableCompression || transport.MaxResponseHeaderBytes == 0 {
		t.Fatal("unbounded service transport")
	}
	client.client.Transport = updateRoundTrip(func(req *http.Request) (*http.Response, error) {
		data, ok := responses[req.URL.String()]
		if !ok || req.Header.Get("Authorization") != "" || req.Header.Get("Cookie") != "" {
			t.Fatal("unexpected request")
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), ContentLength: int64(len(data)), Body: io.NopCloser(bytes.NewReader(data))}, nil
	})
	return v, client, responses
}

func TestServiceIndependentDiscovery(t *testing.T) {
	v, client, assets := serviceCatalogFixture(t)
	p := machineUpdatePolicy{1, true, true, 1}
	release, err := serviceDiscovery(t.Context(), client, p)
	if err != nil {
		t.Fatal(err)
	}
	if release.candidate.SecurityCritical || release.remote().SecurityCritical || !manageipc.ValidNonce(release.remote().ReleaseID) ||
		release.digest != serviceBundleID(v.Version, v.SumsSHA256, v.SignatureSHA256) {
		t.Fatal("catalog mismatch or unsigned security flag")
	}
	release.policy.Remote = false
	if release.remote().ReleaseID != "" {
		t.Fatal("remote opt-out ignored")
	}
	release.policy.Remote = true
	officialRemoteUpdateBuild = ""
	if release.remote().ReleaseID != "" {
		t.Fatal("unqualified remote build")
	}
	if officialTransport(updateConfig{Source: "github", Repo: "custom/repo"}, releaseAsset{ID: 1}) ||
		officialTransport(updateConfig{Source: "mirror", MirrorURL: defaultUpdateMirror}, releaseAsset{}) ||
		officialTransport(updateConfig{Source: "github"}, releaseAsset{}) {
		t.Fatal("caller-selected asset")
	}
	for url, b := range assets {
		if !strings.HasSuffix(url, winupdate.ServiceInventoryName(v.Version)) && !strings.HasSuffix(url, ".sig") {
			continue
		}
		b[len(b)-1] ^= 1
		if _, err = serviceDiscovery(t.Context(), client, p); err == nil {
			t.Fatal("modified signed asset accepted")
		}
		b[len(b)-1] ^= 1
	}
}

func TestServiceUpdateRoute(t *testing.T) {
	v, _, _ := serviceCatalogFixture(t)
	b, status := managedUpdateFixture(t)
	u := b.updater
	u.resetLocked(updateConfig{Source: "auto"})
	u.stable.Release = v
	u.status.LatestVersion = v.Tag
	u.status.SignatureVerified = true
	u.readyLocked((signedCacheFixture{cache: u.cache}).publish(t, v, setupBody))
	b.managed.openUpdate = func(context.Context, serviceUpdateRoute, serviceInstallIntent) (updateTransaction, error) {
		t.Fatal("projection started installation")
		return nil, nil
	}
	route := func() serviceUpdateRoute { return b.serviceInstallRoute(t.Context(), u.Snapshot()) }
	if r := route(); r.eligible() || r.blocked || r.reason != serviceIncompatible {
		t.Fatalf("legacy fallback: %s", r.reason)
	}
	status.Body.Next = serviceOfferPrefix + "disabled"
	if r := route(); r.eligible() || r.blocked || r.reason == "" {
		t.Fatal("disabled fallback")
	}
	status.Body.Next = serviceOfferPrefix + "display"
	if r := route(); !r.blocked || r.eligible() {
		t.Fatal("recovery fallback")
	}
	status.Body.Next = serviceOfferPrefix + manageipc.NewNonce()
	status.Body.Digest = serviceBundleID(v.Version, v.SumsSHA256, v.SignatureSHA256)
	r := route()
	if !r.eligible() || r.reason != "" {
		t.Fatalf("trusted projection: %s", r.reason)
	}
	q := serviceInstallIntent{1, "update.begin_local", manageipc.NewID(), r.digest, r.target}
	if !r.accepts(q) {
		t.Fatal("invalid service intent")
	}
	q.Target = currentAppVersion()
	if r.accepts(q) {
		t.Fatal("downgrade")
	}
	status.RuntimeReady = false
	if !route().blocked {
		t.Fatal("busy service")
	}
	status.RuntimeReady = true
	status.Body.Digest = manageipc.NewNonce()
	if !route().blocked {
		t.Fatal("changed service release")
	}
	u.config = updateConfig{Source: "github", Repo: "custom/repo"}
	if r = route(); r.eligible() || r.blocked || r.reason == "" {
		t.Fatal("custom source escalated")
	}
	u.config = updateConfig{Source: "auto"}
	b.managed = nil
	if r = route(); r.eligible() || r.blocked || r.reason == "" {
		t.Fatal("missing service")
	}
	appVersion = v.Version
	if !route().blocked {
		t.Fatal("same version accepted")
	}
}

func TestServiceUpdateTransactionProtocol(t *testing.T) {
	q := serviceInstallIntent{1, "update.begin_local", manageipc.NewID(), manageipc.NewNonce(), "1.2.3"}
	hello := manageipc.NewHello(manageipc.Control, manageipc.NewID(), "")
	link := serviceUpdateLink{intent: q, welcome: manageipc.NewWelcome(hello, manageipc.NewID(), manageipc.NewID()), valid: func() bool { return true }}
	var wire bytes.Buffer
	if err := writeUpdateFrame(&wire, link.request(1)); err != nil {
		t.Fatal(err)
	}
	var req manageipc.Request
	if readUpdateFrame(&wire, &req) != nil || !link.matches(req, 1) || link.matches(req, 2) {
		t.Fatal("request binding")
	}
	req.Body = append(req.Body[:len(req.Body)-1], []byte(`,"installer_path":"outside"}`)...)
	if link.matches(req, 1) {
		t.Fatal("unexpected installer path")
	}
	req = link.request(2)
	req.WorkerEpoch = manageipc.NewID()
	if link.matches(req, 2) {
		t.Fatal("worker epoch substitution")
	}
	for _, raw := range []string{`{"v":1,"v":1}`, `{"v":1,"url":"outside"}`, "null", strings.Repeat(" ", serviceFrameLimit+1)} {
		data := binary.BigEndian.AppendUint32(nil, uint32(len(raw)))
		if readUpdateFrame(bytes.NewReader(append(data, raw...)), &serviceInstallIntent{}) == nil {
			t.Fatal("unsafe frame")
		}
	}
	client, server := net.Pipe()
	link.conn = client
	go func() {
		defer server.Close()
		_ = writeUpdateFrame(server, link.response(1, "prepared"))
		var confirm manageipc.Request
		_ = readUpdateFrame(server, &confirm)
	}()
	if err := link.WaitElevationReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := link.Commit(t.Context(), nil); !errors.Is(err, winupdate.ErrCommitUnknown) {
		t.Fatal("lost commit receipt permitted retry", err)
	}
	for _, wrongID := range []bool{true, false} {
		client, server := net.Pipe()
		link.conn, link.ready = client, true
		receipt := link.response(2, "aborted")
		want := errServiceAborted
		if wrongID {
			receipt.OperationID = manageipc.NewID()
			want = winupdate.ErrCommitUnknown
		}
		go func() {
			defer server.Close()
			var confirm manageipc.Request
			_ = readUpdateFrame(server, &confirm)
			_ = writeUpdateFrame(server, receipt)
		}()
		if err := link.Commit(t.Context(), nil); !errors.Is(err, want) {
			t.Fatalf("abort binding: got %v, want %v", err, want)
		}
	}
}

func TestServiceUpdateSubject(t *testing.T) {
	id, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	installation, peer := manageipc.NewID(), id.DeviceID
	p := managedstate.Peer{DeviceID: peer, PubKey: base64.StdEncoding.EncodeToString(id.Public), Role: rendezvous.RoleController, PairedAt: 1}
	h := managedstate.PeerHistory{DeviceID: peer, PairRevision: 1}
	s := managedstate.Snapshot{DeviceID: manageipc.NewNonce(),
		Peers:   managedstate.PeerDocument{Revision: 2, Peers: map[string]managedstate.Peer{peer: p}},
		History: managedstate.HistoryDocument{History: map[string]managedstate.PeerHistory{peer: h}}}
	login := winmanage.ConsoleUser{UserSID: "user", LogonSID: "logon", SessionID: 1, AuthID: 1}
	derive := func() string { return remoteUpdateSubject(installation, s, peer, login) }
	subject := derive()
	if !manageipc.ValidNonce(subject) || derive() != subject {
		t.Fatal("unstable subject")
	}
	login.AuthID++
	if derive() == subject || derive() == "" {
		t.Fatal("logon instance not bound")
	}
	login.AuthID--
	login.Locked = true
	if derive() != "" {
		t.Fatal("locked login")
	}
	login.Locked = false
	h.PairRevision++
	s.History.History[peer] = h
	if derive() == subject || derive() == "" {
		t.Fatal("pair revision not bound")
	}
	for _, change := range []func(*managedstate.Peer){
		func(p *managedstate.Peer) { p.Revoked = true },
		func(p *managedstate.Peer) { p.RevokedEpoch++ },
		func(p *managedstate.Peer) { p.PubKey = "" },
		func(p *managedstate.Peer) { p.Role = rendezvous.RoleHost },
	} {
		denied := p
		change(&denied)
		s.Peers.Peers[peer] = denied
		if derive() != "" {
			t.Fatal("invalid pairing selected a receipt")
		}
	}
}

func TestServiceUpdatePhysicalBaseline(t *testing.T) {
	size := displayobserve.DisplaySize{Width: 1920, Height: 1080}
	primary := displayobserve.TopologyPath{MonitorDevicePath: "primary", IsPrimary: true, DPIPercent: 100,
		Mode: displayobserve.DisplayMode{Desktop: size, Target: size, PixelFormat: 4,
			SignalHz: displayobserve.RefreshRate{Num: 60000, Den: 1001}}}
	other := primary
	other.MonitorDevicePath, other.SourceID, other.TargetID = "secondary", 1, 1
	other.IsPrimary, other.Mode.Left = false, int32(size.Width)
	topology := func(paths ...displayobserve.TopologyPath) displayobserve.TopologySnapshot {
		return displayobserve.TopologySnapshot{Paths: paths}
	}
	snap := windisplay.Snapshot{Target: windisplay.TargetIdentity{MonitorDevicePath: primary.MonitorDevicePath},
		DPI: windisplay.DPIScaleState{CurrentPercent: 100}, CurrentMode: windisplay.Mode{Width: size.Width, Height: size.Height}}
	baseline := topology(primary, other)
	r := &b2HostRun{}
	if !verifiedPhysicalDesktop(baseline, snap) || !r.matchesBaseline(baseline) || !r.matchesBaseline(topology(other, primary)) {
		t.Fatal("complete physical topology rejected")
	}
	if r.matchesBaseline(topology(primary)) || verifiedPhysicalDesktop(topology(primary, primary), snap) || verifiedPhysicalDesktop(topology(), snap) {
		t.Fatal("partial, duplicate or unknown physical topology")
	}
	for _, change := range []func(*displayobserve.TopologyPath){
		func(p *displayobserve.TopologyPath) { p.DPIPercent = 125 },
		func(p *displayobserve.TopologyPath) { p.Mode.SignalHz = displayobserve.RefreshRate{Num: 60, Den: 1} },
		func(p *displayobserve.TopologyPath) { p.Mode.Left++ },
		func(p *displayobserve.TopologyPath) { p.Mode.Rotation++ },
		func(p *displayobserve.TopologyPath) { p.SourceID = primary.SourceID },
	} {
		p := other
		change(&p)
		if r.matchesBaseline(topology(primary, p)) {
			t.Fatal("secondary display change did not invalidate the grant")
		}
	}
	for _, change := range []func(*displayobserve.TopologyPath){
		func(p *displayobserve.TopologyPath) { p.IsVirtual = true },
		func(p *displayobserve.TopologyPath) { p.EDIDManufactureID, p.EDIDProductCodeID = 0xAB4D, 0xD1CE },
		func(p *displayobserve.TopologyPath) { p.DPIPercent = 0 },
		func(p *displayobserve.TopologyPath) { p.MonitorDevicePath = "" },
	} {
		p := other
		change(&p)
		if verifiedPhysicalDesktop(topology(primary, p), snap) {
			t.Fatal("unverified output counted as physical")
		}
	}
}

func TestServiceUpdateFinalDisplayBarrier(t *testing.T) {
	u := &serviceUpdates{}
	op := &serviceOperation{manager: u, ctx: t.Context()}
	u.displayUntil.Store(int64(windows.DurationSinceBoot() + time.Second))
	before := int64(windows.DurationSinceBoot())
	u.probedAt.Store(before)
	go func() {
		select {
		case <-t.Context().Done():
		case <-time.After(70 * time.Millisecond):
			u.probedAt.Store(int64(windows.DurationSinceBoot()))
		}
	}()
	if !op.freshDisplay() {
		t.Fatal("fresh observation rejected")
	}
	if u.probedAt.Load() == before {
		t.Fatal("old observation authorized commit")
	}
	u.displayEpoch.Add(1)
	if op.freshDisplay() {
		t.Fatal("changed topology authorized commit")
	}
}

func TestServiceUpdateGrantAndWorkerEvidence(t *testing.T) {
	now := windows.DurationSinceBoot()
	s := ExecutionSnapshot{Actor: "console", Peer: manageipc.NewNonce(), Session: manageipc.NewID(), ServiceEpoch: manageipc.NewID(),
		WorkerEpoch: manageipc.NewID(), ConsoleEpoch: 1, DesktopEpoch: 1, Desktop: hostaccess.UserDesktop, PolicyRevision: 1,
		SharingRevision: 1, PeerRevision: 1, GrantRevision: 1, GrantDenyFloor: 1, Paired: true, Control: true, State: executionEnabled}
	s.Lease = winservice.WorkerLease{ServiceEpoch: s.ServiceEpoch, WorkerEpoch: s.WorkerEpoch, IssuedAt: now, Deadline: now + time.Second}
	if !remoteUpdateGrant(s, now) || remoteUpdateGrant(s, s.Lease.Deadline) {
		t.Fatal("lease expiry")
	}
	for _, change := range []func(*ExecutionSnapshot){
		func(x *ExecutionSnapshot) { x.Control = false }, func(x *ExecutionSnapshot) { x.Paired = false }, func(x *ExecutionSnapshot) { x.Desktop = hostaccess.LoginScreen },
		func(x *ExecutionSnapshot) { x.Login = true }, func(x *ExecutionSnapshot) { x.Scope = revokeSession },
	} {
		denied := s
		change(&denied)
		if remoteUpdateGrant(denied, now) || sameUpdateGrant(s, denied) {
			t.Fatal("stale grant")
		}
	}
	u := &workerUpdates{}
	u.until.Store(int64(s.Lease.Deadline))
	f := managedViewFrame{ExecutionSnapshot: s, Host: &b2HostFrame{}, Update: &workerUpdateFrame{Version: "1.2.3", Candidate: manageipc.NewNonce()}}
	var ack manageipc.Reply
	if !u.apply(f, &ack) || u.candidate.ReleaseID == "" || ack.Body.Page[0].Status != updateProbeOK {
		t.Fatal("missing worker observation")
	}
	manager := &serviceUpdates{}
	if !manager.accept(f, &ack) || manager.displayUntil.Load() != u.until.Load() || len(ack.Body.Page) != 0 {
		t.Fatal("display observation was lost")
	}
	// No renewal may outlive its desktop observation. A failed probe
	// between two heartbeats must still invalidate the old display grant.
	before := manager.displayEpoch.Load()
	u.until.Store(int64(s.Lease.Deadline - 100*time.Millisecond))
	u.probeEpoch++
	if !u.apply(f, &ack) || !manager.accept(f, &ack) || manager.displayUntil.Load() != u.until.Load() || manager.displayEpoch.Load() == before {
		t.Fatal("missed display transition")
	}
	u.probeEpoch--
	if !u.apply(f, &ack) || manager.accept(f, &ack) {
		t.Fatal("replayed display observation")
	}
	for _, terminal := range []string{"committed", "failed", "unknown", ""} {
		w := &workerUpdates{request: manageipc.NewID(), operation: manageipc.NewID(), phase: "committing", drained: true, requested: u.candidate}
		result := &workerUpdateResult{Request: w.request, Operation: w.operation, Phase: terminal}
		lost := f
		lost.Update = &workerUpdateFrame{Result: result}
		want := terminal
		if terminal == "" {
			lost.Update.Result, want = nil, "unknown"
		}
		var reply manageipc.Reply
		if !w.apply(lost, &reply) || w.phase != want || reply.Body.Digest != "" {
			t.Fatalf("lost catalog during commit: got %s, want %s", w.phase, want)
		}
		w.until.Store(int64(s.Lease.Deadline))
		reply = manageipc.Reply{}
		if !w.apply(f, &reply) || w.phase != want || reply.Body.Digest != "" {
			t.Fatal("terminal operation re-armed")
		}
	}
	u.request, u.requested = manageipc.NewID(), u.candidate
	f.Update.Candidate = manageipc.NewNonce()
	ack = manageipc.Reply{}
	if !u.apply(f, &ack) || u.phase != "failed" || ack.Body.Digest != "" {
		t.Fatal("worker followed a replaced release")
	}
	u.until.Store(0)
	ack = manageipc.Reply{}
	if !u.apply(f, &ack) || ack.Body.Page[0].Status != updateProbeFailed || u.candidate.ReleaseID != "" {
		t.Fatal("stale display evidence")
	}
}
