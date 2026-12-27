package main

import (
	"context"
	"crypto/rand"
	"errors"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"landremote/internal/hostaccess"
	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"landremote/internal/inputwire"
	"landremote/internal/rendezvous"
	"landremote/internal/winmedia"
)

// Start with verified capture and then change live observations in the denial cases.
func newPairedSASFixture(t *testing.T, desktop *string, row *policyRow, presented bool) (*pairedHostInput, *input.Host, input.Frame) {
	t.Helper()
	dev := new(inputtest.Memory)
	h := &pairedHostInput{dev: dev, access: pairedAccess{
		peer: "peer", instance: "logon", session: func() string { return "logon" },
		desktop: func() string { return *desktop }, paired: func() bool { return true },
		policy: func() (policyRow, bool) { return *row, true },
	}}
	ih := input.NewHost(dev, nil)
	h.activateEpoch(ih)
	t.Cleanup(func() { h.endEpoch(ih) })
	kind := hostaccess.LoginScreen
	if *desktop == hostOrdinaryDesktop {
		kind = hostaccess.UserDesktop
	}
	if err := h.dispatch(ih, true, webrtc.DataChannelMessage{Data: inputwire.EncodeView(input.ViewState{Focused: true})}); err != nil {
		t.Fatal(err)
	}
	if err := h.selectedDesktop(kind, input.Rect{Width: 64, Height: 32}, input.CursorSeparate); err != nil {
		t.Fatal(err)
	}
	tag, ok := h.issue()
	if !ok {
		t.Fatal("missing frame tag")
	}
	frame := input.Frame(tag)
	if presented {
		if err := h.dispatch(ih, true, webrtc.DataChannelMessage{Data: inputwire.EncodePresented(frame)}); err != nil {
			t.Fatal(err)
		}
	}
	return h, ih, frame
}

func TestPairedSASDispatchAndCooldown(t *testing.T) {
	desktop, row := hostLoginScreen, policyRow{}
	h, ih, frame := newPairedSASFixture(t, &desktop, &row, true)
	now, calls := time.Unix(100, 0), 0
	h.now = func() time.Time { return now }
	ipcErr := errors.New("IPC failed")
	h.sendSAS = func(ctx context.Context) error {
		if !h.mu.TryLock() {
			t.Fatal("IPC called under host input lock")
		}
		h.mu.Unlock()
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) <= 0 || time.Until(deadline) > 3*time.Second {
			t.Fatal("IPC request missing bounded deadline")
		}
		calls++
		if calls == 2 {
			return ipcErr
		}
		return nil
	}
	m := webrtc.DataChannelMessage{Data: inputwire.EncodeSAS(frame.Epoch)}
	if err := h.dispatch(ih, true, m); err != nil || calls != 1 {
		t.Fatalf("first SAS = %v, calls %d", err, calls)
	}
	now = now.Add(sasMinInterval - time.Millisecond)
	if err := h.dispatch(ih, true, m); err != errSASRateLimited || calls != 1 {
		t.Fatalf("cooldown SAS = %v, calls %d", err, calls)
	}
	now = now.Add(time.Millisecond)
	if err := h.dispatch(ih, true, m); err != ipcErr || calls != 2 {
		t.Fatalf("post-cooldown SAS = %v, calls %d", err, calls)
	}
	if err := h.dispatch(ih, true, m); err != errSASRateLimited || calls != 2 {
		t.Fatalf("failed IPC must consume cooldown: %v, calls %d", err, calls)
	}
}

func TestPairedSASDenied(t *testing.T) {
	for _, name := range []string{"revoked", "no login grant", "ordinary opt-out", "locally blocked", "unknown", "switching", "wrong epoch",
		"stale epoch", "unpresented", "nil callback", "malformed", "text", "unbound", "other connection"} {
		t.Run(name, func(t *testing.T) {
			desktop := hostLoginScreen
			if name == "ordinary opt-out" {
				desktop = hostOrdinaryDesktop
			}
			row := policyRow{}
			h, ih, frame := newPairedSASFixture(t, &desktop, &row, name != "unpresented")
			h.sendSAS = func(context.Context) error { t.Error("unauthorized SAS reached IPC"); return nil }
			m := webrtc.DataChannelMessage{Data: inputwire.EncodeSAS(frame.Epoch)}
			want, bound, target := input.ErrPaused, true, ih
			switch name {
			case "revoked":
				revoked, legacyLogin := true, true
				row = policyRow{Revoked: &revoked, UnattendedLogin: &legacyLogin}
			case "locally blocked":
				h.access.policy = func() (policyRow, bool) { return row, false }
			case "no login grant", "ordinary opt-out":
				row.UnattendedLogin = new(bool)
			case "unknown":
				desktop = hostDesktopUnknown
			case "switching":
				h.suspend()
				if got := h.refreshAccess(); got != hostDesktopSwitching {
					t.Fatalf("paused login capture status = %q", got)
				}
			case "wrong epoch":
				m.Data = inputwire.EncodeSAS(frame.Epoch + 1)
			case "stale epoch":
				h.suspend()
				if err := h.selectedDesktop(hostaccess.LoginScreen, input.Rect{Width: 64, Height: 32}, input.CursorSeparate); err != nil {
					t.Fatal(err)
				}
				tag, ok := h.issue()
				if !ok || tag.Epoch == frame.Epoch || ih.Presented(input.Frame(tag)) != nil {
					t.Fatal("failed to present a replacement epoch")
				}
			case "nil callback":
				h.sendSAS = nil
			case "malformed":
				m.Data = m.Data[:8]
				want = inputwire.ErrWire
			case "text":
				m.IsString = true
				want = inputwire.ErrWire
			case "unbound":
				bound, want = false, inputwire.ErrRoute
			case "other connection":
				target, want = input.NewHost(h.dev, nil), inputwire.ErrRoute
				defer target.Disconnect()
			}
			if err := h.dispatch(target, bound, m); err != want || !h.lastSAS.IsZero() {
				t.Fatalf("denied SAS = %v, want %v, lastSAS %v", err, want, h.lastSAS)
			}
		})
	}
}

func TestPairedViewerSASRequiresFocusAndPresentation(t *testing.T) {
	p := newPairedViewerInput()
	var records [][]byte
	vi := &viewerInput{send: func(b []byte) error { records = append(records, b); return nil }}
	p.Attach(vi, nil)
	defer p.Detach(vi)
	sas := winmedia.ViewerEvent{SendSAS: true}
	if err := p.event(sas); err != nil || len(records) != 0 {
		t.Fatalf("unfocused SAS: %v, %x", err, records)
	}
	if err := p.event(winmedia.ViewerEvent{Focused: true}); err != nil {
		t.Fatal(err)
	}
	if err := p.event(sas); err != nil || !p.focused || !vi.focused || len(records) != 1 {
		t.Fatalf("unpresented SAS changed focus or sent a record: %v, %x", err, records)
	}
	if err := p.presented(true, winmedia.FrameTag{Epoch: 6, Serial: 1}, true); err != nil {
		t.Fatal(err)
	}
	if err := p.event(sas); err != nil || !p.focused || !vi.focused || len(records) != 3 {
		t.Fatalf("presented SAS changed focus or sent the wrong number of records: %v, %x", err, records)
	}
	if epoch, err := inputwire.DecodeSAS(false, records[2]); epoch != 6 || err != nil {
		t.Fatalf("SAS carried epoch %d, error %v", epoch, err)
	}
}

func TestPairedAccessRevalidatesChannelAndLogonInstance(t *testing.T) {
	instance, peer := rand.Text(), rand.Text()
	desktop, session := hostOrdinaryDesktop, instance
	paired := true
	dev := new(inputtest.Memory)
	h := &pairedHostInput{dev: dev, access: pairedAccess{
		peer: peer, instance: instance,
		session: func() string { return session }, desktop: func() string { return desktop },
		paired: func() bool { return paired }, policy: func() (policyRow, bool) { return policyRow{}, true },
	}}
	ih := input.NewHost(dev, nil)
	h.activateEpoch(ih)
	defer h.endEpoch(ih)
	rect := input.Rect{Width: 64, Height: 32}
	selectCapture := func() {
		t.Helper()
		if e := h.selected(rect, input.CursorSeparate); e != nil {
			t.Fatal(e)
		}
	}
	send := func(b []byte) error { return h.dispatch(ih, true, webrtc.DataChannelMessage{Data: b}) }
	if e := send(inputwire.EncodeView(input.ViewState{Focused: true})); e != nil {
		t.Fatal(e)
	}
	selectCapture()
	frame, ok := h.issue()
	if !ok || send(inputwire.EncodePresented(input.Frame(frame))) != nil {
		t.Fatal("missing initial receipt")
	}
	key := input.Event{Kind: input.Key, Code: 4, Down: true}
	edge := inputwire.EncodeInput(inputwire.StampedEvent{Epoch: frame.Epoch, Event: key})
	if send(edge) != nil || dev.State().Neutral() {
		t.Fatal("initial edge failed")
	}
	prev := h.access.evidence
	if prev.Binding.Peer != peer || prev.Binding.Session != instance || prev.Binding.Viewer == "" {
		t.Fatal("incorrect verified binding")
	}
	for _, state := range []string{hostLoginScreen, hostDesktopUnknown, hostDesktopSwitching} {
		desktop = state
		if send(edge) == nil || !dev.State().Neutral() {
			t.Fatal("input or held keys survived", state)
		}
		if _, ok := h.issue(); ok {
			t.Fatal("tag issued while paused", state)
		}
		if !h.access.state.Grant.UnattendedLogin || h.revoked {
			t.Fatal("transient desktop changed permissions")
		}
		desktop = hostOrdinaryDesktop
		if _, ok := h.issue(); ok {
			t.Fatal("return used old geometry")
		}
		selectCapture()
		tag, ok := h.issue()
		if !ok || tag.Epoch <= frame.Epoch || h.access.evidence.Revision <= prev.Revision {
			t.Fatal("authorization revision reused")
		}
		if h.access.state.Allows(prev, hostaccess.RequestOrdinaryInput) || send(edge) == nil || send(input.EncodeLockKeys(frame.Epoch, input.NumLock)) == nil || send(inputwire.EncodePresented(input.Frame(frame))) == nil {
			t.Fatal("old work accepted")
		}
		if send(inputwire.EncodePresented(input.Frame(tag))) != nil {
			t.Fatal("fresh presentation did not rearm")
		}
		prev, frame = h.access.evidence, tag
		edge = inputwire.EncodeInput(inputwire.StampedEvent{Epoch: frame.Epoch, Event: key})
		if send(edge) != nil {
			t.Fatal("fresh input failed")
		}
	}
	session = rand.Text()
	selectCapture()
	if _, ok := h.issue(); ok || !dev.State().Neutral() || h.loginInputAllowed() {
		t.Fatal("replacement session inherited control")
	}
	session = instance
	selectCapture()
	next := input.NewHostAt(dev, nil, 1<<32)
	h.activateEpoch(next)
	defer h.endEpoch(next)
	if send(edge) == nil || h.access.evidence.Binding.Viewer == prev.Binding.Viewer || h.access.state.Allows(prev, hostaccess.RequestOrdinaryInput) {
		t.Fatal("old viewer accepted")
	}
	paired = false
	h.refreshAccess()
	if h.controlAvailable() || !h.peerRemoved() {
		t.Fatal("unpaired connection retained access")
	}
}

func TestPairedAccessRequiresSelectionForObservedDesktop(t *testing.T) {
	desktop, instance := hostOrdinaryDesktop, rand.Text()
	row := policyRow{}
	dev := new(inputtest.Memory)
	h := &pairedHostInput{dev: dev, access: pairedAccess{
		peer: rand.Text(), instance: instance, session: func() string { return instance }, desktop: func() string { return desktop },
		paired: func() bool { return true }, policy: func() (policyRow, bool) { return row, true },
	}}
	ih := input.NewHost(dev, nil)
	h.activateEpoch(ih)
	defer h.endEpoch(ih)
	rect := input.Rect{Width: 64, Height: 32}
	send := func(data []byte) error { return h.dispatch(ih, true, webrtc.DataChannelMessage{Data: data}) }
	if err := send(inputwire.EncodeView(input.ViewState{Focused: true})); err != nil {
		t.Fatal(err)
	}
	var previous input.Frame
	var revision uint64
	for _, kind := range []hostaccess.Desktop{hostaccess.UserDesktop, hostaccess.LoginScreen, hostaccess.UserDesktop} {
		desktop = hostOrdinaryDesktop
		if kind == hostaccess.LoginScreen {
			desktop = hostLoginScreen
		}
		if got := h.sharingRevision(func() bool { return true }); got != 0 {
			t.Fatalf("unselected %s shared revision %d", desktop, got)
		}
		if h.access.state.Revision <= revision || h.hasRect || h.access.evidence != (hostaccess.Evidence{}) || !dev.State().Neutral() {
			t.Fatal("desktop change retained authority")
		}
		if kind == hostaccess.LoginScreen && h.selected(rect, input.CursorSeparate) == nil {
			t.Fatal("ordinary callback selected login screen")
		}
		if err := h.selectedDesktop(kind, rect, input.CursorSeparate); err != nil {
			t.Fatal(err)
		}
		if previous.Epoch != 0 && send(inputwire.EncodePresented(previous)) == nil {
			t.Fatal("old receipt accepted")
		}
		tag, ok := h.issue()
		if !ok || tag.Epoch <= previous.Epoch {
			t.Fatal("missing fresh receipt")
		}
		edge := inputwire.EncodeInput(inputwire.StampedEvent{Epoch: tag.Epoch, Event: input.Event{Kind: input.Key, Code: 4, Down: true}})
		if send(edge) == nil {
			t.Fatal("dispatched before presentation")
		}
		if err := send(inputwire.EncodePresented(input.Frame(tag))); err != nil {
			t.Fatal(err)
		}
		if err := send(edge); err != nil || dev.State().Neutral() {
			t.Fatal("fresh grant failed", err)
		}
		wantSharing := uint64(0)
		if kind == hostaccess.UserDesktop {
			wantSharing = h.access.state.Revision
		}
		if got := h.sharingRevision(func() bool { return true }); got != wantSharing {
			t.Fatalf("selected %s shared revision %d, want %d", desktop, got, wantSharing)
		}
		previous, revision = input.Frame(tag), h.access.state.Revision
	}
	desktop = hostDesktopUnknown
	h.refreshAccess()
	if h.controlAvailable() || h.hasRect || !dev.State().Neutral() || h.selectedDesktop(hostaccess.Unknown, rect, input.CursorSeparate) == nil {
		t.Fatal("unclassified desktop obtained authority")
	}
}

func TestSharingProbesPreservePresentedLoginInput(t *testing.T) {
	desktop, row := hostLoginScreen, policyRow{}
	h, ih, frame := newPairedSASFixture(t, &desktop, &row, true)
	dev := h.dev.(*inputtest.Memory)
	revision := h.access.state.Revision
	send := func(event input.Event) {
		t.Helper()
		data := inputwire.EncodeInput(inputwire.StampedEvent{Epoch: frame.Epoch, Event: event})
		if err := h.dispatch(ih, true, webrtc.DataChannelMessage{Data: data}); err != nil {
			t.Fatal(err)
		}
	}
	send(input.Event{Kind: input.Key, Code: 4, Down: true})
	for i := 0; i < 5; i++ {
		if got := h.sharingRevision(func() bool { return true }); got != 0 {
			t.Fatalf("login screen shared revision %d", got)
		}
		if h.access.state.Revision != revision || h.needsSelection() || !ih.ActivePresentation(frame.Epoch) ||
			!h.loginInputActive() || !dev.State().Keys[4] {
			t.Fatalf("probe %d interrupted the presented login grant", i)
		}
		send(input.Event{Kind: input.Absolute, X: h.rect.Width - 1, Y: h.rect.Height - 1})
	}
	send(input.Event{Kind: input.Key, Code: 4})
	if state := dev.State(); !state.Neutral() || state.X != 65535 || state.Y != 65535 {
		t.Fatalf("key release or pointer movement lost: %+v", state)
	}
}

func TestSharingProbeInvalidatesLostAuthority(t *testing.T) {
	for _, change := range []string{"station", "session", "policy", "pair", "login permission"} {
		t.Run(change, func(t *testing.T) {
			desktop, row := hostLoginScreen, policyRow{}
			h, ih, frame := newPairedSASFixture(t, &desktop, &row, true)
			revision := h.access.state.Revision
			switch change {
			case "session":
				h.access.session = func() string { return "other logon" }
			case "policy":
				h.access.policy = func() (policyRow, bool) { return row, false }
			case "pair":
				h.access.paired = func() bool { return false }
			case "login permission":
				row.UnattendedLogin = new(bool)
			}
			if got := h.sharingRevision(func() bool { return change != "station" }); got != 0 ||
				h.hasRect || h.access.state.Revision <= revision || ih.ActivePresentation(frame.Epoch) || h.controlAvailable() {
				t.Fatal("sharing probe retained stale authority")
			}
		})
	}
}

func TestPairedFullControlPolicy(t *testing.T) {
	for _, desktop := range []string{hostOrdinaryDesktop, hostLoginScreen} {
		for _, gate := range []string{"revoke", "blockControl", "ControlAllowed"} {
			t.Run(desktop+"/"+gate, func(t *testing.T) {
				row := policyRow{}
				h, ih, frame := newPairedSASFixture(t, &desktop, &row, true)
				calls := 0
				h.sendSAS = func(context.Context) error { calls++; return nil }
				sas := webrtc.DataChannelMessage{Data: inputwire.EncodeSAS(frame.Epoch)}
				if err := h.dispatch(ih, true, sas); err != nil || calls != 1 {
					t.Fatalf("default SAS: err=%v calls=%d", err, calls)
				}
				cfg := PairedVideoHostConfig{Resident: &HostDaemon{}}
				switch gate {
				case "revoke":
					revoked, legacyLogin := true, true
					row = policyRow{Revoked: &revoked, UnattendedLogin: &legacyLogin}
				case "blockControl":
					cfg.Resident.blockControl.Store(true)
				case "ControlAllowed":
					cfg.ControlAllowed = func() bool { return false }
				}
				h.access.policy = func() (policyRow, bool) { return row, cfg.localControlAllowed() }
				inputMsg := inputwire.EncodeInput(inputwire.StampedEvent{Epoch: frame.Epoch, Event: input.Event{Kind: input.Key, Code: 4, Down: true}})
				if err := h.dispatch(ih, true, webrtc.DataChannelMessage{Data: inputMsg}); err != input.ErrPaused {
					t.Fatalf("input after denial: %v", err)
				}
				if err := h.dispatch(ih, true, sas); err != input.ErrPaused || calls != 1 {
					t.Fatalf("SAS after denial: err=%v calls=%d", err, calls)
				}
				if _, ok := h.issue(); ok || h.loginInputAllowed() || h.authorizedDesktop() != hostaccess.Unknown {
					t.Fatal("disabled control retained authority")
				}
			})
		}
	}
}

func TestPairedAccessRemembersDenialAcrossPause(t *testing.T) {
	host, _ := rendezvous.NewEphemeralIdentity()
	controller, _ := rendezvous.NewEphemeralIdentity()
	store, _ := pairStores(t, host, controller)
	rec, _, err := store.CheckAllowed(controller.DeviceID)
	if err != nil {
		t.Fatal(err)
	}
	policy := tempPolicy(t)
	dev := new(inputtest.Memory)
	cfg := PairedVideoHostConfig{Store: store, Policy: policy, Source: "pattern", Fixture: &videoFixture{}}
	h := &pairedHostInput{policy: policy, dev: dev}
	h.configureAccess(cfg, rec)
	ih := input.NewHost(dev, nil)
	h.activateEpoch(ih)
	defer h.endEpoch(ih)
	rect := input.Rect{Width: 128, Height: 64}
	if err := h.selected(rect, input.CursorSeparate); err != nil {
		t.Fatal(err)
	}
	if err := ih.SetView(input.ViewState{Focused: true}); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.issue(); !ok {
		t.Fatal("initial control grant missing")
	}
	h.suspend()
	// Both external CLI writes complete before the host next observes policy.
	if err := policy.set(true); err != nil {
		t.Fatal(err)
	}
	if err := policy.set(false); err != nil {
		t.Fatal(err)
	}
	if err := h.selected(rect, input.CursorSeparate); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.issue(); ok || !h.isRevoked() {
		t.Fatal("old reservation survived external revoke and allow")
	}
}

func TestPairedAccessExhaustionStaysClosed(t *testing.T) {
	h := new(pairedHostInput)
	h.access.state.Revision = ^uint64(0)
	h.invalidateLocked()
	h.invalidateLocked()
	if !h.access.exhausted || h.access.state.Revision != 0 || h.controlAvailable() || h.loginInputActive() {
		t.Fatal("revision recycled")
	}
}

func TestPairedAccessLoginActiveTracksGrantLifecycle(t *testing.T) {
	desktop, instance := hostOrdinaryDesktop, rand.Text()
	row := policyRow{}
	dev := new(inputtest.Memory)
	h := &pairedHostInput{dev: dev, access: pairedAccess{
		peer: rand.Text(), instance: instance, session: func() string { return instance }, desktop: func() string { return desktop },
		paired: func() bool { return true }, policy: func() (policyRow, bool) { return row, true },
	}}
	ih := input.NewHost(dev, nil)
	h.activateEpoch(ih)
	defer h.endEpoch(ih)
	rect := input.Rect{Width: 64, Height: 32}

	// Ordinary desktop: loginInputAllowed is true (policy), but loginInputActive MUST stay false.
	if err := h.selectedDesktop(hostaccess.UserDesktop, rect, input.CursorSeparate); err != nil {
		t.Fatal(err)
	}
	if !h.loginInputAllowed() || h.loginInputActive() {
		t.Fatalf("ordinary desktop allowed=%t active=%t", h.loginInputAllowed(), h.loginInputActive())
	}

	// Transition to LoginScreen: needsSelection is true; loginInputActive stays false until selectedDesktop(LoginScreen).
	desktop = hostLoginScreen
	if !h.needsSelection() || h.loginInputActive() {
		t.Fatalf("before login selection needsSelection=%t active=%t", h.needsSelection(), h.loginInputActive())
	}
	if err := h.selectedDesktop(hostaccess.LoginScreen, rect, input.CursorSeparate); err != nil {
		t.Fatal(err)
	}
	if !h.loginInputActive() || h.needsSelection() {
		t.Fatalf("on authorized login screen active=%t needsSelection=%t", h.loginInputActive(), h.needsSelection())
	}

	// Suspend or switch to Unknown/UserDesktop immediately clears loginInputActive.
	h.suspend()
	if h.loginInputActive() || !h.needsSelection() {
		t.Fatalf("after suspend active=%t needsSelection=%t", h.loginInputActive(), h.needsSelection())
	}
	if err := h.selectedDesktop(hostaccess.LoginScreen, rect, input.CursorSeparate); err != nil {
		t.Fatal(err)
	}
	desktop = hostDesktopUnknown
	h.refreshAccess()
	if h.loginInputActive() {
		t.Fatal("loginInputActive survived switch to unknown desktop")
	}
}

type loginReleaseDevice struct {
	inputtest.Memory
	authorized      func() bool
	releasedOnLogin bool
}

func (d *loginReleaseDevice) ReleaseAll() {
	if d.authorized() {
		d.releasedOnLogin = true
		d.Memory.ReleaseAll()
	}
}

func TestPairedInputReleasesLoginKeysAndButtonsBeforeInvalidatingGrant(t *testing.T) {
	desktop := hostLoginScreen
	row := policyRow{}
	h, ih, _ := newPairedSASFixture(t, &desktop, &row, true)
	dev := &loginReleaseDevice{authorized: h.loginInputActive}
	ih.SwitchDevice(dev)
	send := func(data []byte) error { return h.dispatch(ih, true, webrtc.DataChannelMessage{Data: data}) }
	tag, ok := h.issue()
	if !ok || send(inputwire.EncodePresented(input.Frame(tag))) != nil {
		t.Fatal("failed to present a fresh login frame")
	}
	for _, e := range []input.Event{
		{Kind: input.Key, Code: 4, Down: true},
		{Kind: input.Button, Code: 1, Down: true},
	} {
		if err := send(inputwire.EncodeInput(inputwire.StampedEvent{Epoch: tag.Epoch, Event: e})); err != nil {
			t.Fatal(err)
		}
	}
	if !h.loginInputActive() || dev.State().Neutral() {
		t.Fatal("expected a login grant with held input")
	}
	h.mu.Lock()
	h.invalidateLocked()
	h.mu.Unlock()
	if h.authorizedDesktop() != hostaccess.Unknown || !dev.releasedOnLogin || !dev.State().Neutral() {
		t.Fatalf("grant = %v, released on login = %t, neutral = %t", h.authorizedDesktop(), dev.releasedOnLogin, dev.State().Neutral())
	}
}

func TestSASDispatchResultRedactsServiceErrors(t *testing.T) {
	if got := sasDispatchResult(nil); got != "input: SAS request accepted" {
		t.Fatalf("result = %q", got)
	}
	if got := sasDispatchResult(errSASRateLimited); got != "input: SAS request rejected: rate limited" {
		t.Fatalf("result = %q", got)
	}
	if got := sasDispatchResult(errors.New("secret on host.example")); got != "input: SAS request rejected: service dispatch failed" {
		t.Fatalf("result = %q", got)
	}
}

func TestPairedAccessManagedRevocation(t *testing.T) {
	b := newRevocationBarrier(7, func() time.Duration { return time.Second }, nil, nil)
	s := testExecutionGrant()
	if !b.Publish(s) {
		t.Fatal("missing grant")
	}
	d := &HostDaemon{execution: b}
	cfg := PairedVideoHostConfig{Resident: d, ControlAllowed: func() bool {
		t.Fatal("consulted standalone policy")
		return false
	}}
	dev := new(inputtest.Memory)
	h := &pairedHostInput{dev: dev}
	// No peer store or policy reader is available to a managed worker.
	h.configureAccess(cfg, rendezvous.PeerRecord{DeviceID: s.Peer, Role: rendezvous.RoleController, Revoked: new(bool)})
	ih := input.NewHost(dev, nil)
	h.activateEpoch(ih)
	defer h.endEpoch(ih)
	if !cfg.localControlAllowed() || h.selected(input.Rect{Width: 64, Height: 32}, input.CursorSeparate) != nil {
		t.Fatal("managed capture or policy unavailable")
	}
	send := func(data []byte) error { return h.dispatch(ih, true, webrtc.DataChannelMessage{Data: data}) }
	if err := send(inputwire.EncodeView(input.ViewState{Focused: true})); err != nil {
		t.Fatal(err)
	}
	tag, ok := h.issue()
	if !ok || send(inputwire.EncodePresented(input.Frame(tag))) != nil || h.sharingRevision(nil) == 0 {
		t.Fatal("failed to establish managed presentation")
	}
	edge := inputwire.EncodeInput(inputwire.StampedEvent{Epoch: tag.Epoch, Event: input.Event{Kind: input.Key, Code: 4, Down: true}})
	if send(edge) != nil || dev.State().Neutral() {
		t.Fatal("positive input control failed")
	}
	h.sendSAS = func(context.Context) error {
		t.Fatal("revoked SAS reached dispatch")
		return nil
	}
	h.mu.Lock()
	pendingSAS, err := h.authorizeSASLocked(ih, webrtc.DataChannelMessage{Data: inputwire.EncodeSAS(tag.Epoch)})
	h.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	// A missing writer must leave the local gate closed.
	if d.SetControlAllowed(t.Context(), false) == nil || d.SetControlAllowed(t.Context(), true) == nil {
		t.Fatal("unpersisted restriction or unapproved expansion succeeded")
	}
	if pendingSAS(t.Context()) != input.ErrPaused || h.controlAvailable() || h.authorizedDesktop() != hostaccess.Unknown ||
		send(edge) != input.ErrPaused || !dev.State().Neutral() || h.sharingRevision(nil) != 0 {
		t.Fatal("revocation retained input, SAS, sharing or held keys")
	}
	if _, ok := h.issue(); ok || !h.isRevoked() || h.access.state.LocalDenyFloor != 8 {
		t.Fatal("input receipt survived denial")
	}
}

func TestHostDaemonManagedAdmission(t *testing.T) {
	b := newRevocationBarrier(7, func() time.Duration { return time.Second }, nil, nil)
	if !b.Publish(testExecutionGrant()) {
		t.Fatal("missing grant")
	}
	d := &HostDaemon{execution: b}
	var lease func()
	if d.reserveInbound("", &lease) == nil || lease != nil {
		t.Fatal("missing service admission acquired a local lease")
	}
	released := 0
	d.managedAdmission = func(reconnect bool) (func(), error) {
		if !d.mu.TryLock() {
			t.Fatal("service call under host mutex")
		}
		d.mu.Unlock()
		if reconnect {
			return nil, errors.New("maintenance owns admission")
		}
		return func() { released++ }, nil
	}
	if err := d.reserveInbound("", &lease); err != nil || lease == nil {
		t.Fatal("initial admission failed")
	}
	if err := d.reserveInbound("", &lease); err == nil || released != 0 || b.Allows(executeVideo) {
		t.Fatal("failed reconnect revived execution or released before cleanup")
	}
	lease()
	if released != 1 {
		t.Fatal("lost lifetime release")
	}
}

func TestPairedAccessManagedNeutralization(t *testing.T) {
	now := time.Second
	b := newRevocationBarrier(7, func() time.Duration { return now }, nil, nil)
	s := testExecutionGrant()
	s.Desktop = hostaccess.LoginScreen
	if !b.Publish(s) {
		t.Fatal("missing login grant")
	}
	dev := new(loginReleaseDevice)
	h := &pairedHostInput{dev: dev}
	dev.authorized = h.loginInputActive
	cfg := PairedVideoHostConfig{Resident: &HostDaemon{execution: b}}
	h.configureAccess(cfg, rendezvous.PeerRecord{DeviceID: s.Peer, Role: rendezvous.RoleController, Revoked: new(bool)})
	ih := input.NewHost(dev, nil)
	h.activateEpoch(ih)
	if err := h.selectedDesktop(hostaccess.LoginScreen, input.Rect{Width: 64, Height: 32}, input.CursorSeparate); err != nil {
		t.Fatal(err)
	}
	if err := ih.SetView(input.ViewState{Focused: true}); err != nil {
		t.Fatal(err)
	}
	tag, ok := h.issue()
	if !ok || ih.Presented(input.Frame(tag)) != nil {
		t.Fatal("missing managed login presentation")
	}
	key := inputwire.EncodeInput(inputwire.StampedEvent{Epoch: tag.Epoch, Event: input.Event{Kind: input.Key, Code: 4, Down: true}})
	if h.dispatch(ih, true, webrtc.DataChannelMessage{Data: key}) != nil || dev.State().Neutral() {
		t.Fatal("failed to hold key")
	}
	now = s.Lease.Deadline
	if h.loginInputActive() {
		t.Fatal("expired login grant")
	}
	h.endEpoch(ih)
	if !dev.releasedOnLogin || !dev.State().Neutral() || h.loginInputActive() {
		t.Fatal("expired grant either blocked neutralization or reopened after release")
	}
}
