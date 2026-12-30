package main

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func TestQtHostUpdateStrictJSON(t *testing.T) {
	intent := qtHostUpdateIntent{1, "request_host_update", operationID(), math.MaxInt64, operationID(), "1.2.3"}
	raw, err := json.Marshal(intent)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := decodeHostUpdateIntent(raw); err != nil || got != intent {
		t.Fatalf("pipe request %+v %v", got, err)
	}
	if got, ok := parseDesktopRequest(raw); !ok || got.Op != intent.Op || got.hostUpdate == nil || *got.hostUpdate != intent {
		t.Fatal("bridge and viewer disagree on a valid request")
	}
	s := string(raw)
	for _, bad := range []string{
		s[:len(s)-1] + `,"url":"invalid"}`,
		s[:len(s)-1] + `,"v":1}`,
		strings.Replace(s, "offerId", "OfferId", 1),
		strings.Replace(s, intent.Op, "update", 1),
		strings.Replace(s, intent.SessionID, "", 1),
		strings.Replace(s, intent.OfferID, strings.Repeat("0", 32), 1),
		strings.Replace(s, `"9223372036854775807"`, `0`, 1),
		strings.Replace(s, `"9223372036854775807"`, `null`, 1),
		strings.Replace(s, "9223372036854775807", "0", 1),
		strings.Replace(s, "9223372036854775807", "01", 1),
		strings.Replace(s, "9223372036854775807", "9223372036854775808", 1),
		strings.Replace(s, intent.TargetVersion, "v1.2.3", 1),
		strings.Replace(s, intent.TargetVersion, "1.2.3-beta", 1),
		strings.Replace(s, intent.TargetVersion, "", 1),
		s + "{}", strings.Repeat(" ", 4096) + s,
	} {
		if _, err := decodeHostUpdateIntent([]byte(bad)); err == nil {
			t.Fatal("invalid update command accepted on viewer pipe")
		}
		if _, ok := parseDesktopRequest([]byte(bad)); ok {
			t.Fatal("invalid update command accepted by desktop bridge")
		}
	}
}

func TestQtHostUpdateCapabilityNegotiation(t *testing.T) {
	for _, tc := range []struct {
		raw   string
		valid bool
	}{
		{`{"version":2,"hostUpdateControls":true}`, true},
		{`{"version":1,"hostUpdateControls":true}`, false},
		{`{"version":2,"hostUpdateControls":null}`, false},
		{`{"version":2,"capabilities":{"hostUpdateControls":true}}`, false},
	} {
		var hello qtHelloMsg
		data := []byte(tc.raw)
		if ok := decodeQtJSON(data, &hello) == nil && validateQtHello(data, hello); ok != tc.valid {
			t.Fatal(tc.raw)
		}
	}
	p := newQtViewerPipe(nil, qtViewerSession{SessionID: operationID()})
	if s := p.snapshot(); s.HostUpdateControls || s.RemoteHostUpdate != nil {
		t.Fatal("legacy descriptor exposed a new capability")
	}
	p.parent = &qtViewerIdentity{}
	p.session.ServerPID = 1
	if !p.snapshot().HostUpdateControls {
		t.Fatal("missing enhanced descriptor offer")
	}
	p.version = 2
	if p.permitsFrame(qtHostUpdateCommand, true) || p.permitsFrame(qtHostUpdateState, false) {
		t.Fatal("unnegotiated update frames")
	}
	p.hostUpdate.negotiated = true
	if !p.permitsFrame(qtHostUpdateCommand, true) || !p.permitsFrame(qtHostUpdateState, false) ||
		p.permitsFrame(qtHostUpdateCommand, false) || p.permitsFrame(qtHostUpdateState, true) ||
		!qtHostUpdateCommand.sizeOK(4096) || qtHostUpdateCommand.sizeOK(4097) || !qtHostUpdateState.sizeOK(8192) || qtHostUpdateState.sizeOK(8193) {
		t.Fatal("wrong direction or budget for update frames")
	}
	p.version = 1
	if p.permitsFrame(qtHostUpdateCommand, true) || p.permitsFrame(qtHostUpdateState, false) {
		t.Fatal("legacy v1 accepted update frames")
	}
}

func TestQtHostUpdateTargetBinding(t *testing.T) {
	p := newQtViewerPipe(nil, qtViewerSession{SessionID: operationID(), ServerPID: 1})
	p.parent = &qtViewerIdentity{}
	p.version, p.authed, p.hostUpdate.negotiated = 2, true, true
	p.state.Phase, p.state.ControlAuthorized = "connected", true
	p.generation, p.epoch = 3, 7
	var cfg PairedVideoControllerConfig
	p.bindHostUpdate(&cfg)
	status := remoteHostUpdateStatus{Eligible: true, HostVersion: "1.2.3", TargetVersion: "1.2.4", State: "available"}
	calls := 0
	request := func(target string) error {
		calls++
		if target != status.TargetVersion {
			t.Fatal("wrong target")
		}
		cfg.OnRemoteHostUpdate(remoteHostUpdateStatus{State: "requesting"})
		return nil
	}
	cfg.BindRemoteHostUpdate(request)
	cfg.OnRemoteHostUpdate(status)
	if s := p.snapshot(); s.RemoteHostUpdate.Eligible || s.UpdateOfferID != "" {
		t.Fatal("control offered without any acknowledged frame")
	}
	p.acked, p.progress.lastPresentedSeq = true, 1
	for i := 0; i < 100; i++ {
		cfg.OnRemoteHostUpdate(status)
	}
	if len(p.controls) != 2 || p.controls[0].kind != qtSessionState || p.controls[1].kind != qtHostUpdateState {
		t.Fatal("state queue was not coalesced")
	}
	intent := func() qtHostUpdateIntent {
		s := p.snapshot()
		if !s.RemoteHostUpdate.Eligible || s.UpdateOfferID == "" {
			t.Fatal("missing target offer")
		}
		return qtHostUpdateIntent{1, "request_host_update", s.SessionID, s.UpdateGeneration, s.UpdateOfferID, status.TargetVersion}
	}
	first := intent()
	for _, mutate := range []func(*qtHostUpdateIntent){
		func(q *qtHostUpdateIntent) { q.SessionID = operationID() },
		func(q *qtHostUpdateIntent) { q.Generation-- },
		func(q *qtHostUpdateIntent) { q.OfferID = operationID() },
		func(q *qtHostUpdateIntent) { q.TargetVersion = "1.2.5" },
	} {
		bad := first
		mutate(&bad)
		if p.requestHostUpdate(bad) {
			t.Fatal("misbound request accepted")
		}
	}
	cfg.BindRemoteHostUpdate(nil)
	cfg.BindRemoteHostUpdate(request)
	if p.requestHostUpdate(first) {
		t.Fatal("stale offer accepted on another channel")
	}
	for _, gate := range []*bool{&p.session.ReadOnly, &p.state.ReadOnly, &p.detached, &p.closing} {
		q := intent()
		*gate = true
		if p.requestHostUpdate(q) || p.snapshot().RemoteHostUpdate.Eligible {
			t.Fatal("unsafe session accepted")
		}
		*gate = false
		if p.requestHostUpdate(q) {
			t.Fatal("revived invalidated proposal")
		}
	}
	q := intent()
	p.state.ControlAuthorized = false
	if p.requestHostUpdate(q) || calls != 0 {
		t.Fatal("revocation ignored")
	}
	p.state.ControlAuthorized = true
	q = intent()
	if !p.requestHostUpdate(q) || p.requestHostUpdate(q) || calls != 1 || p.snapshot().RemoteHostUpdate.State != "requesting" {
		t.Fatal("request was not single-use")
	}
}
