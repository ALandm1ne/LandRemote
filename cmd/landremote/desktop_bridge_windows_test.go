//go:build windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func TestDesktopBridgeViewerSurvivesSnapshotFailure(t *testing.T) {
	for _, end := range []string{"identity change", "route EOF", "local stop"} {
		t.Run(end, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			f := newWorkbenchFixture(t)
			stop := f.listen(t, testPipeUser)
			b := newServiceBridge(ctx, residentOptions{dir: f.dir}, f.dial)
			defer b.Close()
			b.serviceStatus = func() (bool, bool) { return true, true }
			b.model.qtViewers = false
			started := make(chan context.Context, 1)
			b.model.runController = func(ctx context.Context, cfg PairedVideoControllerConfig) error {
				cfg.OnViewerWindow(func(context.Context) bool { return true })
				cfg.OnConnected(1, videoPath{}, "")
				started <- ctx
				<-ctx.Done()
				return nil
			}
			call := func(op string) desktopReply {
				return b.handle(ctx, desktopRequest{Op: op, DeviceID: f.peer.DeviceID})
			}
			if r := call("start"); !r.OK {
				t.Fatal(r.Code)
			}
			viewCtx := simAwait(t, ctx, started)
			b.model.mu.Lock()
			viewer := b.model.viewer
			b.model.mu.Unlock()
			// The signaling route is already open on its own live pipe.
			timeout := func(context.Context) (workbenchConn, error) { return nil, context.DeadlineExceeded }
			b.worker.dial = timeout
			checkStale := func(r desktopReply) {
				t.Helper()
				if r.OK || !r.ControllerAvailable || r.HostObservable || r.HostManageable || r.CanDisconnect ||
					r.ControlPolicy != "unavailable" || len(r.Devices) != 0 || b.worker.latest != nil || viewCtx.Err() != nil {
					t.Fatalf("failed RPC closed viewer or retained readiness: %+v, viewer=%v", r, viewCtx.Err())
				}
			}
			checkStale(call("snapshot"))
			checkStale(call("start"))
			// The snapshot can also succeed and the following host command fail.
			b.worker.dial = func(ctx context.Context) (workbenchConn, error) {
				b.worker.dial = timeout
				return f.dial(ctx)
			}
			checkStale(call("disconnect"))
			b.worker.dial = f.dial
			if r := call("snapshot"); !r.OK || !r.HostObservable || len(r.Devices) != 1 ||
				r.Devices[0].Phase != "connected" || viewCtx.Err() != nil {
				t.Fatal("same identity did not restore the existing viewer", r.Code)
			}
			switch end {
			case "identity change":
				b.worker.dial = func(context.Context) (workbenchConn, error) {
					client, server := net.Pipe()
					go func() {
						defer server.Close()
						var q workbenchRequest
						if readWorkbench(server, &q, 1024) == nil {
							_ = writeWorkbench(server, workbenchReply{Version: 1, Code: "ok",
								workbenchSnapshot: workbenchSnapshot{DeviceID: f.peer.DeviceID, Host: "other", Peers: []PeerStatus{}}})
						}
					}()
					return client, nil
				}
				if r := call("snapshot"); r.ControllerAvailable || r.OK || viewCtx.Err() == nil {
					t.Fatal("viewer outlived its pinned worker identity")
				}
			case "route EOF":
				stop()
			case "local stop":
				b.worker.dial = timeout
				if r := call("stop-viewer"); !r.OK {
					t.Fatal("stale snapshot blocked stop", r.Code)
				}
			}
			simAwait(t, ctx, viewer.done)
			f.waitReleased(t)
		})
	}
}

func TestDesktopBridgeOwnsOnlyItsResident(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	o := residentOptions{dir: t.TempDir(), signal: "invalid"}
	o.policy = policyForStateDir(o.dir)
	run := func(lines string) []desktopReply {
		t.Helper()
		var out bytes.Buffer
		if err := runDesktopBridge(ctx, o, io.NopCloser(strings.NewReader(lines)), &out); err != nil {
			t.Fatal(err)
		}
		d := json.NewDecoder(&out)
		var rows []desktopReply
		for {
			var r desktopReply
			if err := d.Decode(&r); err == io.EOF {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			rows = append(rows, r)
		}
		return rows
	}
	const snap = "{\"v\":1,\"op\":\"snapshot\"}\n"
	const quit = "{\"v\":1,\"op\":\"quit\"}\n"
	const set = "{\"v\":1,\"op\":\"set-close\",\"mode\":\"exit\"}\n"
	const revoke = "{\"v\":1,\"op\":\"set-control\",\"mode\":\"read-only\"}\n"
	release, busy, err := residentLock(o.dir, false)
	if err != nil || busy {
		t.Fatal(err)
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	deny := run(snap + set + revoke + quit)
	if len(deny) != 4 || deny[0].Mode != "resident-in-use" || deny[0].ControllerAvailable || deny[0].HostObservable || deny[0].HostManageable || deny[0].Code != "resident-in-use" || deny[1].OK || deny[2].OK || deny[2].ControlPolicy != "unavailable" || o.policy.check() != nil {
		t.Fatal(deny)
	}
	if got, err := managerCloseSetting(o.dir); err != nil || got != hideManager {
		t.Fatal("second instance changed preference")
	}
	prefs := run(`{"v":1,"op":"set-theme-mode","mode":"dark"}
{"v":1,"op":"set-close-mode","mode":"exit"}
{"v":1,"op":"set-close-mode","mode":"ask"}
` + snap)
	if len(prefs) != 4 || prefs[1].CloseMode != "exit" || !prefs[1].CloseModeConfigured ||
		prefs[3].Code != "resident-in-use" || prefs[3].CloseMode != "hide" || prefs[3].CloseModeConfigured || prefs[3].ThemeMode != "dark" {
		t.Fatal(prefs)
	}
	if free, already, _ := residentLock(o.dir, false); !already {
		if free != nil {
			free()
		}
		t.Fatal("other lease was stolen")
	}
	release()
	release = nil
	r := run(snap + set + revoke)
	if len(r) != 3 || r[0].Mode != "resident" || !r[0].ControllerAvailable || !r[0].HostObservable || !r[0].HostManageable || r[0].CloseMode != "hide" || r[1].CloseMode != "exit" || r[0].Devices == nil ||
		r[0].ThemeMode != "dark" || r[0].CloseModeConfigured || !r[1].CloseModeConfigured ||
		r[2].OK || r[2].ControlPolicy != "unavailable" || o.policy.check() != nil {
		t.Fatal(r)
	}
	r = run(snap + quit)
	if len(r) != 2 || r[0].CloseMode != "exit" || !r[1].OK {
		t.Fatal("EOF orphaned or lost settings", r)
	}
}
