package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
)

func TestUpdateMaintenanceGenerationRejectsLateRecovery(t *testing.T) {
	for _, duringDisconnect := range []bool{false, true} {
		d := newHostDaemon(nil, nil, nil)
		if duringDisconnect {
			d.startRecovery(false)
		}
		a, b := newMaintenanceID(), newMaintenanceID()
		s, err := d.BeginMaintenance("update_maintenance", a)
		if err != nil || s.ID != a || s.State != "draining" {
			t.Fatal(s, err)
		}
		if got, err := d.BeginMaintenance("update_maintenance", a); err != nil || got != s {
			t.Fatal("repeat of active round", got, err)
		}
		if _, err := d.BeginMaintenance("update_maintenance", b); !errors.Is(err, errMaintenanceBusy) {
			t.Fatal("admitted overlapping maintenance", err)
		}
		if !duringDisconnect && !d.startRecovery(true) {
			t.Fatal("display cleanup was not claimed")
		}
		if got := d.AbortMaintenance(b); got != s {
			t.Fatal("stale abort changed active round", got)
		}
		d.AbortMaintenance(a)
		if _, err := d.BeginMaintenance("update_maintenance", b); !errors.Is(err, errMaintenanceBusy) {
			t.Fatal("admitted before physical restoration finished", err)
		}
		completed := d.finishRecovery()
		if completed != a {
			t.Fatal("lost the cleanup generation")
		}
		s, err = d.BeginMaintenance("update_maintenance", b)
		if err != nil || s.ID != b {
			t.Fatal(s, err)
		}
		d.completeMaintenance(DisplayCleanupResult{}, nil, completed)
		d.completeMaintenance(DisplayCleanupResult{Pending: true}, errAgentExit, completed)
		d.completeMaintenance(DisplayCleanupResult{}, nil)
		if got := d.MaintenanceStatus(); got != s {
			t.Fatal("stale or unbound completion changed the next round", got)
		}
		d.completeMaintenance(DisplayCleanupResult{}, nil, b)
		got := d.MaintenanceStatus()
		if got.State != "drained" || !got.LeaseReleased || !got.DisplayRestored {
			t.Fatal("current round failed to complete", got)
		}
	}
}

func TestUpdateMaintenanceGenerationOrphanAndActivity(t *testing.T) {
	ctx := t.Context()
	d := newHostDaemon(nil, nil, nil)
	r := &residentRun{host: d, router: newSignalRouter(ctx, nil)}
	m := initTrayModel(ctx, residentOptions{}, nil, nil)
	defer m.cancel()
	m.r = r
	var wakes atomic.Int32
	m.setActivityWake(func() { wakes.Add(1) })
	read := func() SessionActivitySnapshot {
		t.Helper()
		_, a, err := m.maintenanceSnapshotV2(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	idle := read()
	if !validMaintenanceID(idle.ModelID) || !validMaintenanceID(idle.WorkerID) || idle.ModelID == idle.WorkerID {
		t.Fatal("missing instance identities", idle)
	}
	var release func()
	if err := d.reserveInbound(t.TempDir(), &release); err != nil {
		t.Fatal(err)
	}
	defer release()
	reserved := read()
	d.setInboundState("connected")
	connected := read()
	d.setInboundState("connected")
	if !reserved.Busy || reserved.ActivityRevision <= idle.ActivityRevision ||
		connected.ActivityRevision <= reserved.ActivityRevision || read() != connected {
		t.Fatal("reservation, acceptance or unchanged media state", reserved, connected)
	}
	d.setInboundState("reconnecting")
	reconnect := read()
	d.setInboundState("reconnecting")
	replacement := read()
	if reconnect.AdmissionRevision <= connected.AdmissionRevision || replacement.AdmissionRevision <= reconnect.AdmissionRevision {
		t.Fatal("lost reconnect generation", reconnect, replacement)
	}
	release()
	d.setInboundState("")
	closed := read()
	if closed.SessionBusy || closed.AdmissionRevision != replacement.AdmissionRevision || closed.ActivityRevision <= replacement.ActivityRevision {
		t.Fatal("close was confused with a replacement", closed)
	}
	_, stop, err := r.router.openViewer(ctx, "private-peer")
	if err != nil {
		t.Fatal(err)
	}
	routed := read()
	stop()
	final := read()
	if !routed.SessionBusy || routed.AdmissionRevision <= closed.AdmissionRevision ||
		final.ActivityRevision <= routed.ActivityRevision || final.AdmissionRevision != routed.AdmissionRevision ||
		wakes.Load() != int32(final.ActivityRevision) {
		t.Fatal("route acquire/release not observed", routed, final, wakes.Load())
	}
	id := newMaintenanceID()
	if _, err := m.beginMaintenanceV2(ctx, id, closed); !errors.Is(err, errActivityChanged) || d.MaintenanceStatus().Active {
		t.Fatal("stale begin acquired maintenance", err)
	}
	if _, err := m.beginMaintenanceV2(ctx, id, final); err != nil {
		t.Fatal(err)
	}
	watch := make(chan struct{})
	r.maintenanceWatch = watch
	if state := r.clearOrphanedMaintenance(watch, newMaintenanceID()); state != "" || !d.MaintenanceStatus().Active {
		t.Fatal("orphan watch released the wrong generation", state)
	}
	if s := m.abortMaintenanceV2(ctx, id); s.State != "idle" {
		t.Fatal(s)
	}
}

type lostAbortBackend struct{ *residentRun }

func (w *lostAbortBackend) abortMaintenanceV2(context.Context, string) MaintenanceStatus {
	return maintenanceUnavailable(errMaintenanceOwner)
}

func TestUpdateMaintenanceFailedPrecommitAbortReconcilesIdleRound(t *testing.T) {
	ctx := t.Context()
	d := newHostDaemon(nil, nil, nil)
	r := &residentRun{host: d, router: newSignalRouter(ctx, nil)}
	m := initTrayModel(ctx, residentOptions{}, nil, &lostAbortBackend{r})
	defer m.cancel()
	b := &desktopBridge{model: m}
	_, a, err := m.maintenanceSnapshotV2(ctx)
	if err != nil {
		t.Fatal(err)
	}
	id := newMaintenanceID()
	if _, err := m.beginMaintenanceV2(ctx, id, a); err != nil {
		t.Fatal(err)
	}
	round := &installRound{maintenanceID: id, domains: []installDomain{{model: m}}}
	if round.abort() {
		t.Fatal("lost abort treated as confirmed")
	}
	b.reconcileAbortedMaintenance(ctx)
	if !m.maintenance || m.abortPendingID != id || m.maintenanceID != id {
		t.Fatal("prematurely released a live reservation")
	}
	watch := make(chan struct{})
	r.maintenanceWatch = watch
	if r.clearOrphanedMaintenance(watch, id) == "" {
		t.Fatal("resident failed to recover abandoned round")
	}
	next := newMaintenanceID()
	if _, err := d.BeginMaintenance("update_maintenance", next); err != nil {
		t.Fatal(err)
	}
	b.reconcileAbortedMaintenance(ctx)
	if !m.maintenance || m.maintenanceID != id || d.MaintenanceStatus().ID != next {
		t.Fatal("different active round was disturbed")
	}
	d.AbortMaintenance(next)
	b.reconcileAbortedMaintenance(ctx)
	if m.maintenance || m.maintenanceID != "" || m.abortPendingID != "" {
		t.Fatal("confirmed idle worker left local admission blocked")
	}
	_, a, err = m.maintenanceSnapshotV2(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.beginMaintenanceV2(ctx, newMaintenanceID(), a); err != nil {
		t.Fatal("subsequent update remained blocked", err)
	}
}

func TestUpdateMaintenanceUnconfiguredModelRound(t *testing.T) {
	ctx := t.Context()
	m := initTrayModel(ctx, residentOptions{}, nil, nil)
	defer m.close()
	s, a, err := m.maintenanceSnapshotV2(ctx)
	if err != nil || s.State != "idle" || a.WorkerID != "" || a.ModelID == "" {
		t.Fatal(s, a, err)
	}
	id := newMaintenanceID()
	s, err = m.beginMaintenanceV2(ctx, id, a)
	if err != nil || !s.Active || s.ID != id || !s.LeaseReleased || !s.DisplayRestored {
		t.Fatal(s, err)
	}
	if m.abortMaintenanceV2(ctx, newMaintenanceID()).State == "idle" || !m.maintenance {
		t.Fatal("old abort cleared model gate")
	}
	if m.abortMaintenanceV2(ctx, id).State != "idle" || m.maintenance {
		t.Fatal("matching abort did not release gate")
	}
}

func TestUpdateMaintenanceIPCProjectionAndLegacyWorker(t *testing.T) {
	ctx := t.Context()
	d := newHostDaemon(nil, nil, nil)
	d.status.ActivePeer, d.status.LANIP = "private-peer", "192.168.1.13"
	r := &residentRun{host: d}
	call := func(op string) string {
		t.Helper()
		c, server := net.Pipe()
		defer c.Close()
		go func() {
			defer server.Close()
			serveWorkbenchConn(ctx, server, r, func() bool { return true })
		}()
		if err := writeWorkbench(c, workbenchRequest{Version: 1, Op: op}); err != nil {
			t.Fatal(err)
		}
		var raw json.RawMessage
		if err := readWorkbench(c, &raw, 4096); err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	raw := call("maintenance-status-v2")
	for _, key := range []string{"WorkerID", "MaintenanceID", "ActivityRevision", "AdmissionRevision", "InboundState", "OutboundState", "Busy", "SessionBusy", "ActiveSessions", "SuperScreenActive"} {
		if !strings.Contains(raw, `"`+key+`":`) {
			t.Fatal("missing v2 field", key, raw)
		}
	}
	for _, forbidden := range []string{"Peers", "DeviceID", "private-peer", "192.168."} {
		if strings.Contains(raw, forbidden) {
			t.Fatal("v2 exposed private fields", raw)
		}
	}
	if raw := call("begin-maintenance"); strings.Contains(raw, `"ID"`) || strings.Contains(raw, "WorkerID") {
		t.Fatal("extended the legacy wire layout", raw)
	}
	call("abort-maintenance")
	requests := make(chan string, 3)
	w := &workbenchBackend{dial: func(context.Context) (workbenchConn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			var q workbenchRequest
			if readWorkbench(server, &q, 1024) == nil {
				requests <- q.Op
				_ = writeWorkbench(server, workbenchReply{Version: 1, Code: "ok", Maintenance: &MaintenanceStatus{State: "idle"}})
			}
		}()
		return client, nil
	}}
	if _, _, err := w.maintenanceStatusV2(ctx); err == nil || <-requests != "maintenance-status-v2" || len(requests) != 0 {
		t.Fatal("accepted a legacy response or retried without v2", err)
	}
}
