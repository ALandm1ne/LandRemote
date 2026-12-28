package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"landremote/internal/rendezvous"
)

func pairBridgeFixture(t *testing.T, o residentOptions) *desktopBridge {
	t.Helper()
	o.dir = t.TempDir()
	id, err := rendezvous.LoadOrCreateIdentity(o.dir)
	if err != nil {
		t.Fatal(err)
	}
	m := initTrayModel(t.Context(), o, id, nil)
	m.qtViewers = true
	b := &desktopBridge{model: m, dir: o.dir}
	t.Cleanup(func() { b.Close(); m.close() })
	return b
}

func pairRPC(t *testing.T, b *desktopBridge, op string, params map[string]any) desktopReply {
	t.Helper()
	if params == nil {
		params = map[string]any{}
	}
	params["v"], params["op"] = 1, op
	data, _ := json.Marshal(params)
	q, ok := parseDesktopRequest(data)
	if !ok {
		t.Fatalf("rejected %s", op)
	}
	return b.handle(t.Context(), q)
}

func pairPhase(t *testing.T, b *desktopBridge, phase string) desktopReply {
	t.Helper()
	until := time.Now().Add(6 * time.Second)
	for time.Now().Before(until) {
		r := pairRPC(t, b, "snapshot", nil)
		if r.PairState.Phase == phase {
			return r
		}
		if r.PairState.Phase == "failed" {
			t.Fatal(r.PairState.Error)
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("never reached %s", phase)
	return desktopReply{}
}

func TestDesktopPairBothTransports(t *testing.T) {
	t.Setenv("LANDREMOTE_SIGNAL_URL", "")
	for _, transport := range []string{"direct", "signal_server"} {
		t.Run(transport, func(t *testing.T) {
			var o residentOptions
			hostParams := map[string]any{"transport": transport, "role": "host", "label": "Studio"}
			ctrlParams := map[string]any{"transport": transport, "role": "controller", "label": "Laptop"}
			if transport == "signal_server" {
				url, pin, _, closeServer := startLocalRendezvous(t, "pair-fixture")
				t.Cleanup(closeServer)
				t.Setenv("LANDREMOTE_SIGNAL_TOKEN", "pair-fixture")
				o.signal, o.pin = url, pin
			} else {
				ln, err := net.Listen("tcp", "localhost:0")
				if err != nil {
					t.Fatal(err)
				}
				port := ln.Addr().(*net.TCPAddr).Port
				ln.Close()
				hostParams["listenPort"] = port
				ctrlParams["directAddr"] = fmt.Sprintf("localhost:%d", port)
			}
			host, ctrl := pairBridgeFixture(t, o), pairBridgeFixture(t, o)
			if r := pairRPC(t, host, "start-pair", hostParams); !r.OK {
				t.Fatal(r.Message)
			}
			h := pairPhase(t, host, "waiting")
			if h.PairState.Code == "" || strings.Contains(h.Message, h.PairState.Code) || h.PairState.ExpiresInSec <= 0 ||
				h.PairState.CanPairServer != (transport == "signal_server") {
				t.Fatal("invalid waiting state")
			}
			if _, err := acquireSessionLease(host.dir); err == nil {
				t.Fatal("viewer admitted during pairing")
			}
			ctrlParams["code"] = h.PairState.Code
			if r := pairRPC(t, ctrl, "start-pair", ctrlParams); !r.OK {
				t.Fatal(r.Message)
			}
			c := pairPhase(t, ctrl, "paired")
			h = pairPhase(t, host, "paired")
			if c.PairState.SAS != h.PairState.SAS || len(c.PairState.SAS) != 6 || h.PairState.Code != "" || h.PairState.Active || h.PairState.PeerName != "Laptop" ||
				len(c.Devices) != 1 || c.Devices[0].Name != "Studio" || c.Devices[0].DeviceID != host.model.id.DeviceID {
				t.Fatal("wrong pair result or device list")
			}
			if _, _, err := openPeerStore(host.dir).CheckAllowed(ctrl.model.id.DeviceID); err != nil {
				t.Fatal(err)
			}
			if s := pairRPC(t, ctrl, "reset-pair", nil).PairState; s.Phase != "idle" || s.SAS != "" {
				t.Fatal("stale SAS")
			}
		})
	}
}

func TestDesktopPairAdmissionCancel(t *testing.T) {
	t.Setenv("LANDREMOTE_SIGNAL_URL", "")
	b := pairBridgeFixture(t, residentOptions{})
	start := func() desktopReply {
		return pairRPC(t, b, "start-pair", map[string]any{"role": "host", "transport": "direct"})
	}
	release, err := acquireSessionLease(b.dir)
	if err != nil {
		t.Fatal(err)
	}
	if r := start(); r.OK || r.PairState.Phase != "failed" {
		t.Fatal("accepted active session")
	}
	release()
	b.model.viewer = &localViewer{}
	if r := start(); r.OK || r.PairState.Phase != "failed" {
		t.Fatal("accepted viewer")
	}
	b.model.viewer = nil
	if r := start(); !r.OK {
		t.Fatal(r.Message)
	}
	pairPhase(t, b, "waiting")
	if start().OK {
		t.Fatal("accepted second pair")
	}
	if r := pairRPC(t, b, "cancel-pair", nil); !r.OK || r.PairState.Code != "" {
		t.Fatal("cancel")
	}
	pairPhase(t, b, "cancelled")
	if r := pairRPC(t, b, "reset-pair", nil); r.PairState.Phase != "idle" {
		t.Fatal("reset")
	}
	if records, err := openPeerStore(b.dir).List(); err != nil || len(records) != 0 {
		t.Fatal("unexpected persistence")
	}
}

func TestDesktopPairLiveWorker(t *testing.T) {
	dir := t.TempDir()
	id, err := rendezvous.LoadOrCreateIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	var busy, refreshed atomic.Bool
	busy.Store(true)
	dial := func(context.Context) (workbenchConn, error) {
		local, remote := net.Pipe()
		go func() {
			defer remote.Close()
			var req workbenchRequest
			if readWorkbench(remote, &req, 1024) != nil {
				return
			}
			if req.Op == "refresh" {
				refreshed.Store(true)
			} else if req.Op != "snapshot" {
				t.Errorf("unexpected worker operation %s", req.Op)
				return
			}
			s := workbenchSnapshot{Host: "在线", DeviceID: id.DeviceID, Peers: []PeerStatus{}, Busy: busy.Load()}
			_ = writeWorkbench(remote, workbenchReply{Version: 1, Code: "ok", workbenchSnapshot: s})
		}()
		return local, nil
	}
	b := newServiceBridge(t.Context(), residentOptions{dir: dir}, dial)
	defer b.Close()
	if r := pairRPC(t, b, "start-pair", map[string]any{"role": "host", "transport": "direct"}); r.OK || !r.CanDisconnect {
		t.Fatal("busy worker must retain control")
	}
	busy.Store(false)
	host, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	params := make(chan map[string]any, 1)
	done := make(chan error, 1)
	go func() {
		_, err := rendezvous.RunDirectPairHost(t.Context(), rendezvous.DirectPairHostConfig{Identity: host, ListenAddr: "localhost:0",
			OnListening: func(addr net.Addr, code string) {
				params <- map[string]any{"role": "controller", "transport": "direct", "directAddr": addr.String(), "code": code}
			}})
		done <- err
	}()
	select {
	case q := <-params:
		if r := pairRPC(t, b, "start-pair", q); !r.OK {
			t.Fatal(r.Message)
		}
	case err := <-done:
		t.Fatal(err)
	case <-time.After(3 * time.Second):
		t.Fatal("listener unavailable")
	}
	got := pairPhase(t, b, "paired")
	if !got.PairState.ServiceManaged || got.PairState.PeerID != rendezvous.ShortID(host.DeviceID) {
		t.Fatal("wrong managed identity")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	b.model.workers.Wait()
	if !refreshed.Load() {
		t.Fatal("missing worker refresh")
	}
	if _, _, err := openPeerStore(dir).CheckAllowed(host.DeviceID); err != nil {
		t.Fatal(err)
	}
}

func TestDesktopPairServiceNoSignal(t *testing.T) {
	t.Setenv("LANDREMOTE_SIGNAL_URL", "")
	dir := t.TempDir()
	if _, err := rendezvous.LoadOrCreateIdentity(dir); err != nil {
		t.Fatal(err)
	}
	b := newServiceBridge(t.Context(), residentOptions{dir: dir}, func(context.Context) (workbenchConn, error) { return nil, errWorkbench })
	defer b.Close()
	s := pairRPC(t, b, "snapshot", nil).PairState
	if !s.ServiceManaged || s.CanPairServer || !s.CanPairDirect || s.Notice == "" {
		t.Fatal("capabilities")
	}
	if r := pairRPC(t, b, "start-pair", map[string]any{"role": "host", "transport": "signal_server"}); r.OK || r.PairState.Error != servicePairNotice {
		t.Fatal("attempted service WSS takeover")
	}
	if r := pairRPC(t, b, "start-pair", map[string]any{"role": "host", "transport": "direct"}); !r.OK {
		t.Fatal(r.Message)
	}
	pairPhase(t, b, "waiting")
	pairRPC(t, b, "cancel-pair", nil)
	pairPhase(t, b, "cancelled")
	if !pairRPC(t, b, "reset-pair", nil).OK {
		t.Fatal("offline reset failed")
	}
}

func TestDesktopPairValidation(t *testing.T) {
	for _, addr := range []string{"", `,"directAddr":""`, `,"directAddr":"studio.local:19443"`, `,"directAddr":"[fd00::1]:19443"`} {
		line := `{"v":1,"op":"start-pair","role":"controller","transport":"direct","code":"ABCDEFGHJKLMNPQR"` + addr + "}"
		if _, ok := parseDesktopRequest([]byte(line)); !ok {
			t.Errorf("rejected direct pairing address %q", addr)
		}
	}
	for _, s := range []string{
		`{"v":2,"op":"reset-pair"}`, `{"v":1,"op":"cancel-pair","label":""}`,
		`{"v":1,"op":"start-pair","role":"host","transport":"direct","listenPort":65536}`,
		`{"v":1,"op":"start-pair","role":"host","transport":"direct","listenPort":null}`,
		`{"v":1,"op":"start-pair","role":"host","transport":"direct","role":"host"}`,
		`{"v":1,"op":"start-pair","role":"host","transport":"signal_server","listenPort":1}`,
		`{"v":1,"op":"start-pair","role":"controller","transport":"signal_server","code":"bad"}`,
		`{"v":1,"op":"start-pair","role":"controller","transport":"direct","code":"ABCDEFGHJKLMNPQR","directAddr":"tcp://example.invalid:443"}`,
		`{"v":1,"op":"start-pair","role":"other","transport":"direct"}`,
		`{"v":1,"op":"start-pair","role":"host","transport":"direct","secret":""}`,
	} {
		if _, ok := parseDesktopRequest([]byte(s)); ok {
			t.Errorf("accepted %s", s)
		}
	}
}

func TestPairCLIDirect(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	host, ctrl := t.TempDir(), t.TempDir()
	reader, writer := io.Pipe()
	defer reader.Close()
	done := make(chan error, 1)
	go func() {
		err := pairCommand(ctx, []string{"--role", "host", "--state-dir", host, "--direct-listen", "localhost:0"}, writer)
		writer.Close()
		done <- err
	}()
	lines := bufio.NewScanner(reader)
	if !lines.Scan() {
		t.Fatal("missing generated code")
	}
	_, code, ok := strings.Cut(lines.Text(), "): ")
	if !ok || !lines.Scan() {
		t.Fatal("missing listener")
	}
	fields := strings.Fields(lines.Text())
	if len(fields) < 3 {
		t.Fatal("missing address")
	}
	var out bytes.Buffer
	err := pairCommand(ctx, []string{"--role", "controller", "--state-dir", ctrl, "--direct-addr", strings.TrimSuffix(fields[2], "."), "--code", code}, &out)
	if err != nil {
		t.Fatal(err)
	}
	if !lines.Scan() {
		t.Fatal("no host result")
	}
	_, sas, ok := strings.Cut(lines.Text(), "sas=")
	if !ok || len(sas) != 6 || !strings.Contains(out.String(), "sas="+sas) {
		t.Fatal("CLI SAS mismatch")
	}
	for lines.Scan() {
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
