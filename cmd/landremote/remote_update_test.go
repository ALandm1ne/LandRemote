package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"landremote/internal/hostaccess"
	"landremote/internal/input"
	"landremote/internal/inputwire"
	"landremote/internal/rendezvous"
)

func TestRemoteUpdateAdvertisement(t *testing.T) {
	hello := rendezvous.VideoHello{HostUpdate: 1, VideoHelloPayload: rendezvous.VideoHelloPayload{Video: true}}
	ready := rendezvous.VideoReady{HostUpdate: 1, HostVersion: "1.2.3", AppVersion: "1.2.3", RemoteUpdateVersion: "1.2.4", RemoteUpdateEligible: true, RemoteUpdateSecurityCritical: true, VideoReadyPayload: rendezvous.VideoReadyPayload{ControlMode: "desktop"}}
	status := remoteStatus(hello, ready)
	if !status.Eligible || !status.SecurityCritical || status.State != "available" || status.HostVersion != "1.2.3" || status.TargetVersion != "1.2.4" {
		t.Fatal(status)
	}
	for _, invalid := range []string{"", "1.2.3", "1.2.2", "1.2.4-pre", "1.2.4+test", "v1.2.4", "1.2.4/"} {
		bad := ready
		bad.RemoteUpdateVersion = invalid
		if got := remoteStatus(hello, bad); got.Eligible || got.SecurityCritical || got.TargetVersion != "" {
			t.Fatalf("invalid version %q advertised", invalid)
		}
	}
	for _, mode := range []string{"sim", ""} {
		bad := ready
		bad.ControlMode = mode
		if remoteStatus(hello, bad).Eligible {
			t.Fatal("accepted non-desktop control")
		}
	}
	hello.ReadOnly = true
	if got := remoteStatus(hello, ready); got.Eligible || got.TargetVersion == "" {
		t.Fatal(got)
	}
	hello.HostUpdate = 0
	if got := remoteStatus(hello, ready); got.Eligible || got.TargetVersion != "" || got.HostVersion != "1.2.3" {
		t.Fatal(got)
	}
	old := rendezvous.VideoReady{AppVersion: localAppVersion()}
	cfg := PairedVideoHostConfig{}
	cfg.advertiseRemoteUpdate(t.Context(), rendezvous.VideoHello{HostUpdate: 1}, &old, nil)
	if old.RemoteUpdateEligible || old.RemoteUpdateSecurityCritical || old.RemoteUpdateVersion != "" || old.HostVersion != "" && old.HostVersion != localAppVersion() {
		t.Fatal(old)
	}
	changed := ready
	changed.RemoteUpdateSecurityCritical = false
	if changed.SameBaselineSessionScope(ready) {
		t.Fatal("codec fallback changed candidate")
	}
}

func TestRemoteUpdateRequiresActiveOrdinaryControl(t *testing.T) {
	for _, tc := range []string{"ordinary", "revoked", "lost", "login", "secure", "capture", "unconfirmed", "old input", "mobile"} {
		t.Run(tc, func(t *testing.T) {
			desktop, row := hostOrdinaryDesktop, policyRow{}
			if tc == "login" {
				desktop = hostLoginScreen
			}
			h, ih, frame := newPairedSASFixture(t, &desktop, &row, tc != "unconfirmed")
			switch tc {
			case "revoked":
				h.deny()
			case "lost":
				h.access.paired = func() bool { return false }
			case "secure":
				desktop = hostDesktopUnknown
			case "capture":
				h.suspend()
			case "old input":
				ih = input.NewHost(h.dev, nil)
				defer ih.Disconnect()
			case "mobile":
				h.scope.OrdinaryOnly = true
			}
			_, p, ok := h.updateEvidence(ih)
			if ok != (tc == "ordinary") {
				t.Fatalf("accepted=%t", ok)
			}
			if !ok {
				return
			}
			if p.presented != frame.Serial || p.issued != p.presented || p.epoch != frame.Epoch || p.at.IsZero() {
				t.Fatal("missing confirmed frame")
			}
			if err := h.dispatch(ih, true, webrtc.DataChannelMessage{Data: inputwire.EncodePresented(frame)}); err != nil {
				t.Fatal(err)
			}
			_, next, _ := h.updateEvidence(ih)
			if next != p {
				t.Fatal("replayed receipt refreshed authority")
			}
			tag, ok := h.issue()
			if !ok {
				t.Fatal("missing frame")
			}
			_, next, _ = h.updateEvidence(ih)
			if next.presented != p.presented || next.issued <= p.issued {
				t.Fatal("issued frame counted as presented")
			}
			if err := h.dispatch(ih, true, webrtc.DataChannelMessage{Data: inputwire.EncodePresented(input.Frame(tag))}); err != nil {
				t.Fatal(err)
			}
			_, next, ok = h.updateEvidence(ih)
			if !ok || next.presented <= p.issued {
				t.Fatal("new presentation not confirmed")
			}
		})
	}
}

func TestRemoteUpdateStrictWire(t *testing.T) {
	sid := operationID()
	w := remoteUpdateWire{sid: sid, epoch: 2}
	request := updateRequestHost{updateProbe{updateInspect{w.header("request_host_update"), operationID()}, operationID(), operationID()}, "1.2.3", operationID()}
	data, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	raw := string(data)
	for _, bad := range []string{
		strings.Replace(raw, `"1.2.3"`, "null", 1), strings.Replace(raw, `"target_version":"1.2.3",`, "", 1),
		raw[:len(raw)-1] + ",\"url\":\"invalid\"}", raw[:len(raw)-1] + ",\"repo\":\"other\"}", raw[:len(raw)-1] + ",\"installer\":null}",
		raw[:len(raw)-1] + ",\"v\":1}", strings.Replace(raw, sid, operationID(), 1), strings.Replace(raw, "\"seq\":\"1\"", "\"seq\":\"2\"", 1),
		strings.Replace(raw, "\"transport_epoch\":\"2\"", "\"transport_epoch\":\"1\"", 1), strings.Repeat(" ", 8192) + raw, raw + "{}",
	} {
		if w.decode([]byte(bad), "request_host_update", new(updateRequestHost)) {
			t.Fatal("accepted invalid request")
		}
	}
	var got updateRequestHost
	if !w.decode(data, "request_host_update", &got) || got != request || w.decode(data, "request_host_update", &got) {
		t.Fatal("sequence or schema mismatch")
	}
}

type testUpdateChannel struct {
	remoteDataChannel
	out chan []byte
}

func (c testUpdateChannel) SendText(s string) error { c.out <- []byte(s); return nil }
func (c testUpdateChannel) Close() error            { return nil }

func TestRemoteUpdateHandshake(t *testing.T) {
	for _, tc := range []string{"ok", "refocus", "grant changed", "revoked", "changed", "busy", "lost after prepare"} {
		t.Run(tc, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			sid, peer, op := operationID(), operationID(), operationID()
			host, viewer := make(chan []byte, 2), make(chan []byte, 2)
			hw := &remoteUpdateWire{ctx: ctx, cancel: cancel, sid: sid, epoch: 7, incoming: host, dc: testUpdateChannel{out: viewer}}
			vw := &remoteUpdateWire{ctx: ctx, cancel: cancel, sid: sid, epoch: 7, incoming: viewer, dc: testUpdateChannel{out: host}}
			candidate := remoteUpdateCandidate{"99.0.0", operationID(), true}
			prepared, aborted := false, false
			service := &remoteUpdateHostService{
				Candidate: func(context.Context) (remoteUpdateCandidate, error) {
					c := candidate
					if tc == "changed" {
						c.ReleaseID = operationID()
					}
					return c, nil
				},
				Request: func(_ context.Context, c remoteUpdateCandidate, p, s string, live func() bool) (string, error) {
					if c != candidate || s != sid || p != peer || !live() {
						t.Error("lost candidate or live grant")
					}
					prepared = true
					return op, nil
				},
				Abort: func(id string) {
					aborted = true
					if id != op {
						t.Error("wrong abort owner")
					}
				},
				Commit: func(context.Context, string) error { t.Error("commit before drain"); return nil },
			}
			presentation := remotePresentation{epoch: 6, issued: 1, presented: 1, at: time.Now()}
			g := remoteHostGrant{service: service, candidate: candidate, peer: peer, sid: sid, epoch: 7,
				evidence: func() (hostaccess.Evidence, remotePresentation, bool) {
					if tc == "refocus" || tc == "grant changed" {
						e := hostaccess.Evidence{Revision: 1}
						if tc == "grant changed" && presentation.issued > 1 {
							e.Revision++
						}
						return e, presentation, presentation.issued > 1
					}
					return hostaccess.Evidence{}, presentation, tc != "revoked" && !(prepared && tc == "lost after prepare")
				},
				ready:   func() bool { return tc != "busy" },
				refresh: func() { presentation.issued++; presentation.presented++; presentation.at = time.Now() },
			}
			commits := make(chan remoteHostCommit, 1)
			done := make(chan struct{})
			go func() { defer close(done); g.serve(hw, commits) }()
			v := &remoteViewer{}
			ok := v.exchange(vw, remoteHostUpdateStatus{Eligible: true, TargetVersion: candidate.TargetVersion, SecurityCritical: true})
			<-done
			if tc == "ok" || tc == "refocus" {
				if tc == "refocus" && presentation.presented < 3 {
					t.Fatal("refocus reused as post-probe confirmation")
				}
				if !ok || len(commits) != 1 || !prepared || aborted || v.pending.Load() == nil || v.pending.Load().op != op {
					t.Fatal("valid update did not reach controlled handoff")
				}
				c := <-commits
				if c.id != op || !c.authorized() {
					t.Fatal("wrong commit binding")
				}
			} else if ok || len(commits) != 0 || prepared != (tc == "lost after prepare") || aborted != prepared {
				t.Fatal("unauthorized update advanced")
			}
		})
	}
}

func TestRemoteUpdateTerminalAndBudget(t *testing.T) {
	now := time.Now()
	op, sid := operationID(), operationID()
	plan := plannedRemoteUpdate{sid, 7, op, remoteHostUpdateStatus{TargetVersion: "1.2.4"}, now.Add(time.Second)}
	host, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	viewer, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	bye := rendezvous.ByePayload{Reason: rendezvous.ByeHostUpdating, UpdateID: op, TargetVersion: "1.2.4", RetryAfterMS: 2000}
	env, err := rendezvous.SignEnvelope(host, viewer.DeviceID, rendezvous.KindBye, sid, 8, 0, bye, now)
	if err != nil || rendezvous.VerifyEnvelope(env, host.Public, host.DeviceID, viewer.DeviceID, now) != nil {
		t.Fatal("bad termination signature")
	}
	if _, ok := plan.match(env, now); !ok {
		t.Fatal("valid plan rejected")
	}
	if parseHostVideoEnd(env.Payload) != "unknown" {
		t.Fatal("unplanned update accepted")
	}
	for _, tc := range []string{"epoch", "sid", "op", "target", "delay", "ordinary", "expired"} {
		b, e, at := bye, env, now
		switch tc {
		case "epoch":
			e.Epoch++
		case "sid":
			e.SessionID = operationID()
		case "op":
			b.UpdateID = operationID()
		case "target":
			b.TargetVersion = "1.2.5"
		case "delay":
			b.RetryAfterMS = 30001
		case "ordinary":
			b.Reason = rendezvous.ByeReconnectTimeout
		case "expired":
			at = plan.expires
		}
		e.Payload, _ = json.Marshal(b)
		if _, ok := plan.match(e, at); ok {
			t.Fatal(tc)
		}
	}
	r := remoteReconnect{until: now}
	if !errors.Is(r.wait(t.Context()), errUpdateReconnectTimeout) {
		t.Fatal("deadline ignored")
	}
	r.until = now.Add(time.Minute)
	r.attempts = 30
	if !errors.Is(r.wait(t.Context()), errUpdateReconnectTimeout) {
		t.Fatal("attempt cap ignored")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r.attempts = 0
	if !errors.Is(r.wait(ctx), context.Canceled) {
		t.Fatal("cancel ignored")
	}
}
