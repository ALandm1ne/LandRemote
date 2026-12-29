package controller

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"landremote/internal/input"
	"landremote/internal/inputwire"
	"landremote/internal/rendezvous"
	wire "landremote/internal/rendezvous/displaywire"
)

const (
	displayGet     = `{"command":"get_display_state"}`
	displayRestore = `{"command":"restore_display"}`
	displayEnable  = `{"command":"set_display_enabled","enabled":true}`
	displayEnter   = `{"command":"set_super_screen","enabled":true,"width":1260,"height":2800,"dpi":0,"orientation":"portrait","mobile_safe_area":{"left":0,"right":0,"top":64,"bottom":8}}`
	displayApply   = `{"command":"set_super_screen","enabled":true,"width":1260,"height":2800,"dpi":150,"orientation":"follow","cutout_avoidance":true,"mobile_safe_area":{"left":0,"right":0,"top":64,"bottom":8}}`
)

func displaySnapshot(t *testing.T, c *Client) displayState {
	t.Helper()
	var s displayState
	raw := c.Request(displayGet)
	if json.Unmarshal([]byte(raw), &s) != nil || !s.OK || s.Modes == nil || s.DPIOptions == nil || s.Event != "" {
		t.Fatal(raw)
	}
	return s
}

func TestMobileDisplayRequests(t *testing.T) {
	events := 0
	c := testClient(t, &callbacks{state: func(string) { events++ }})
	status := c.status()
	if s := displaySnapshot(t, c); s.Available || s.SuperScreenActive || s.CutoutAvoidance || s.Orientation != "follow" {
		t.Fatal("nonempty display at startup")
	}
	for _, bad := range []string{
		`{"command":"set_display_enabled"}`, `{"command":"set_display_enabled","enabled":null}`,
		`{"command":"set_display_enabled","enabled":1}`, `{"command":"set_display_enabled","enabled":true,"peer_id":"bad"}`,
		`{"command":"set_display_enabled","enabled":false,"other":false}`, `{"command":"get_display_state","foo":true}`,
		`{"command":"restore_display","force":true}`, `{"command":"set_super_screen","enabled":true}`,
		`{"command":"set_super_screen","enabled":null}`, `{"command":"set_super_screen","enabled":false,"remember":null}`,
		strings.Replace(displayEnter, "1260", "65536", 1), strings.Replace(displayEnter, "1260", "0", 1),
		strings.Replace(displayEnter, "2800", "3841", 1), strings.Replace(displayEnter, "2800", "-1", 1),
		strings.Replace(displayEnter, `"dpi":0`, `"dpi":214`, 1), strings.Replace(displayEnter, `"dpi":0`, `"dpi":null`, 1),
		strings.Replace(displayEnter, `"dpi":0,`, "", 1), strings.Replace(displayEnter, "portrait", "landscape", 1),
		strings.Replace(displayEnter, "portrait", "rotate", 1), strings.Replace(displayEnter, "64", "null", 1),
		strings.Replace(displayEnter, "64", "4294967295", 1), strings.Replace(displayEnter, `"top":64,`, "", 1),
		strings.Replace(displayApply, `"top":64`, `"top":2750`, 1), strings.Replace(displayApply, "cutout_avoidance", "clip", 1),
	} {
		if got := c.Request(bad); got != invalid {
			t.Errorf("bad request accepted %s -> %s", bad, got)
		}
	}
	if c.Request(displayEnable) != success || c.Request(displayRestore) != displayUnavailable || c.Request(displayEnter) != displayUnavailable || c.status() != status || events != 0 {
		t.Fatal("display leaked into idle state")
	}
}

func TestMobileDisplayRememberedByConfirmedPair(t *testing.T) {
	dir, secrets := t.TempDir(), newMemorySecrets()
	c := openStoredClient(t, dir, secrets)
	addPeer := func() rendezvous.PeerRecord {
		id, err := rendezvous.NewEphemeralIdentity()
		loopbackCheck(t, err)
		r := rendezvous.PeerRecord{DeviceID: id.DeviceID, PubKey: base64.StdEncoding.EncodeToString(id.Public), Role: rendezvous.RoleHost, PairedAt: 123, Revoked: new(bool)}
		loopbackCheck(t, c.store.Upsert(r))
		r, _, err = c.store.CheckAllowed(id.DeviceID)
		loopbackCheck(t, err)
		return r
	}
	one, two := addPeer(), addPeer()
	toggle := func(enabled bool) string {
		return c.Request(fmt.Sprintf(`{"command":"set_display_enabled","enabled":%t,"peer_id":%q}`, enabled, one.DeviceID))
	}
	if toggle(true) != success {
		t.Fatal("failed to opt in")
	}
	setup := func(c *Client) (*displayControl, []wire.Message) {
		t.Helper()
		_, pref, err := c.store.allowedPeer(one.DeviceID)
		loopbackCheck(t, err)
		if !pref.Enabled {
			t.Fatal("missing saved opt-in")
		}
		loopbackCheck(t, c.SetForeground(true))
		s := newSink(c, c.hardware)
		s.control = true
		c.sink = s
		var sent []wire.Message
		d := &displayControl{sink: s, record: one, pref: pref, send: func(m wire.Message) error { sent = append(sent, m); return nil }}
		s.display = d
		for range 2 {
			d.receive(wire.Message{Type: "display_state", State: &wire.State{SuperScreenSupported: true}})
		}
		return d, sent
	}
	d, sent := setup(c)
	if len(sent) != 0 {
		t.Fatal("activated on first connect")
	}
	remember := strings.Replace(displayEnter, `"enabled":true`, `"enabled":true,"remember":true`, 1)
	if c.Request(remember) != success {
		t.Fatal("request failed")
	}
	result := wire.Message{Type: "display_result", RequestID: "stale", Result: &wire.Result{OK: true, State: &wire.State{SuperScreenSupported: true, SuperScreenActive: true}}}
	d.receive(result)
	if !displaySnapshot(t, c).Switching || displaySnapshot(t, c).Remembered {
		t.Fatal("accepted unsolicited result")
	}
	result.RequestID = d.pendingID
	d.receive(result)
	if !displaySnapshot(t, c).Remembered {
		t.Fatal("confirmation not stored")
	}
	loopbackCheck(t, c.Close())
	c = openStoredClient(t, dir, secrets)
	one.Label = "Renamed host"
	loopbackCheck(t, c.store.Upsert(one))
	if err := c.store.saveDisplay(one, displayPreference{}); err == nil {
		t.Fatal("stale display callback accepted after rename")
	}
	one, _, err := c.store.CheckAllowed(one.DeviceID)
	loopbackCheck(t, err)
	if _, pref, err := c.store.allowedPeer(two.DeviceID); err != nil || pref.Enabled || pref.OnConnect != nil {
		t.Fatal("leaked preference across peers")
	}
	d, sent = setup(c)
	if len(sent) != 1 || sent[0].SuperScreen == nil || !sent[0].SuperScreen.Enabled || sent[0].SuperScreen.Height != 2800 {
		t.Fatal("activation replay")
	}
	result.RequestID = d.pendingID
	d.receive(result)
	if c.Request(displayRestore) != success {
		t.Fatal("restore")
	}
	if displaySnapshot(t, c).Remembered {
		t.Fatal("activation could replay after disconnect during restore")
	}
	result.RequestID = d.pendingID
	result.Result.State.SuperScreenActive = false
	d.receive(result)
	if _, pref, err := c.store.allowedPeer(one.DeviceID); err != nil || pref.OnConnect != nil {
		t.Fatal("still remembered after restore")
	}
	loopbackCheck(t, d.sink.Close())
	if toggle(false) != success {
		t.Fatal("forget display")
	}
	if _, pref, err := c.store.allowedPeer(one.DeviceID); err != nil || pref.Enabled {
		t.Fatal("opt-out not saved")
	}
	if toggle(true) != success {
		t.Fatal("opt-in after opt-out")
	}
	loopbackCheck(t, c.store.pairPeer(one, "000123"))
	if toggle(true) != `{"ok":false,"error":"sas_unconfirmed"}` {
		t.Fatal("unconfirmed opt-in")
	}
	loopbackCheck(t, c.store.confirmPair(one.DeviceID))
	if c.store.saveDisplay(one, displayPreference{Enabled: true}) == nil {
		t.Fatal("stale consent")
	}
	if _, pref, err := c.store.allowedPeer(one.DeviceID); err != nil || pref.Enabled {
		t.Fatal("consent survived re-pair")
	}
	// A stale entry, invalid mode, or wrong object shape never opts in or
	// prevents the normal video-only identity check.
	data, err := c.store.readPeers()
	loopbackCheck(t, err)
	active := data.Peers[one.DeviceID]
	applyCorrupt := func(value any) {
		t.Helper()
		loopbackCheck(t, c.store.writeJSON(peerFile, map[string]any{
			"version": data.Version, "device_id": data.DeviceID, "peers": data.Peers, "display": value,
		}))
		if _, pref, err := c.store.allowedPeer(one.DeviceID); err != nil || pref.Enabled {
			t.Fatalf("bad preference was used or blocked pairing: %v", err)
		}
	}
	applyCorrupt("invalid")
	applyCorrupt(displayPreferences{one.DeviceID: {one.PairedAt, one.RevokedEpoch, displayPreference{Enabled: true}}})
	applyCorrupt(displayPreferences{one.DeviceID: {active.PairedAt, active.RevokedEpoch, displayPreference{Enabled: true, OnConnect: &superScreenMode{}}}})
}

func TestMobileDisplayAnswerDowngradeKeepsControl(t *testing.T) {
	h := newControlLoopWithDisplay(t, true, true)
	h.negotiate("answer/display")
	h.activate()
	loopbackCheck(t, h.pointer(true))
	h.dispatch(inputwire.MsgInput)
	if len(h.displayOpened) != 0 || displaySnapshot(t, h.client).Available || h.client.Request(displayEnter) != displayUnavailable {
		t.Fatal("display survived answer downgrade")
	}
}

func (h *controlLoop) openDisplay() func(wire.Message) map[string]any {
	t := h.t
	t.Helper()
	var dc *webrtc.DataChannel
	select {
	case dc = <-h.displayOpened:
	case <-time.After(2 * time.Second):
		t.Fatal("missing authenticated display channel")
	}
	if dc.Transport() != h.dc.Transport() || !dc.Ordered() || dc.MaxPacketLifeTime() != nil || dc.MaxRetransmits() != nil || dc.Protocol() != "" || dc.Negotiated() {
		t.Fatal("invalid display binding")
	}
	return func(m wire.Message) map[string]any {
		t.Helper()
		raw, err := json.Marshal(m)
		loopbackCheck(t, err)
		loopbackCheck(t, dc.Send(raw))
		return h.await("display_state", "")
	}
}

func (h *controlLoop) nextDisplay() wire.Message {
	h.t.Helper()
	select {
	case m := <-h.displayMessages:
		if m.RequestID == "" {
			h.t.Fatal("missing request ID")
		}
		return m
	case <-time.After(2 * time.Second):
		h.t.Fatal("display message missing")
		return wire.Message{}
	}
}

func TestMobileDisplayBeforeFirstRTP(t *testing.T) {
	h := newControlLoopWithDisplay(t, true, true)
	h.negotiate("")
	send := h.openDisplay()
	state := &wire.State{SuperScreenSupported: true}
	send(wire.Message{Type: "display_state", State: state})
	h.must(displayEnter)
	m := h.nextDisplay()
	send(wire.Message{Type: "display_switching"})
	send(wire.Message{Type: "display_resuming", SourceRevision: h.geometry.SourceRevision, DisplayRevision: h.geometry.DisplayRevision})
	state.SuperScreenActive = true
	send(wire.Message{Type: "display_result", RequestID: m.RequestID, Result: &wire.Result{OK: true, State: state}})
	h.activate()
	h.must(`{"command":"set_super_screen","enabled":false}`)
	off := h.nextDisplay()
	if off.Type != "display_super_screen_set" || off.SuperScreen == nil || off.SuperScreen.Enabled {
		t.Fatal("invalid explicit disable")
	}
	send(wire.Message{Type: "display_result", RequestID: off.RequestID, Result: &wire.Result{Error: "private paths"}})
	raw := h.client.Request(displayGet)
	if strings.Contains(raw, "private paths") || !strings.Contains(raw, "display_failed") || displaySnapshot(t, h.client).Switching {
		t.Fatal("display failure status", raw)
	}
}

func TestMobileDisplayE2EEnterApplyRestore(t *testing.T) {
	h := newControlLoopWithDisplay(t, true, true)
	h.negotiate("")
	send := h.openDisplay()
	state := &wire.State{
		CurrentMode: wire.Mode{Width: 1920, Height: 1080, RefreshHz: 60},
		DPI:         wire.DPI{Supported: true, CurrentPercent: 100, RecommendedPercent: 125, AvailablePercents: []uint32{100, 125, 150}},
		Resolutions: []wire.ResolutionOption{{Width: 1920, Height: 1080, RefreshRatesHz: []uint32{60, 90}}},
	}
	send(wire.Message{Type: "display_state", State: state})
	if h.client.Request(displayEnter) != displayUnavailable || displaySnapshot(t, h.client).SudoVDAInstalled {
		t.Fatal("activated without provider")
	}
	state.SuperScreenSupported = true
	event := send(wire.Message{Type: "display_state", State: state})
	s := displaySnapshot(t, h.client)
	if event["available"] != true || !s.Available || !s.SudoVDAInstalled || s.CurrentWidth != 1920 || s.CurrentHeight != 1080 ||
		s.Orientation != "landscape" || s.CurrentHz != 60 || s.CurrentDPI != 100 || s.RecommendedDPI != 125 ||
		len(s.DPIOptions) != 3 || len(s.Modes) != 1 || len(s.Modes[0].RefreshRates) != 2 ||
		s.Switching || s.SuperScreenActive || len(h.displayMessages) != 0 {
		t.Fatalf("unexpected initial display %+v", s)
	}
	if h.client.Request(displayEnable) != busy {
		t.Fatal("renegotiated live")
	}
	h.activate()
	for i, cmd := range []string{displayEnter, displayApply, displayRestore} {
		h.must(cmd)
		if h.client.Request(displayRestore) != busy {
			t.Fatal("overlapping mutation")
		}
		m := h.nextDisplay()
		old := h.id
		h.execution.Disconnect()
		h.verified = false
		if send(wire.Message{Type: "display_switching"})["switching"] != true || h.pointer(true) == nil {
			t.Fatal("input during switch")
		}
		w, hgt := uint32(1260), uint32(2800)
		switch i {
		case 0:
			a := m.SuperScreen
			if m.Type != "display_super_screen_set" || a == nil || !a.Enabled || a.Width != w || a.Height != hgt || !a.DPIRecommended || a.DPIPercent != 0 {
				t.Fatalf("bad enter %+v", m)
			}
			state.CurrentMode = wire.Mode{Width: w, Height: hgt, RefreshHz: 60}
			state.DPI.CurrentPercent = 125
			state.SuperScreenActive = true
		case 1:
			a := m.Apply
			if m.Type != "display_apply" || a == nil || a.Width != w || a.Height != 2728 || a.DPIRecommended || a.DPIPercent != 150 {
				t.Fatalf("bad apply %+v", m)
			}
			state.CurrentMode.Height = 2728
			state.DPI.CurrentPercent = 150
		case 2:
			if m.Type != "display_restore" || m.Apply != nil || m.SuperScreen != nil {
				t.Fatal("bad restore")
			}
			state.CurrentMode = wire.Mode{Width: 1920, Height: 1080, RefreshHz: 60}
			state.DPI.CurrentPercent = 100
			state.SuperScreenActive = false
			w, hgt = 16, 16
		}
		h.geometry.SourceRevision++
		h.geometry.DisplayRevision++
		h.geometry.CaptureW, h.geometry.CaptureH = state.CurrentMode.Width, state.CurrentMode.Height
		h.geometry.EncodedW, h.geometry.VideoW = w, w
		h.geometry.EncodedH, h.geometry.VideoH = hgt, hgt
		h.installExecution()
		loopbackCheck(t, h.execution.SetView(input.ViewState{Focused: true}))
		send(wire.Message{Type: "display_resuming", SourceRevision: h.geometry.SourceRevision, DisplayRevision: h.geometry.DisplayRevision})
		send(wire.Message{Type: "display_result", RequestID: m.RequestID, Result: &wire.Result{OK: true, State: state}})
		if h.pointer(true) == nil {
			t.Fatal("input before new presentation")
		}
		h.presentFrame(true, true)
		if h.pointer(true) == nil {
			t.Fatal("input before fresh foreground proof")
		}
		h.lease(false)
		h.await("source_state", "running")
		h.verifyForeground(uint64(i + 2))
		current := h.id
		h.id = old
		if h.pointer(true) == nil {
			t.Fatal("stale input accepted")
		}
		h.id = current
		for _, down := range []bool{true, false} {
			loopbackCheck(t, h.pointer(down))
			h.dispatch(inputwire.MsgInput)
		}
		s = displaySnapshot(t, h.client)
		if s.Switching || s.SuperScreenActive != state.SuperScreenActive || s.CurrentHeight != state.CurrentMode.Height ||
			s.EncodedHeight != hgt || s.CurrentDPI != state.DPI.CurrentPercent || s.CutoutAvoidance != (i == 1) ||
			(i == 1 && (s.UserPinnedDPI != 150 || s.MobileSafeArea.Top != 64)) || (i != 1 && s.UserPinnedDPI != 0) {
			t.Fatalf("state after step %d: %+v", i, s)
		}
	}
	h.must(`{"command":"disconnect"}`)
	if displaySnapshot(t, h.client).Available || h.client.Request(displayRestore) != displayUnavailable {
		t.Fatal("stale display after disconnect")
	}
}
