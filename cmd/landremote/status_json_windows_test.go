package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Microsoft/go-winio"
	"landremote/internal/rendezvous"
)

// Both invocations use the same temporary controller/host pair and loopback
// WSS. Only the resident owns a socket in the second case; the CLI is given
// an unusable signal URL. No tray window, capture, input or saved identities.
func TestStatusJSONLoopback(t *testing.T) {
	token, err := rendezvous.RandomHex(16)
	if err != nil {
		t.Fatal(err)
	}
	url, pin, _, stop := startLocalRendezvous(t, token)
	defer stop()
	t.Setenv("LANDREMOTE_SIGNAL_TOKEN", token)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	dir := t.TempDir()
	ctrl, err := rendezvous.LoadOrCreateIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	host, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	store := openPeerStore(dir)
	cfg := rendezvous.ClientConfig{URL: url, CertPin: pin, Token: token, Identity: host}
	hostConn, err := rendezvous.StartClient(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer hostConn.Close()
	if err = hostConn.WaitConnected(ctx); err != nil {
		t.Fatal(err)
	}
	var silent atomic.Bool
	respondCtx, stopResponses := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		var epoch statusClock
		for {
			select {
			case <-respondCtx.Done():
				return
			case req := <-hostConn.Incoming():
				if silent.Load() || req.From != ctrl.DeviceID || req.Envelope.Kind != rendezvous.KindStatusReq {
					continue
				}
				now := time.Now()
				env, err := rendezvous.SignHostStatus(host, ctrl.Public, statusSession, epoch.next(), rendezvous.HostStatusPayload{Ready: true, SessionState: hostOrdinaryDesktop, LANIP: testPrivateAddr(host, ctrl).String(), UpdatedAt: now.Unix()}, now)
				if err != nil {
					t.Error(err)
					return
				}
				_ = hostConn.SendRelay(ctrl.DeviceID, env)
			}
		}
	}()
	defer func() { stopResponses(); <-stopped }()
	run := func(signal, timeout string) (string, error) {
		var b bytes.Buffer
		err := residentCommand(ctx, "paired-status", []string{"--json", "--state-dir", dir, "--timeout", timeout, "--signal", signal, "--cert-pin", pin}, "", &b)
		return b.String(), err
	}
	const empty = `{"busy":false,"activeSessions":0,"version":1,"complete":true,"devices":[]}` + "\n"
	if got, err := run(url, "3s"); err != nil || got != empty {
		t.Fatal("empty direct status", got, err)
	}
	revoked := false
	if err := store.Upsert(rendezvous.PeerRecord{DeviceID: host.DeviceID, PubKey: base64.StdEncoding.EncodeToString(host.Public), Role: rendezvous.RoleHost, Label: "fixture", Revoked: &revoked, PairedAt: time.Now().Unix()}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"direct", "resident"} {
		t.Run(path, func(t *testing.T) {
			silent.Store(true)
			signal := url
			if path == "resident" {
				release, busy, err := residentLock(dir, false)
				if err != nil || busy {
					t.Fatal("resident lease", err)
				}
				defer release()
				cfg.Identity = ctrl
				c, err := rendezvous.StartClient(ctx, cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				tracker := newPeerStatusTracker(ctrl, store, c)
				tc, stopTracker := context.WithCancel(ctx)
				done := make(chan error, 1)
				go func() { done <- tracker.Run(tc) }()
				defer func() {
					stopTracker()
					if err := <-done; err != nil {
						t.Error(err)
					}
				}()
				stopPipe, err := serveResidentStatus(ctx, dir, func() *PeerStatusTracker { return tracker })
				if err != nil {
					t.Fatal(err)
				}
				defer stopPipe()
				signal = "not-a-wss-url"
			}
			for _, tc := range []struct {
				phase, timeout string
				complete       bool
				err            error
			}{{"waiting", "850ms", false, errStatusIncomplete}, {"ready", "3s", true, nil}} {
				silent.Store(!tc.complete)
				got, err := run(signal, tc.timeout)
				want := fmt.Sprintf(`{"busy":false,"activeSessions":0,"version":1,"complete":%t,"devices":[{"deviceId":%q,"name":"fixture","phase":%q}]}`, tc.complete, host.DeviceID, tc.phase) + "\n"
				if !errors.Is(err, tc.err) || got != want {
					t.Fatalf("%s snapshot: %q, %v", tc.phase, got, err)
				}
			}
			if path == "resident" {
				// Replay the pre-versioned wire contract, independently of the
				// new client's request and response structs.
				pipe, err := winio.DialPipeContext(ctx, statusPipe(dir))
				if err != nil {
					t.Fatal(err)
				}
				defer pipe.Close()
				pipe.SetDeadline(time.Now().Add(time.Second))
				if _, err = io.WriteString(pipe, `{"Redact":true,"Refresh":false}`); err != nil {
					t.Fatal(err)
				}
				var legacy struct {
					Lines    []string
					Complete bool
				}
				dec := json.NewDecoder(pipe)
				dec.DisallowUnknownFields()
				if err := dec.Decode(&legacy); err != nil || !legacy.Complete || len(legacy.Lines) != 1 || !strings.Contains(legacy.Lines[0], "在线就绪") {
					t.Fatal("legacy client lost its text reply", err)
				}
				if _, err := store.SetRevoked(host.DeviceID, true, 1); err != nil {
					t.Fatal(err)
				}
				if got, err := run(signal, "3s"); err != nil || got != empty {
					t.Fatal("resident retained revoked device", got, err)
				}
			}
		})
	}
	release, busy, err := residentLock(dir, false)
	if err != nil || busy {
		t.Fatal("leaked resident lease", err)
	}
	release()
	// Reopening the pipe proves its listener and handlers have gone away.
	stopPipe, err := serveResidentStatus(ctx, dir, func() *PeerStatusTracker { return nil })
	if err != nil {
		t.Fatal(err)
	}
	stopPipe()
}

func TestStatusJSONLegacyResident(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	dir := t.TempDir()
	release, busy, err := residentLock(dir, false)
	if err != nil || busy {
		t.Fatal(err)
	}
	defer release()
	ln, err := winio.ListenPipe(statusPipe(dir), &winio.PipeConfig{SecurityDescriptor: "D:P(D;;GA;;;NU)(A;;GA;;;OW)"})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	done := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			done <- err
			return
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(2 * time.Second))
		var legacy struct{ Redact, Refresh bool }
		err = json.NewDecoder(c).Decode(&legacy)
		if err == nil && (!legacy.Redact || !legacy.Refresh) {
			err = errors.New("legacy query not redacted/refreshed")
		}
		if err == nil {
			_, err = io.WriteString(c, `{"Lines":["[在线就绪] misleading (short-id)"],"Complete":true}`)
		}
		done <- err
	}()
	var out bytes.Buffer
	err = residentCommand(ctx, "paired-status", []string{"--json", "--state-dir", dir}, "", &out)
	if err == nil || !strings.Contains(err.Error(), "does not support") || out.Len() != 0 {
		t.Fatalf("legacy reply must fail without output: %v, %q", err, out.String())
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
