package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/windows"

	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/rendezvous"
	"landremote/internal/winmedia"
	"landremote/internal/winupdate"
)

func TestProgramDataSessionActivity(t *testing.T) {
	machine := filepath.Join(t.TempDir(), "ProgramData")
	classic := filepath.Join(machine, "LandRemote")
	lookup, probe := knownProgramData, processProbe
	defer func() { knownProgramData, processProbe = lookup, probe }()
	knownProgramData = func() (string, error) { return machine, nil }
	denied := func(dir string, want error) {
		t.Helper()
		for _, acquire := range []func(string) (func(), error){
			acquireSessionAdmission, acquireSessionLease, acquireExclusiveSessionGuard,
		} {
			if end, err := acquire(dir); end != nil || !errors.Is(err, want) {
				if end != nil {
					end()
				}
				t.Fatalf("%s: got %v, want %v", dir, err, want)
			}
		}
		assertGuard(t, dir, sessionUnknown)
		if !isMaintenanceAdmissionActive(dir) {
			t.Fatalf("%s reported idle", dir)
		}
		if _, err := os.Lstat(filepath.Join(dir, "session-activity.lock")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: unexpected lock file or stat error: %v", dir, err)
		}
	}
	for _, dir := range []string{machine, filepath.Join(machine, "Other"), filepath.Join(classic, "managed")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		denied(dir, windows.ERROR_ACCESS_DENIED)
	}
	id := manageipc.NewID()
	for _, p := range []ModeProbe{
		{Role: clientRole, Anchor: present, Service: present, ServiceRunning: true, ProtectedAnchor: true,
			SupportedImage: true, InstallationID: id, ServiceInstallationID: id, MinimumReader: managedstate.MinimumReader},
		{Role: clientRole, Anchor: present, Service: absent},
		{Role: clientRole, Anchor: absent, Service: absent, ProbeError: os.ErrPermission},
	} {
		processProbe = func([]string) (ModeProbe, installationLocator) { return p, installationLocator{} }
		denied(classic, errManagedUnavailable)
	}
	processProbe = probe
	knownProgramData = func() (string, error) { return "", os.ErrPermission }
	denied(classic, windows.ERROR_ACCESS_DENIED)
	knownProgramData = func() (string, error) { return machine, nil }
	checkAdmissionIsTransient(t, classic)
	checkMaintenanceDrainsSessions(t, classic)
}

func TestManagedAdmissionNeverOpensLegacyDomain(t *testing.T) {
	probe := processProbe
	defer func() { processProbe = probe }()
	for _, p := range []ModeProbe{
		{},
		{Role: clientRole, Anchor: present, Service: absent},
		{Role: clientRole, Anchor: absent, Service: absent, ProbeError: os.ErrPermission},
	} {
		processProbe = func([]string) (ModeProbe, installationLocator) { return p, installationLocator{} }
		dir := t.TempDir()
		if end, err := acquireSessionLease(dir); end != nil || !errors.Is(err, errManagedUnavailable) {
			t.Fatal("admitted unverified mode", err)
		}
		if !isMaintenanceAdmissionActive(dir) {
			t.Fatal("unknown service reported available")
		}
		assertGuard(t, dir, sessionUnknown)
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Fatal("opened a legacy lock", err)
		}
	}
}

type testManagedViewConn struct {
	invoke func(manageipc.Request) (manageipc.Reply, error)
	closed bool
}

func (c *testManagedViewConn) Invoke(_ context.Context, q manageipc.Request) (manageipc.Reply, error) {
	return c.invoke(q)
}
func (c *testManagedViewConn) Close() error { c.closed = true; return nil }

func TestManagedSignalingScopedIntents(t *testing.T) {
	t.Run("worker", testTrustedViewerIntents)
	t.Run("idle_bye", func(t *testing.T) { testTrustedViewerDirect(t, false) })
	t.Run("immediate_bye", func(t *testing.T) { testTrustedViewerDirect(t, true) })
	signal := reflect.TypeFor[ControllerSignaling]()
	source := reflect.TypeFor[ControllerPeerSource]()
	if signal.NumMethod() != 5 || source.NumMethod() != 1 || source.Method(0).Name != "CheckAllowed" {
		t.Fatal("unexpected managed controller capabilities")
	}
	for name, want := range map[string]reflect.Type{"SendHello": reflect.TypeFor[HelloIntent](), "SendOffer": reflect.TypeFor[OfferIntent](),
		"SendVideoPath": reflect.TypeFor[PathIntent](), "SendInputPath": reflect.TypeFor[PathIntent](), "SendBye": reflect.TypeFor[ByeIntent]()} {
		method, ok := signal.MethodByName(name)
		if !ok || method.Type.NumIn() != 2 || method.Type.In(1) != want || method.Type.NumOut() != 1 || method.Type.Out(0) != reflect.TypeFor[error]() {
			t.Fatal("unscoped signaling API", name)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	host, _ := rendezvous.NewEphemeralIdentity()
	viewer, _ := rendezvous.NewEphemeralIdentity()
	rec := rendezvous.PeerRecord{DeviceID: host.DeviceID, PubKey: base64.StdEncoding.EncodeToString(host.Public), Role: rendezvous.RoleHost, PairedAt: 1, Revoked: new(bool)}
	epoch, worker, route, token := manageipc.NewID(), manageipc.NewID(), manageipc.NewID(), manageipc.NewNonce()
	m := &managedBackend{ctx: t.Context(), mode: ManagedClient, installationID: manageipc.NewID()}
	m.snapshot.Store(&workbenchSnapshot{DeviceID: viewer.DeviceID})
	closes := 0
	m.exchange = func(_ context.Context, ch manageipc.Channel, q manageipc.Request) (manageipc.Reply, error) {
		if ch != manageipc.Control || !m.viewer.mu.TryLock() {
			t.Fatal("wrong channel or client lock held during service request")
		}
		m.viewer.mu.Unlock()
		r := manageipc.Reply{Code: "ok", ServiceEpoch: epoch, Generation: 1, Revision: 1, Phase: "management-ready"}
		switch q.Operation {
		case "service.status":
			r.Body.Page = []manageipc.Projection{{ID: worker, Status: r.Phase, Revision: 1}, {ID: route, Status: "viewer", Revision: 1}}
		case "peers.list":
			raw, _ := json.Marshal(rec)
			r.Body.Page = []manageipc.Projection{{ID: host.DeviceID, Status: string(raw)}}
		case "viewer.open":
			var target manageipc.ViewerTarget
			if json.Unmarshal(q.Body, &target) != nil || target.Host != host.DeviceID || target.CapabilityHash != viewerCapabilityHash(false) || target.Kind != "video" {
				t.Fatal("unbound viewer request")
			}
			r.Body.RouteID, r.Body.RouteToken = route, token
			r.Body.Page = []manageipc.Projection{{ID: worker, Status: "100", Revision: 101}}
		case "viewer.close":
			var ref manageipc.Reference
			if json.Unmarshal(q.Body, &ref) != nil || ref.ID != route {
				t.Fatal("unbound close")
			}
			closes++
		default:
			t.Fatal("unexpected control invocation", q.Operation)
		}
		return r, nil
	}
	var sent []string
	c := &testManagedViewConn{invoke: func(q manageipc.Request) (manageipc.Reply, error) {
		var fields map[string]json.RawMessage
		var id string
		if json.Unmarshal(q.Body, &fields) != nil || json.Unmarshal(fields["route_id"], &id) != nil || id != route {
			t.Fatal("missing route binding")
		}
		for k := range fields {
			switch k {
			case "route_id", "hello", "sdp", "video", "path", "reason":
			default:
				t.Fatal("unexpected signing field", k)
			}
		}
		sent = append(sent, q.Operation)
		r := manageipc.Reply{Code: "ok", ServiceEpoch: epoch}
		if q.Operation == rendezvous.KindHello {
			e, err := rendezvous.SignEnvelope(host, viewer.DeviceID, rendezvous.KindReady, route, 1, 0, rendezvous.VideoReady{}, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(e)
			r.Body.Page = []manageipc.Projection{{ID: route, Status: string(raw), Revision: 1}}
		}
		return r, nil
	}}
	m.dialViewer = func(_ context.Context, r manageipc.Reply) (managedViewConnection, error) {
		if r.Body.RouteToken != token {
			t.Fatal("wrong one-use ticket")
		}
		return c, nil
	}
	release, err := m.acquireViewerLease(ctx, host.DeviceID, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err = m.acquireViewerLease(ctx, host.DeviceID, false); !errors.Is(err, manageipc.ErrBusy) {
		t.Fatal("second owner admitted", err)
	}
	client, end, err := m.openSignal(ctx, host.DeviceID, cancel)
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	if _, _, err = m.openSignal(ctx, host.DeviceID, cancel); err == nil {
		t.Fatal("replayed ticket")
	}
	s := client.(ControllerSignaling)
	if client.SendRelay(host.DeviceID, rendezvous.Envelope{}) == nil || s.SendBye(ctx, ByeIntent{Reason: "arbitrary"}) == nil || len(sent) != 0 {
		t.Fatal("untyped signing allowed")
	}
	cfg := PairedVideoControllerConfig{Identity: &rendezvous.Identity{DeviceID: viewer.DeviceID}, Peers: m, Signaling: s, Client: client, Now: time.Now, OfferTimeout: time.Second}
	hello := HelloIntent{VideoHelloPayload: rendezvous.VideoHelloPayload{Video: true}}
	if _, err = negotiateVideo(ctx, &cfg, rec, rendezvous.NewReplayGuard(), nil, route, hello, 1); err != nil {
		t.Fatal(err)
	}
	path := PathIntent{Local: "10.0.0.1:4444", Remote: "10.0.0.2:5555"}
	for _, err := range []error{s.SendOffer(ctx, OfferIntent{SDP: "v=0\r\n"}), s.SendVideoPath(ctx, path), s.SendInputPath(ctx, path), s.SendBye(ctx, ByeIntent{Reason: rendezvous.ByeLocalClose})} {
		if err != nil {
			t.Fatal(err)
		}
	}
	rec.RevokedEpoch++
	if s.SendHello(ctx, hello) == nil || ctx.Err() == nil {
		t.Fatal("re-pair did not fence existing route")
	}
	if !reflect.DeepEqual(sent, []string{rendezvous.KindHello, rendezvous.KindOffer, rendezvous.KindVideoPath, rendezvous.KindInputPath, rendezvous.KindBye}) {
		t.Fatal(sent)
	}
	end()
	if !c.closed || closes != 0 {
		t.Fatal("released service lease with transport")
	}
	release()
	release()
	if closes != 1 {
		t.Fatal("lease not closed exactly once", closes)
	}
}

func testTrustedViewerDirect(t *testing.T, immediate bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	controller, _ := rendezvous.NewEphemeralIdentity()
	host, _ := rendezvous.NewEphemeralIdentity()
	route := manageipc.NewID()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	server, err := rendezvous.NewDirectListener(listener, rendezvous.DirectConfig{Identity: host, AuthorizePeer: func(id string) bool { return id == controller.DeviceID }})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	sendBye := make(chan struct{})
	go func() {
		conn, err := server.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		e, err := conn.ReadEnvelope()
		if err != nil || e.Kind != rendezvous.KindHello || e.SessionID != route || e.Epoch != 1 ||
			rendezvous.VerifyEnvelope(e, controller.Public, controller.DeviceID, host.DeviceID, time.Now()) != nil {
			done <- manageipc.ErrAccessDenied
			return
		}
		ready, err := rendezvous.SignEnvelope(host, controller.DeviceID, rendezvous.KindReady, route, 1, 0, rendezvous.VideoReady{}, time.Now())
		if err == nil {
			err = conn.WriteEnvelope(ready)
		}
		if err != nil {
			done <- err
			return
		}
		if !immediate {
			select {
			case <-ctx.Done():
				done <- ctx.Err()
				return
			case <-sendBye:
			}
		}
		bye, err := rendezvous.SignEnvelope(host, controller.DeviceID, rendezvous.KindBye, route, 1, 0, ByeIntent{Reason: rendezvous.ByeLocalClose}, time.Now())
		if err == nil {
			err = conn.WriteEnvelope(bye)
		}
		done <- err
		<-ctx.Done()
	}()
	p := rendezvous.SignalProfile{ID: "test", Mode: rendezvous.ModeDirectEndpoint, Endpoints: []rendezvous.DirectEndpointSpec{{Host: "127.0.0.1", Port: listener.Addr().(*net.TCPAddr).Port, Transport: rendezvous.TransportTCP}}}
	s := trustedViewSignaling{id: controller, host: host.DeviceID, route: route, key: host.Public, profile: p, guard: rendezvous.NewReplayGuard(), readOnly: true, check: func() error { return nil }, reconnect: func() error { return nil }}
	if err = s.open(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.close()
	retired := make(chan struct{})
	s.listen(ctx, func() { close(retired) })
	formats := rendezvous.BuildControllerVideoOffer(baselineVideoCaps(), "auto", false, false)
	hello := rendezvous.VideoHello{VideoHelloPayload: rendezvous.VideoHelloPayload{Video: true, ReadOnly: true, VideoV2: &formats}}
	reply, err := s.execute(ctx, manageipc.Command{Request: manageipc.Request{Operation: rendezvous.KindHello}, Body: manageipc.HelloIntent{RouteID: route, Hello: hello}})
	var ready rendezvous.Envelope
	if err != nil || len(reply.Body.Page) != 1 || json.Unmarshal([]byte(reply.Body.Page[0].Status), &ready) != nil ||
		ready.Kind != rendezvous.KindReady || ready.SessionID != route || rendezvous.VerifyEnvelope(ready, host.Public, host.DeviceID, controller.DeviceID, time.Now()) != nil {
		t.Fatal("authenticated READY not delivered", err)
	}
	close(sendBye)
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
		t.Fatal("signed BYE did not retire the route")
	case <-retired:
	}
}

func testTrustedViewerIntents(t *testing.T) {
	id, _ := rendezvous.NewEphemeralIdentity()
	host, _ := rendezvous.NewEphemeralIdentity()
	route := manageipc.NewID()
	checks := 0
	s := trustedViewSignaling{id: id, key: host.Public, route: route, host: host.DeviceID, readOnly: true, guard: rendezvous.NewReplayGuard(),
		check: func() error { return nil }, reconnect: func() error { checks++; return nil }}
	formats := rendezvous.BuildControllerVideoOffer(baselineVideoCaps(), "auto", false, false)
	h := rendezvous.VideoHello{VideoHelloPayload: rendezvous.VideoHelloPayload{Video: true, ReadOnly: true, VideoV2: &formats}}
	intent := func(op string, v any) (rendezvous.Envelope, error) {
		return s.intent(manageipc.Command{Request: manageipc.Request{Operation: op}, Body: v})
	}
	reject := func(op string, v any) {
		t.Helper()
		e, err := intent(op, v)
		if err == nil || e.Sig != "" || e.To != "" {
			t.Fatal("worker signed an unapproved intent", op)
		}
	}
	reject("sign", []byte("arbitrary"))
	reject(rendezvous.KindHello, manageipc.HelloIntent{RouteID: manageipc.NewID(), Hello: h})
	control := h
	control.ReadOnly = false
	reject(rendezvous.KindHello, manageipc.HelloIntent{RouteID: route, Hello: control})
	reject(rendezvous.KindOffer, manageipc.SDPIntent{RouteID: route, SDP: "arbitrary"})
	hello := manageipc.HelloIntent{RouteID: route, Hello: h}
	before := checks
	sent, err := intent(rendezvous.KindHello, hello)
	if err != nil || sent.SessionID != route || sent.Epoch != 1 || sent.Attempt != 0 || checks != before+1 ||
		rendezvous.VerifyEnvelope(sent, id.Public, id.DeviceID, host.DeviceID, time.Now()) != nil {
		t.Fatal("grant not bound", err)
	}
	bad, _ := rendezvous.SignEnvelope(host, id.DeviceID, rendezvous.KindReady, route, 1, 0, rendezvous.VideoReadyPayload{ControlMode: "desktop"}, time.Now())
	if s.accept(sent, bad) {
		t.Fatal("read-only escalation accepted")
	}
	good, _ := rendezvous.SignEnvelope(host, id.DeviceID, rendezvous.KindReady, route, 1, 0, rendezvous.VideoReady{}, time.Now())
	if !s.accept(sent, good) || s.accept(sent, good) {
		t.Fatal("signed READY replay not fenced")
	}
	reject(rendezvous.KindInputPath, manageipc.PathIntent{RouteID: route, Path: PathIntent{Local: "10.0.0.1:111", Remote: "10.0.0.2:222"}})
	reject(rendezvous.KindBye, manageipc.ByeIntent{RouteID: route, Reason: "arbitrary"})
	s.reconnect = func() error { return errUpdateMaintenanceActive }
	s.epoch = 1
	reject(rendezvous.KindHello, hello)
	s.reconnect = func() error { return nil }
	retry, err := intent(rendezvous.KindHello, hello)
	if err != nil || retry.Epoch != 2 || retry.Attempt != videoBaselineAttempt {
		t.Fatal("baseline retry", err)
	}
	changed, _ := rendezvous.SignEnvelope(host, id.DeviceID, rendezvous.KindReady, route, 2, videoBaselineAttempt,
		rendezvous.VideoReady{VideoReadyPayload: rendezvous.VideoReadyPayload{Audio: true, VideoV2: selectVideo(&formats, baselineVideoCaps(), false, route)}}, time.Now())
	if s.accept(retry, changed) {
		t.Fatal("baseline retry expanded session scope")
	}
	s.check = func() error { return manageipc.ErrAccessDenied }
	reject(rendezvous.KindBye, manageipc.ByeIntent{RouteID: route, Reason: rendezvous.ByeLocalClose})
}

func maintenanceResident(t *testing.T, dir string) *residentRun {
	t.Helper()
	router := newSignalRouter(t.Context(), nil)
	router.dir = dir
	r := &residentRun{ctx: t.Context(), host: newHostDaemon(nil, nil, nil), router: router}
	if s, err := r.beginMaintenance(); err != nil || !s.Active {
		t.Fatal("begin maintenance", s, err)
	}
	return r
}

func checkMaintenanceGates(t *testing.T, r *residentRun, blocked bool) {
	t.Helper()
	if s := r.host.MaintenanceStatus(); s.Active != blocked {
		t.Fatalf("host maintenance = %+v, want blocked=%t", s, blocked)
	}
	_, release, err := r.router.openViewer(t.Context(), "peer")
	if release != nil {
		release()
	}
	if blocked && !errors.Is(err, errUpdateMaintenanceActive) || !blocked && err != nil {
		t.Fatalf("open viewer: %v, want blocked=%t", err, blocked)
	}
}

func TestMaintenanceOrphanAfterBridgeEOF(t *testing.T) {
	const key = "LANDREMOTE_TEST_MAINTENANCE_HELPER"
	if dir := os.Getenv(key); dir != "" {
		if _, err := acquireMaintenanceAdmissionLock(dir); err != nil {
			t.Fatal(err)
		}
		fmt.Println("locked")
		if _, err := bufio.NewReader(os.Stdin).ReadByte(); !errors.Is(err, io.EOF) {
			t.Fatal("expected bridge EOF", err)
		}
		os.Exit(0) // the kernel must release byte 1 without running any defers
	}
	for _, state := range []string{"draining", "drained", "failed"} {
		t.Run(state, func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMaintenanceOrphanAfterBridgeEOF$")
			cmd.Env = append(os.Environ(), key+"="+dir)
			bridge, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			ready, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				bridge.Close()
				if cmd.ProcessState == nil {
					cmd.Wait()
				}
			}()
			if line, err := bufio.NewReader(ready).ReadString('\n'); err != nil || line != "locked\n" {
				t.Fatal("helper lock failed", line, err)
			}
			synctest.Test(t, func(t *testing.T) {
				r := maintenanceResident(t, dir)
				id := r.host.MaintenanceStatus().ID
				switch state {
				case "drained":
					r.host.completeMaintenance(DisplayCleanupResult{}, nil, id)
				case "failed":
					r.host.completeMaintenance(DisplayCleanupResult{Pending: true}, nil, id)
				}
				synctest.Sleep(10 * time.Second)
				s := r.host.MaintenanceStatus()
				if s.State != state {
					t.Fatalf("lost %s while helper owns lock: %+v", state, s)
				}
				checkMaintenanceGates(t, r, true)
				bridge.Close()
				if err := cmd.Wait(); err != nil {
					t.Fatal(err)
				}
				synctest.Sleep(2 * time.Second)
				checkMaintenanceGates(t, r, false)
				if state == "failed" && (s.Error == "" || r.host.maintenance.Error != s.Error) {
					t.Fatal("orphan recovery erased the display failure")
				}
				if state == "draining" {
					r.host.completeMaintenance(DisplayCleanupResult{Pending: true}, nil, id)
					if r.host.maintenance.Error == "" || r.host.MaintenanceStatus().Active {
						t.Fatal("late restoration failure lost or gate reactivated")
					}
				}
				session, err := acquireSessionLease(dir)
				if err != nil {
					t.Fatal("lease still blocked", err)
				}
				session()
			})
		})
	}
}

func TestMaintenanceReopensSignedHelloWithoutRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		host, _ := rendezvous.NewEphemeralIdentity()
		peer, _ := rendezvous.NewEphemeralIdentity()
		store, _ := pairStores(t, host, peer)
		sig := newTestSignal()
		router := newSignalRouter(ctx, sig)
		router.dir = filepath.Dir(store.path)
		go router.Run(ctx)
		d := newHostDaemon(host, store, router.host)
		d.lanIP = testPrivateAddr(host, peer).String()
		d.probeDesktop = func() string { return hostOrdinaryDesktop }
		r := &residentRun{ctx: ctx, host: d, router: router}
		go d.Run(ctx, PairedVideoHostConfig{Source: "pattern", Policy: tempPolicy(t), PolicyPoll: time.Hour})
		defer func() { cancel(); <-d.done }()
		hello := func(epoch uint64, want string) {
			t.Helper()
			e, err := rendezvous.SignEnvelope(peer, host.DeviceID, rendezvous.KindHello, "orphan", epoch, 0,
				rendezvous.VideoHelloPayload{Video: true}, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			sig.in <- rendezvous.RelayMessage{From: peer.DeviceID, Envelope: e}
			for {
				reply := simAwait(t, ctx, sig.out).Envelope
				if reply.Kind == rendezvous.KindHostStatus {
					continue
				}
				if reply.Kind != want || reply.SessionID != e.SessionID || rendezvous.VerifyEnvelope(reply, host.Public, host.DeviceID, peer.DeviceID, time.Now()) != nil {
					t.Fatalf("HELLO %d got %s, want signed %s", epoch, reply.Kind, want)
				}
				return
			}
		}
		hello(1, rendezvous.KindReady)
		unlock, err := acquireMaintenanceAdmissionLock(router.dir)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		// A one-shot workbench connection is supposed to close after Begin.
		w := workbenchBackend{ctx: ctx, dial: func(context.Context) (workbenchConn, error) {
			client, server := net.Pipe()
			go func() {
				defer server.Close()
				serveWorkbenchConn(ctx, server, r, func() bool { return true })
			}()
			return client, nil
		}}
		if _, err := w.beginMaintenance(); err != nil {
			t.Fatal(err)
		}
		synctest.Sleep(2 * time.Second)
		hello(2, rendezvous.KindBye)
		unlock() // no Abort RPC or follow-up status request
		synctest.Sleep(1500 * time.Millisecond)
		if !d.Snapshot().Ready {
			t.Fatal("readiness did not refresh after the owner disappeared")
		}
		hello(3, rendezvous.KindReady)
	})
}

func TestMaintenanceHandoffAndProbeFailure(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	synctest.Test(t, func(t *testing.T) {
		if !isMaintenanceAdmissionActive(dir) {
			t.Fatal("missing directory reported idle")
		}
		r := maintenanceResident(t, dir)
		synctest.Sleep(2 * time.Second)
		checkMaintenanceGates(t, r, true) // missing directory is not proof of unlock
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		setup, err := acquireExclusiveSessionGuard(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer setup()
		synctest.Sleep(2 * time.Second)
		checkMaintenanceGates(t, r, true) // Setup still owns byte 0
		next, err := acquireMaintenanceAdmissionLock(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer next()
		setup()
		r.abortMaintenance()
		if _, err := r.beginMaintenance(); err != nil {
			t.Fatal(err)
		}
		synctest.Sleep(2 * time.Second)
		checkMaintenanceGates(t, r, true)
		next()
		synctest.Sleep(2 * time.Second)
		checkMaintenanceGates(t, r, false)
	})
}

func TestMaintenanceStaleProbeCannotClearNextBegin(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		session, err := acquireSessionLease(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer session()
		r := maintenanceResident(t, dir)
		first := r.maintenanceWatch
		firstID := r.host.MaintenanceStatus().ID
		// Model a probe waiting for router.mu while an abort and a fresh
		// request are processed. Its proof belongs only to the first Begin.
		release, err := winupdate.LockMaintenanceRecovery(dir)
		if err != nil {
			t.Fatal("shared lifetime lease blocked the probe", err)
		}
		defer release()
		if end, err := acquireMaintenanceAdmissionLock(dir); err == nil {
			end()
			t.Fatal("helper acquired admission during the transition")
		}
		r.abortMaintenance()
		if _, err := r.beginMaintenance(); err != nil {
			t.Fatal(err)
		}
		if first == nil || first == r.maintenanceWatch || firstID == "" || firstID == r.host.MaintenanceStatus().ID ||
			r.clearOrphanedMaintenance(first, firstID) != "" || r.clearOrphanedMaintenance(r.maintenanceWatch, firstID) != "" {
			t.Fatal("retired probe cleared the next gate")
		}
		checkMaintenanceGates(t, r, true)
		release()
		synctest.Sleep(2 * time.Second)
		checkMaintenanceGates(t, r, false)
		assertGuard(t, dir, sessionActive)
	})
}

func assertGuard(t *testing.T, dir string, want sessionActivity) {
	t.Helper()
	release, got := guardUpdate(dir)
	if release != nil {
		defer release()
	}
	if got != want || (release != nil) != (want == sessionIdle) {
		t.Fatalf("activity %d want %d", got, want)
	}
}

func TestSessionActivityGuard(t *testing.T) {
	dir := t.TempDir()
	assertGuard(t, dir, sessionIdle)
	first, err := acquireSessionLease(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer first()
	second, err := acquireSessionLease(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer second()
	if s := makeStatusSnapshot(nil, false); !s.Busy || s.ActiveSessions != 2 {
		t.Fatal(s)
	}
	assertGuard(t, dir, sessionActive)
	first()
	assertGuard(t, dir, sessionActive)
	second()
	release, got := guardUpdate(dir)
	if got != sessionIdle {
		t.Fatal(got)
	}
	defer release()
	if unlock, err := acquireSessionLease(dir); err == nil {
		unlock()
		t.Fatal("session admitted during apply")
	}
	release()
	assertGuard(t, filepath.Join(dir, "missing"), sessionUnknown)
}

func TestUpdateGuardMaintenanceDrainsSessions(t *testing.T) {
	checkMaintenanceDrainsSessions(t, t.TempDir())
}

func checkMaintenanceDrainsSessions(t *testing.T, dir string) {
	t.Helper()
	before := localSessions.Load()
	session, err := acquireSessionLease(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer session()
	if isMaintenanceAdmissionActive(dir) {
		t.Fatal("active session mistaken for maintenance")
	}
	endMaintenance, err := acquireMaintenanceAdmissionLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer endMaintenance()
	checkBlocked := func() {
		t.Helper()
		if !isMaintenanceAdmissionActive(dir) {
			t.Fatal("exclusive admission lock not detected")
		}
		unlock, err := acquireSessionLease(dir)
		if unlock != nil {
			unlock()
			t.Fatal("session admitted during maintenance")
		}
		if !errors.Is(err, errUpdateMaintenanceActive) {
			t.Fatal("expected maintenance error", err)
		}
	}
	checkBlocked()
	assertGuard(t, dir, sessionActive)
	session()
	session() // release is idempotent
	if got := localSessions.Load(); got != before {
		t.Fatalf("maintenance or probe leaked a session: got %d, want %d", got, before)
	}
	handoff, err := acquireExclusiveSessionGuard(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer handoff()
	checkBlocked() // byte 1 is checked before byte 0, even during handoff
	handoff()
	checkBlocked()
	endMaintenance()
	if isMaintenanceAdmissionActive(dir) {
		t.Fatal("maintenance still active after release")
	}
	session, err = acquireSessionLease(dir)
	if err != nil {
		t.Fatal(err)
	}
	session()
	assertGuard(t, dir, sessionIdle)
}

func TestUpdateGuardAdmissionIsTransient(t *testing.T) {
	checkAdmissionIsTransient(t, t.TempDir())
}

func checkAdmissionIsTransient(t *testing.T, dir string) {
	t.Helper()
	release, err := acquireSessionAdmission(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if isMaintenanceAdmissionActive(dir) {
		t.Fatal("shared admission lock mistaken for maintenance")
	}
	if end, err := acquireMaintenanceAdmissionLock(dir); err == nil {
		end()
		t.Fatal("maintenance started mid-admission")
	}
	release()
	handoff, err := acquireExclusiveSessionGuard(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer handoff()
	if unlock, err := acquireSessionLease(dir); err == nil {
		unlock()
		t.Fatal("admitted during handoff")
	} else if !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		t.Fatal("expected byte 0 conflict", err)
	}
	end, err := acquireMaintenanceAdmissionLock(dir)
	if err != nil {
		t.Fatal("failed lease leaked admission lock", err)
	}
	end()
}

func TestUpdateGuardBlocksStandalonePairedView(t *testing.T) {
	if !winmedia.Available {
		t.Skip("paired-view requires native media")
	}
	dir := t.TempDir()
	end, err := acquireMaintenanceAdmissionLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	args := []string{"--state-dir", dir, "--signal", "wss://localhost"}
	if err := pairedViewCommand(t.Context(), args, io.Discard); !errors.Is(err, errUpdateMaintenanceActive) {
		t.Fatal("paired-view bypassed maintenance", err)
	}
	assertGuard(t, dir, sessionIdle)
}

func TestSessionLeaseProcessExit(t *testing.T) {
	const key = "LANDREMOTE_TEST_LEASE_DIRECTORY"
	if dir := os.Getenv(key); dir != "" {
		if _, err := acquireSessionLease(dir); err != nil {
			t.Fatal(err)
		}
		fmt.Println("locked")
		bufio.NewReader(os.Stdin).ReadByte()
		if _, err := acquireSessionLease(dir); !errors.Is(err, errUpdateMaintenanceActive) {
			t.Fatal("parent maintenance did not block a second child lease", err)
		}
		os.Exit(0) // no unlock, just like a process crash
	}
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSessionLeaseProcessExit$")
	cmd.Env = append(os.Environ(), key+"="+dir)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stdin.Close()
		if cmd.ProcessState == nil {
			cmd.Wait()
		}
	}()
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || line != "locked\n" {
		t.Fatal("child lock failed", err)
	}
	end, err := acquireMaintenanceAdmissionLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	assertGuard(t, dir, sessionActive)
	stdin.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	assertGuard(t, dir, sessionIdle)
}

func TestGuardDuringInstallerLaunch(t *testing.T) {
	u := testUpdater(t)
	u.status.State = "ready"
	u.verifiedPath = filepath.Join(u.tempDir, setupName)
	u.expected = sha256.Sum256([]byte(setupBody))
	if err := os.WriteFile(u.verifiedPath, []byte(setupBody), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(u.path)
	b := desktopBridge{dir: dir, updater: u, residentActive: func() sessionActivity { return sessionIdle }}
	u.launch = func(path string) error {
		if release, err := acquireSessionLease(dir); err == nil {
			release()
			t.Error("session admitted before installer launch returned")
		}
		if os.WriteFile(path, []byte("replacement"), 0600) == nil {
			t.Error("installer writable during launch")
		}
		return errInstallCancelled
	}
	if err := b.applyUpdate(); err != errInstallCancelled {
		t.Fatal(err)
	}
	assertGuard(t, dir, sessionIdle)
}

func TestUpdateChecksBothRoles(t *testing.T) {
	u := testUpdater(t)
	u.status.State = "ready"
	u.verifiedPath = filepath.Join(u.tempDir, setupName)
	u.expected = sha256.Sum256([]byte(setupBody))
	if err := os.WriteFile(u.verifiedPath, []byte(setupBody), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(u.path)
	state := sessionIdle
	launches := 0
	b := desktopBridge{dir: dir, updater: u, model: &trayModel{viewer: &localViewer{}}, residentActive: func() sessionActivity {
		assertGuard(t, dir, sessionActive)
		return state
	}}
	defer b.Close()
	u.launch = func(string) error { launches++; assertGuard(t, dir, sessionActive); return nil }
	if b.applyUpdate() == nil {
		t.Fatal("viewer admitted update")
	}
	b.model.viewer = nil
	for _, state = range []sessionActivity{sessionActive, sessionUnknown, sessionPipeDenied} {
		if b.applyUpdate() == nil || launches != 0 {
			t.Fatal("external activity ignored", state)
		}
		assertGuard(t, dir, sessionIdle)
	}
	state = sessionIdle
	if err := b.applyUpdate(); err != nil || launches != 1 {
		t.Fatal("idle roles", err)
	}
	assertGuard(t, dir, sessionActive)
	b.Close()
	assertGuard(t, dir, sessionIdle)
}

func TestManagedUpdateGuardAndHandoff(t *testing.T) {
	u := testUpdater(t)
	u.status.State = "ready"
	u.verifiedPath = filepath.Join(u.tempDir, setupName)
	u.expected = sha256.Sum256([]byte(setupBody))
	if err := os.WriteFile(u.verifiedPath, []byte(setupBody), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(u.path)
	queries, launches := 0, 0
	dialErr := error(windows.ERROR_ACCESS_DENIED)
	b := desktopBridge{dir: dir, updater: u, residentActive: func() sessionActivity {
		queries++
		return residentActivityWith(t.Context(), dir, func(context.Context, string) (net.Conn, error) {
			return nil, fmt.Errorf("dial: %w", dialErr)
		})
	}}
	defer b.Close()
	b.dir = filepath.Join(dir, "missing")
	if b.applyUpdate() == nil || queries != 0 {
		t.Fatal("missing lock file parent allowed update")
	}
	b.dir = dir
	unlock, err := acquireSessionLease(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if b.applyUpdate() == nil || queries != 0 {
		t.Fatal("active lease allowed update")
	}
	unlock()
	dialErr = windows.ERROR_BROKEN_PIPE
	if b.applyUpdate() == nil {
		t.Fatal("unexpected pipe failure allowed update")
	}
	assertGuard(t, dir, sessionIdle)
	dialErr = windows.ERROR_ACCESS_DENIED
	u.launch = func(string) error {
		launches++
		if launches == 1 {
			return errors.New("failed")
		}
		return nil
	}
	if b.applyUpdate() == nil || launches != 1 {
		t.Fatal("expected launch error")
	}
	assertGuard(t, dir, sessionIdle)
	if r := b.handle(t.Context(), desktopRequest{Op: "apply-update"}); r.Code != "update_launching" || launches != 2 {
		t.Fatal(r)
	}
	assertGuard(t, dir, sessionActive)
	b.Close()
	assertGuard(t, dir, sessionIdle)
}
