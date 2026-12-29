package controller

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"sync"

	"github.com/pion/webrtc/v4"

	"landremote/internal/clientcore"
	"landremote/internal/rendezvous"
	wire "landremote/internal/rendezvous/displaywire"
	"landremote/internal/viewerwire"
)

const displayUnavailable = `{"ok":false,"error":"display_unavailable"}`

// These are native pixels in the requested orientation. Without insets the
// native caller supplies the exact target size (including a pre-cut safe area).
type safeInsets struct {
	Left   uint32 `json:"left"`
	Top    uint32 `json:"top"`
	Right  uint32 `json:"right"`
	Bottom uint32 `json:"bottom"`
}

type superScreenMode struct {
	Width           uint32     `json:"width"`
	Height          uint32     `json:"height"`
	DPI             uint32     `json:"dpi"`
	Orientation     string     `json:"orientation"`
	CutoutAvoidance bool       `json:"cutout_avoidance"`
	SafeArea        safeInsets `json:"mobile_safe_area"`
}

func (m superScreenMode) target() (uint32, uint32, bool) {
	w, h, a := m.Width, m.Height, m.SafeArea
	switch m.Orientation {
	case "follow":
	case "portrait":
		if w > h {
			return 0, 0, false
		}
	case "landscape":
		if h > w {
			return 0, 0, false
		}
	default:
		return 0, 0, false
	}
	if uint64(a.Left)+uint64(a.Right) >= uint64(w) || uint64(a.Top)+uint64(a.Bottom) >= uint64(h) {
		return 0, 0, false
	}
	if m.CutoutAvoidance {
		w -= a.Left + a.Right
		h -= a.Top + a.Bottom
	}
	return w, h, wire.ValidMobileDisplayMode(w, h, m.DPI)
}

type displayPreference struct {
	Enabled   bool             `json:"enabled"`
	OnConnect *superScreenMode `json:"on_connect,omitempty"`
}

type displayAction struct {
	mode     *superScreenMode
	remember *bool
	restore  bool
}

func parseSuperScreen(f map[string]json.RawMessage) (displayAction, bool) {
	var a displayAction
	var m superScreenMode
	var enabled bool
	if f["enabled"] == nil {
		return a, false
	}
	for k, raw := range f {
		if string(raw) == "null" {
			return a, false
		}
		var value any
		switch k {
		case "enabled":
			value = &enabled
		case "width":
			value = &m.Width
		case "height":
			value = &m.Height
		case "dpi":
			value = &m.DPI
		case "orientation":
			value = &m.Orientation
		case "cutout_avoidance":
			value = &m.CutoutAvoidance
		case "remember":
			value = &a.remember
		case "mobile_safe_area":
			var sides map[string]json.RawMessage
			if viewerwire.DecodeStrictJSON(raw, &m.SafeArea) != nil || json.Unmarshal(raw, &sides) != nil || len(sides) != 4 {
				return a, false
			}
			for _, v := range sides {
				if string(v) == "null" {
					return a, false
				}
			}
			continue
		default:
			return a, false
		}
		if json.Unmarshal(raw, value) != nil {
			return a, false
		}
	}
	if !enabled && m.Width == 0 && m.Height == 0 && m.DPI == 0 && m.SafeArea == (safeInsets{}) {
		return a, m.Orientation == "" || m.Orientation == "portrait" || m.Orientation == "landscape" || m.Orientation == "follow"
	}
	_, _, ok := m.target()
	if enabled {
		a.mode = &m
	}
	return a, ok && f["dpi"] != nil
}

// A bare toggle overrides the next desktop control connect. An explicit
// peer_id saves the toggle for that confirmed pairing. Neither enables a
// virtual monitor without a separately confirmed set_super_screen command.
func (c *Client) setDisplayEnabled(f map[string]json.RawMessage) string {
	var enabled *bool
	if json.Unmarshal(f["enabled"], &enabled) != nil || enabled == nil {
		return invalid
	}
	var id string
	if len(f) != 1 && (len(f) != 2 || json.Unmarshal(f["peer_id"], &id) != nil || !deviceID(id)) {
		return invalid
	}
	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		return closed
	}
	if c.sink != nil || c.activePeer != "" || c.managing {
		c.mu.Unlock()
		return busy
	}
	if id == "" {
		c.nextDisplay = enabled
		c.mu.Unlock()
		return success
	}
	store := c.store
	if store == nil {
		c.mu.Unlock()
		return failure(errSecretUnavailable)
	}
	c.managing = true
	c.work.Add(1)
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.managing = false
		c.mu.Unlock()
		c.work.Done()
	}()
	record, pref, err := store.allowedPeer(id)
	if err != nil {
		return failure(err)
	}
	pref.Enabled = *enabled
	if err := store.saveDisplay(record, pref); err != nil {
		return failure(err)
	}
	c.mu.Lock()
	c.nextDisplay = nil
	c.mu.Unlock()
	return success
}

func (c *Client) displayRequest(cmd string, fields map[string]json.RawMessage) string {
	var a displayAction
	switch cmd {
	case "set_display_enabled":
		return c.setDisplayEnabled(fields)
	case "set_super_screen":
		var ok bool
		a, ok = parseSuperScreen(fields)
		if !ok {
			return invalid
		}
	case "restore_display", "get_display_state":
		if len(fields) != 0 {
			return invalid
		}
		a.restore = cmd == "restore_display"
	}
	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		return closed
	}
	var d *displayControl
	if c.foreground && c.sink != nil && !c.sink.stopped && c.sink.control {
		d = c.sink.display
	}
	c.work.Add(1)
	c.mu.Unlock()
	defer c.work.Done()
	if cmd == "get_display_state" {
		return d.snapshot("")
	}
	if d == nil {
		return displayUnavailable
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sendLocked(a)
}

// A display controller belongs to a single sink, never the next connection.
// Its lock serializes requests and result correlation, not native callbacks.
type displayControl struct {
	mu        sync.Mutex
	sink      *videoSink
	record    rendezvous.PeerRecord
	pref      displayPreference
	send      func(wire.Message) error
	state     *wire.State
	switching bool
	pendingID string
	pending   displayAction
	mode      superScreenMode
	lastError string
}

// BindDisplay is invoked only after the final signed capability and both
// reciprocal path proofs. Creating the second DCEP channel here ensures an
// Answer downgrade cannot open an unsolicited channel on the host.
func (p *inputPeer) BindDisplay(onSwitch func(bool, uint64, uint64) error) error {
	d := p.displayControl
	if !p.display || d == nil || onSwitch == nil || !p.InputBound() {
		return clientcore.ErrNegotiation
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.send != nil {
		return clientcore.ErrNegotiation
	}
	dc, err := p.pc.CreateDataChannel(wire.ChannelLabel, nil)
	if err != nil {
		return err
	}
	bound := func() bool { return p.InputBound() && p.channelBound(dc, wire.ChannelLabel) }
	d.send = func(m wire.Message) error {
		b, err := json.Marshal(m)
		if err != nil || len(b) > wire.MaxMessage || !bound() || dc.BufferedAmount() > wire.MaxMessage {
			return clientcore.ErrClosed
		}
		return dc.Send(b)
	}
	dc.OnClose(p.stop)
	dc.OnError(func(error) { p.stop() })
	dc.OnMessage(func(raw webrtc.DataChannelMessage) {
		var m wire.Message
		if raw.IsString || len(raw.Data) > wire.MaxMessage || !bound() || jsonv2.Unmarshal(raw.Data, &m) != nil || len(m.RequestID) > 128 {
			p.stop()
			return
		}
		if m.Type == "display_switching" || m.Type == "display_resuming" {
			if onSwitch(m.Type == "display_switching", m.SourceRevision, m.DisplayRevision) != nil {
				p.stop()
				return
			}
		}
		d.receive(m)
	})
	return nil
}

func (d *displayControl) sendLocked(a displayAction) string {
	c := d.sink.owner
	c.mu.Lock()
	active := !c.closing && c.foreground && c.sink == d.sink && !d.sink.stopped
	c.mu.Unlock()
	if !active || d.send == nil || d.state == nil || d.state.PendingUnlock {
		return displayUnavailable
	}
	if d.switching || d.pendingID != "" {
		return busy
	}
	var msg wire.Message
	switch {
	case a.restore:
		msg.Type = "display_restore"
	case a.mode == nil:
		msg.Type = "display_super_screen_set"
		msg.SuperScreen = &wire.SuperScreen{}
	default:
		if !d.state.SuperScreenSupported {
			return displayUnavailable
		}
		w, h, ok := a.mode.target()
		if !ok {
			return invalid
		}
		dpi := a.mode.DPI
		if d.state.SuperScreenActive {
			msg.Type = "display_apply"
			msg.Apply = &wire.Apply{Width: w, Height: h, DPIPercent: dpi, DPIRecommended: dpi == 0}
		} else {
			msg.Type = "display_super_screen_set"
			msg.SuperScreen = &wire.SuperScreen{Enabled: true, Width: w, Height: h, DPIPercent: dpi, DPIRecommended: dpi == 0}
		}
	}
	id, err := rendezvous.RandomHex(16)
	if err != nil {
		return displayUnavailable
	}
	msg.RequestID = id
	if d.send(msg) != nil {
		return displayUnavailable
	}
	d.pendingID, d.pending, d.lastError = id, a, ""
	// A lost reply (for example when the user disconnects immediately
	// after restore) must not re-enable the display on the next connection.
	if d.pref.OnConnect != nil && (a.mode == nil || a.remember != nil && !*a.remember) {
		d.rememberLocked(nil)
	}
	return success
}

func (d *displayControl) rememberLocked(mode *superScreenMode) {
	c := d.sink.owner
	c.mu.Lock()
	store := c.store
	c.mu.Unlock()
	pref := displayPreference{Enabled: true, OnConnect: mode}
	if store == nil || store.saveDisplay(d.record, pref) != nil {
		d.lastError = "store_error"
		return
	}
	d.pref = pref
}

func (d *displayControl) receive(m wire.Message) {
	d.mu.Lock()
	changed := d.updateLocked(m)
	d.mu.Unlock()
	if changed {
		d.notify()
	}
}

func (d *displayControl) notify() {
	c := d.sink.owner
	if e := c.acquire(d.sink); e != nil {
		defer c.release()
		if raw := d.snapshot("display_state"); raw != "" {
			e.OnState(raw)
		}
	}
}

func (d *displayControl) updateLocked(m wire.Message) bool {
	switch m.Type {
	case "display_switching", "display_resuming":
		d.switching = m.Type == "display_switching"
	case "display_state":
		if m.State == nil {
			return false
		}
		first := d.state == nil
		d.state = m.State
		if !m.State.SuperScreenActive {
			d.mode = superScreenMode{}
		}
		if first && m.StartupPending {
			_ = d.send(wire.Message{Type: "display_ready"})
		}
		// Replay only once on a later connection, even if the host reports
		// the same state repeatedly or the virtual provider disappears.
		if first && d.pref.Enabled && d.pref.OnConnect != nil && m.State.SuperScreenSupported && !m.State.SuperScreenActive && !m.State.SuperScreenPendingRestore {
			if d.sendLocked(displayAction{mode: d.pref.OnConnect}) != success {
				d.lastError = "display_unavailable"
			}
		}
	case "display_result":
		r := m.Result
		if r == nil || d.pendingID == "" || d.pendingID != m.RequestID {
			return false
		}
		if r.State != nil {
			d.state = r.State
		}
		if r.Deferred {
			return true
		}
		a := d.pending
		d.pendingID, d.pending = "", displayAction{}
		if !r.OK || a.mode != nil && (r.State == nil || !r.State.SuperScreenActive) {
			d.lastError = "display_failed"
			return true
		}
		if a.mode != nil {
			d.mode = *a.mode
		} else {
			d.mode = superScreenMode{}
		}
		if a.mode != nil && a.remember != nil && *a.remember {
			d.rememberLocked(a.mode)
		}
	default:
		return false
	}
	return true
}

type displayMode struct {
	Width        uint32   `json:"width"`
	Height       uint32   `json:"height"`
	RefreshRates []uint32 `json:"refresh_rates_hz"`
}

type displayState struct {
	OK                bool          `json:"ok"`
	Event             string        `json:"event,omitempty"`
	Available         bool          `json:"available"`
	SuperScreenActive bool          `json:"super_screen_active"`
	SudoVDAInstalled  bool          `json:"sudovda_installed"`
	CurrentWidth      uint32        `json:"current_width"`
	CurrentHeight     uint32        `json:"current_height"`
	CurrentHz         uint32        `json:"current_hz"`
	CurrentDPI        uint32        `json:"current_dpi"`
	RecommendedDPI    uint32        `json:"recommended_dpi"`
	Modes             []displayMode `json:"modes"`
	DPIOptions        []uint32      `json:"dpi_options"`
	Orientation       string        `json:"orientation"`
	Switching         bool          `json:"switching"`
	EncodedWidth      uint32        `json:"encoded_width"`
	EncodedHeight     uint32        `json:"encoded_height"`
	UserPinnedDPI     uint32        `json:"user_pinned_dpi"`
	CutoutAvoidance   bool          `json:"cutout_avoidance"`
	MobileSafeArea    safeInsets    `json:"mobile_safe_area"`
	Remembered        bool          `json:"remembered"`
	LastError         string        `json:"last_error,omitempty"`
}

func (d *displayControl) snapshot(event string) string {
	s := displayState{OK: true, Event: event, Orientation: "follow"}
	if d != nil {
		d.mu.Lock()
		defer d.mu.Unlock()
		if event != "" && d.state == nil {
			return ""
		}
		if h := d.state; h != nil {
			s.Available = !h.PendingUnlock
			s.SuperScreenActive, s.SudoVDAInstalled = h.SuperScreenActive, h.SuperScreenSupported
			s.CurrentWidth, s.CurrentHeight, s.CurrentHz = h.CurrentMode.Width, h.CurrentMode.Height, h.CurrentMode.RefreshHz
			s.CurrentDPI, s.RecommendedDPI, s.DPIOptions = h.DPI.CurrentPercent, h.DPI.RecommendedPercent, h.DPI.AvailablePercents
			for _, m := range h.Resolutions {
				s.Modes = append(s.Modes, displayMode{m.Width, m.Height, m.RefreshRatesHz})
			}
			if s.CurrentWidth > 0 && s.CurrentHeight > 0 {
				s.Orientation = "landscape"
				if s.CurrentHeight > s.CurrentWidth {
					s.Orientation = "portrait"
				}
			}
		}
		s.Switching = d.switching || d.pendingID != ""
		s.UserPinnedDPI, s.CutoutAvoidance, s.MobileSafeArea = d.mode.DPI, d.mode.CutoutAvoidance, d.mode.SafeArea
		s.Remembered = d.pref.OnConnect != nil
		s.LastError = d.lastError
		c := d.sink.owner
		c.mu.Lock()
		s.EncodedWidth, s.EncodedHeight = d.sink.config.VisibleW, d.sink.config.VisibleH
		c.mu.Unlock()
	}
	// JSON v2 emits empty arrays rather than null when no modes are known.
	raw, _ := jsonv2.Marshal(s)
	return string(raw)
}
