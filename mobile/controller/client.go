package controller

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"

	"landremote/internal/clientcore"
	"landremote/internal/inputwire"
	"landremote/internal/media"
	"landremote/internal/rendezvous"
	"landremote/internal/viewerwire"
)

type Client struct {
	mu                  sync.Mutex
	events              Events
	runtime             *clientcore.Runtime
	sink                *videoSink
	foreground, closing bool
	callbacks           int
	drained, done       chan struct{}
	hardware            clientcore.DecodeLimits
	render              media.PresentAttestationCaps
	profile             string
	store               *mobileStore
	ports               *livePorts
	mediaPrefs          *mediaPrefs
	audioEvents         AudioEvents
	audioEnabled        bool
	audioMuted          bool
	nextDisplay         *bool // one explicit override, consumed by the next control connect
	nextTransfer        bool  // explicit, one control connection only
	network             *networkAuthority
	networkRevision     uint64 // advances on every approval and explicit revocation
	ctx                 context.Context
	cancel              context.CancelFunc
	work                sync.WaitGroup
	managing            bool
	activePeer          string // reserved through BYE and transport shutdown
	statusCache         peerStatusCache
	statusGuard         *rendezvous.ReplayGuard
}

// A Go platform adapter can wrap the native Events proxy and supply an
// authenticated stack without adding Go-only types to the bound interface.
type portProvider interface {
	OpenControllerPorts(stateDir string) (clientcore.Ports, error)
}

// NewClient never creates a pairing or a plaintext identity. A standalone
// native proxy can configure and inspect the client before ports are wired.
func NewClient(stateDir string, events Events) (*Client, error) {
	if err := validateClient(stateDir, events); err != nil {
		return nil, err
	}
	var ports clientcore.Ports
	if provider, ok := events.(portProvider); ok {
		var err error
		ports, err = provider.OpenControllerPorts(stateDir)
		if err != nil {
			return nil, err
		}
	}
	return newClient(events, ports), nil
}

// NewClientWithSecrets opens an authenticated controller. The platform
// must keep the same protected secret namespace across restarts.
func NewClientWithSecrets(stateDir string, secrets SecretStore, events Events) (*Client, error) {
	if err := validateClient(stateDir, events); err != nil {
		return nil, err
	}
	store, err := openStore(stateDir, secrets)
	if err != nil {
		return nil, err
	}
	prefs := newMediaPrefs()
	live := &livePorts{prefs: prefs}
	c := newClient(events, clientcore.Ports{
		Identity: store.identity, Secrets: &store.secrets, Repository: store,
		Policy: live, Signal: live, Factory: peerFactory{live: live},
	})
	c.store, c.ports, c.mediaPrefs = store, live, prefs
	return c, nil
}

func validateClient(stateDir string, events Events) error {
	if events == nil || strings.TrimSpace(stateDir) == "" || strings.IndexByte(stateDir, 0) >= 0 {
		return errors.New("controller: state directory and events required")
	}
	return nil
}

func newClient(events Events, ports clientcore.Ports) *Client {
	ctx, cancel := context.WithCancel(context.Background())
	return &Client{events: events, runtime: clientcore.NewRuntime(ports), ctx: ctx, cancel: cancel,
		mediaPrefs: newMediaPrefs(),
		network:    newAuthority(0, nil), drained: make(chan struct{}), done: make(chan struct{})}
}

func (c *Client) status() string {
	c.mu.Lock()
	state := "idle"
	if c.closing {
		select {
		case <-c.done:
			state = "closed"
		default:
			state = "closing"
		}
	} else if c.managing {
		state = "managing"
	} else if s := c.runtime.Current(); s != nil {
		state = string(s.State())
		if state == "closed" {
			state = "closing"
		}
	} else if c.activePeer != "" {
		state = "closing"
		if c.sink != nil && !c.sink.stopped {
			state = "connecting"
		}
	}
	viewOnly := c.sink == nil || !c.sink.control
	foreground, profile, verified := c.foreground, c.profile, c.hardware.Verified
	c.mu.Unlock()
	data, _ := json.Marshal(struct {
		OK         bool   `json:"ok"`
		State      string `json:"state"`
		ReadOnly   bool   `json:"read_only"`
		Foreground bool   `json:"foreground"`
		Profile    string `json:"profile"`
		Verified   bool   `json:"verified"`
	}{true, state, viewOnly, foreground, profile, verified})
	return string(data)
}

const (
	invalid  = `{"ok":false,"error":"invalid_request"}`
	closed   = `{"ok":false,"error":"closed"}`
	readOnly = `{"ok":false,"error":"read_only"}`
	busy     = `{"ok":false,"error":"busy"}`
	success  = `{"ok":true}`
)

// Request accepts a command and its specific arguments. set_network installs
// a newer native network approval, or revokes it with null. configure_signal
// accepts wss://, tcp-tls:// or signed-only tcp:// endpoints, and "" resets
// the override. import_signal_config takes a desktop bundle as a JSON string.
// A pair host_hint can pin the expected host ID or specify a one-time
// direct host:port. Run pairing off the UI thread and call confirm_pair only
// after comparing the returned SAS with the host. No command changes
// host permissions. Errors never echo credentials or native diagnostics.
func (c *Client) Request(requestJSON string) string {
	if len(requestJSON) > viewerwire.MaxJSON {
		return invalid
	}
	var fields map[string]json.RawMessage
	if viewerwire.DecodeStrictJSON([]byte(requestJSON), &fields) != nil {
		return invalid
	}
	var cmd string
	if json.Unmarshal(fields["command"], &cmd) != nil {
		return invalid
	}
	delete(fields, "command")
	c.mu.Lock()
	stopped := c.closing
	c.mu.Unlock()
	if stopped && cmd != "status" {
		return closed
	}
	switch cmd {
	case "status":
		if len(fields) != 0 {
			return invalid
		}
		return c.status()
	case "probe_peer_statuses":
		if len(fields) != 0 {
			return invalid
		}
		return c.probePeerStatuses()
	case "stats":
		if len(fields) != 0 {
			return invalid
		}
		return c.sessionStats()
	case "set_media_prefs":
		return c.setMediaPrefs(fields)
	case "set_audio":
		return c.setAudio(fields)
	case "set_display_enabled", "set_super_screen", "restore_display", "get_display_state":
		return c.displayRequest(cmd, fields)
	case "set_transfer_enabled", "transfer_list_dir", "transfer_upload", "transfer_download", "transfer_cancel", "transfer_status":
		return c.transferRequest(cmd, fields)
	case "set_network":
		if len(fields) != 1 {
			return invalid
		}
		return c.setNetwork(fields["network"])
	case "disconnect":
		if len(fields) != 0 {
			return invalid
		}
		c.disconnect()
	case "set_budget":
		var h clientcore.DecodeLimits
		if len(fields) != 1 || viewerwire.DecodeStrictJSON(fields["budget"], &h) != nil {
			return invalid
		}
		b, err := clientcore.IntersectBudget(h, clientcore.DecodeLimits{}, clientcore.DecodeLimits{}, clientcore.DecodeLimits{})
		if err != nil {
			return `{"ok":false,"error":"unverified_budget"}`
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.closing {
			return closed
		}
		if c.sink != nil || c.activePeer != "" {
			return busy
		}
		c.hardware = h
		data, _ := json.Marshal(struct {
			OK     bool                    `json:"ok"`
			Budget clientcore.DecodeBudget `json:"budget"`
		}{true, b})
		return string(data)
	case "set_profile":
		var profile *string
		if len(fields) != 1 || json.Unmarshal(fields["profile"], &profile) != nil || profile == nil || len(*profile) > 128 || strings.ContainsAny(*profile, "\r\n\x00") {
			return invalid
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.closing {
			return closed
		}
		if c.sink != nil || c.activePeer != "" || c.managing {
			return busy
		}
		if c.profile != *profile {
			c.statusCache = peerStatusCache{}
			c.profile = *profile
		}
	case "connect":
		var peer string
		if json.Unmarshal(fields["peer"], &peer) != nil || peer == "" {
			return invalid
		}
		switch {
		case len(fields) == 1 || len(fields) == 2 && string(fields["read_only"]) == "true":
			return c.connect(peer, false)
		case len(fields) == 3 && string(fields["read_only"]) == "false" && string(fields["control_mode"]) == `"desktop"`:
			return c.connect(peer, true)
		default:
			return invalid
		}
	case "set_render_caps", "submit_foreground", "bind_text_target", "cancel_text_target":
		return c.controlRequest(cmd, fields)
	case "configure_signal", "get_signal_config", "import_signal_config", "list_peers", "upsert_peer", "revoke_peer", "confirm_pair", "pair":
		return c.manage(cmd, fields)
	case "submit_present":
		if len(fields) != 1 {
			return invalid
		}
		r, err := viewerwire.DecodePresentReceipt(fields["present"])
		if err != nil || c.post(clientcore.ViewerEvent{Present: &r}) != nil {
			return `{"ok":false,"error":"invalid_present"}`
		}
	case "submit_touch_tap":
		var x, y *float64
		if len(fields) != 2 || json.Unmarshal(fields["x"], &x) != nil || json.Unmarshal(fields["y"], &y) != nil || x == nil || y == nil || *x < 0 || *y < 0 {
			return invalid
		}
		return readOnly
	case "submit_text_commit":
		if len(fields) != 1 {
			return c.controlRequest(cmd, fields)
		}
		var text string
		if len(fields) != 1 || json.Unmarshal(fields["text"], &text) != nil || inputwire.ValidateSafeTextInput([]byte(text)) != nil {
			return invalid
		}
		return readOnly
	default:
		return invalid
	}
	return success
}

func deviceID(s string) bool {
	if len(s) != 64 || s != strings.ToLower(s) {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func stringArgs(fields map[string]json.RawMessage, allowed ...string) (map[string]string, bool) {
	args := make(map[string]string, len(fields))
	for _, name := range allowed {
		if raw, ok := fields[name]; ok {
			var value *string
			if json.Unmarshal(raw, &value) != nil || value == nil {
				return nil, false
			}
			args[name] = *value
		}
	}
	return args, len(args) == len(fields)
}

func failure(err error) string {
	switch {
	case err == nil:
		return success
	case errors.Is(err, errInvalidRequest):
		return invalid
	case errors.Is(err, errSecretUnavailable):
		return `{"ok":false,"error":"secret_store_unavailable"}`
	case errors.Is(err, errStoreLocked):
		return `{"ok":false,"error":"store_locked"}`
	case errors.Is(err, errSASUnconfirmed):
		return `{"ok":false,"error":"sas_unconfirmed"}`
	case errors.Is(err, rendezvous.ErrPeerRevoked):
		return `{"ok":false,"error":"peer_revoked"}`
	case errors.Is(err, rendezvous.ErrPeerUnknown):
		return `{"ok":false,"error":"peer_unknown"}`
	case errors.Is(err, rendezvous.ErrNoSignalProfile):
		return `{"ok":false,"error":"signal_unavailable"}`
	case errors.Is(err, clientcore.ErrBusy):
		return busy
	case errors.Is(err, clientcore.ErrPorts):
		return `{"ok":false,"error":"platform_unavailable"}`
	case errors.Is(err, context.Canceled), errors.Is(err, clientcore.ErrClosed):
		return closed
	default:
		return `{"ok":false,"error":"store_error"}`
	}
}

const (
	pairCodeInvalid   = `{"ok":false,"error":"pair_code_invalid"}`
	pairNetworkDenied = `{"ok":false,"error":"pair_network_denied"}`
)

// Never return server text, endpoint details or native errors over the bridge.
func pairFailure(err error) string {
	switch {
	case errors.Is(err, rendezvous.ErrEgressDenied), errors.Is(err, rendezvous.ErrEgressUnverified),
		errors.Is(err, os.ErrPermission), errors.Is(err, context.Canceled):
		return pairNetworkDenied
	case errors.Is(err, errPairRejected), errors.Is(err, rendezvous.ErrWrongRecipient):
		return pairCodeInvalid
	case errors.Is(err, rendezvous.ErrBadSignature), errors.Is(err, rendezvous.ErrClockSkew),
		errors.Is(err, rendezvous.ErrReplayedNonce), errors.Is(err, rendezvous.ErrStaleEpoch):
		return `{"ok":false,"error":"pair_failed"}`
	}
	switch rendezvous.ClassifyTransportError(err) {
	case rendezvous.FailureCredential:
		return `{"ok":false,"error":"pair_auth_failed"}`
	case rendezvous.FailureSecurity:
		return `{"ok":false,"error":"pair_tls_failed"}`
	case rendezvous.FailureAvailability, rendezvous.FailureNetwork:
		return `{"ok":false,"error":"pair_timeout"}`
	}
	if errors.Is(err, errStoreLocked) || errors.Is(err, errSecretUnavailable) || errors.Is(err, rendezvous.ErrNoSignalProfile) {
		return failure(err)
	}
	// pairReplyError and VerifyPairMessage expose these exact errors without sentinels.
	switch err.Error() {
	case "pair failed: pair_slot_not_found", "pair failed: invalid_pair_join",
		"pair: invalid pairing code MAC", "pair: pairing code authentication failed":
		return pairCodeInvalid
	}
	return `{"ok":false,"error":"pair_failed"}`
}

// Serialize pairing and changes to the trust store. Neither network I/O
// nor calls into the native secret store run under the callback lock.
func (c *Client) manage(cmd string, fields map[string]json.RawMessage) string {
	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		return closed
	}
	if c.store == nil {
		c.mu.Unlock()
		return failure(errSecretUnavailable)
	}
	if c.managing || c.activePeer != "" && (cmd == "configure_signal" || cmd == "import_signal_config" || cmd == "pair") {
		c.mu.Unlock()
		return busy
	}
	c.managing = true
	c.work.Add(1)
	profile, network := c.profile, c.network
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if cmd != "list_peers" && cmd != "get_signal_config" {
			c.statusCache = peerStatusCache{}
		}
		c.managing = false
		c.mu.Unlock()
		c.work.Done()
	}()

	s := c.store
	if err := s.checkUnlocked(); err != nil {
		return failure(err)
	}
	if c.ctx.Err() != nil {
		return closed
	}
	switch cmd {
	case "configure_signal":
		args, ok := stringArgs(fields, "url", "cert_pin", "token")
		if _, present := args["url"]; !ok || !present {
			return invalid
		}
		return failure(s.configureSignal(signalSettings{URL: args["url"], CertPin: args["cert_pin"]}, args["token"], false))
	case "get_signal_config":
		if len(fields) != 0 {
			return invalid
		}
		return s.signalSummary()
	case "import_signal_config":
		args, ok := stringArgs(fields, "bundle", "token")
		if !ok {
			return invalid
		}
		cfg, err := importedSignal([]byte(args["bundle"]))
		if err != nil {
			return invalid
		}
		token, supplied := args["token"]
		return failure(s.configureSignal(cfg, token, !supplied))
	case "list_peers":
		if len(fields) != 0 {
			return invalid
		}
		peers, pending, err := s.directory()
		if err != nil {
			return failure(err)
		}
		data, _ := json.Marshal(struct {
			OK         bool                    `json:"ok"`
			DeviceID   string                  `json:"device_id"`
			Peers      []rendezvous.PeerRecord `json:"peers"`
			PendingSAS map[string]string       `json:"pending_sas,omitempty"`
		}{true, s.identity.DeviceID, peers, pending})
		return string(data)
	case "upsert_peer":
		var peer rendezvous.PeerRecord
		var members map[string]json.RawMessage
		if len(fields) != 1 || viewerwire.DecodeStrictJSON(fields["peer"], &peer) != nil ||
			json.Unmarshal(fields["peer"], &members) != nil {
			return invalid
		}
		for _, raw := range members {
			if string(raw) == "null" {
				return invalid
			}
		}
		if err := s.Upsert(peer); err != nil {
			return failure(err)
		}
		c.stopPeer(peer.DeviceID)
	case "revoke_peer", "confirm_pair":
		args, ok := stringArgs(fields, "peer_id")
		id := args["peer_id"]
		if !ok || !deviceID(id) {
			return invalid
		}
		if cmd == "confirm_pair" {
			return failure(s.confirmPair(id))
		}
		if _, err := s.SetRevoked(id, true, 0); err != nil {
			return failure(err)
		}
		c.stopPeer(id)
	case "pair":
		args, ok := stringArgs(fields, "code", "host_hint")
		code, hint := args["code"], args["host_hint"]
		if _, present := args["code"]; !ok || !present || len(code) > 64 ||
			strings.IndexFunc(code, unicode.IsControl) >= 0 || len(hint) > 260 ||
			hint != "" && !deviceID(hint) && !rendezvous.ValidDirectPairAddr(hint) {
			return invalid
		}
		if _, err := rendezvous.NormalizePairCode(code); err != nil {
			return pairCodeInvalid
		}
		ctx, cancel := context.WithTimeout(c.ctx, 15*time.Second)
		defer cancel()
		stop := context.AfterFunc(network.ctx, cancel)
		defer stop()
		result, err := s.pair(ctx, network, profile, code, hint)
		if err != nil {
			if c.ctx.Err() != nil {
				return closed
			}
			if network.ctx.Err() != nil {
				return pairNetworkDenied
			}
			if ctx.Err() != nil {
				err = ctx.Err()
			}
			return pairFailure(err)
		}
		if err = s.checkUnlocked(); err != nil {
			return failure(err)
		}
		if c.ctx.Err() != nil {
			return closed
		}
		if network.ctx.Err() != nil {
			return pairNetworkDenied
		}
		if err = s.pairPeer(result.Peer, result.SAS); err != nil {
			return failure(err)
		}
		data, _ := json.Marshal(struct {
			OK     bool   `json:"ok"`
			PeerID string `json:"peer_id"`
			SAS    string `json:"sas"`
		}{true, result.Peer.DeviceID, result.SAS})
		return string(data)
	default:
		return invalid
	}
	return success
}

func (c *Client) connect(peer string, control bool) string {
	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		return closed
	}
	revision := c.networkRevision
	c.work.Add(1)
	c.mu.Unlock()
	defer c.work.Done()

	var record rendezvous.PeerRecord
	var pref displayPreference
	if c.store != nil {
		if !deviceID(peer) {
			return invalid
		}
		// Report revocation synchronously even while a retired session
		// is still draining. The worker repeats this check at each flight.
		var err error
		record, pref, err = c.store.allowedPeer(peer)
		if err != nil {
			return failure(err)
		}
	}
	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		return closed
	}
	// The native secret store may yield to a network change while checking
	// trust. A request for the original path cannot adopt a new one.
	if revision != c.networkRevision || c.network.ctx.Err() != nil {
		c.mu.Unlock()
		return failure(rendezvous.ErrNoSignalProfile)
	}
	if c.sink != nil || c.activePeer != "" || c.managing {
		c.mu.Unlock()
		return busy
	}
	if !c.foreground || !c.hardware.Verified {
		c.mu.Unlock()
		return `{"ok":false,"error":"not_ready"}`
	}
	if control && (!c.render.ReliableRenderReceipt || !c.render.SupportsReorderID) {
		c.mu.Unlock()
		return `{"ok":false,"error":"uncertified_render"}`
	}
	sink := newSink(c, c.hardware)
	sink.control, sink.render = control, c.render
	c.sink = sink
	c.activePeer = peer
	network := c.network
	req := clientcore.Request{PeerID: peer, ProfileID: c.profile, Hardware: c.hardware, Sink: sink, ReadOnly: !control, Audio: c.audioEnabled}
	if control {
		req.ControlMode = "desktop"
		req.PresentAttestationCaps = c.render
		req.OnControl = sink.controlEvent
		req.Display = pref.Enabled
		if c.nextDisplay != nil {
			req.Display, c.nextDisplay = *c.nextDisplay, nil
		}
		if req.Display {
			sink.display = &displayControl{sink: sink, record: record, pref: pref}
		}
		req.FileTransfer, c.nextTransfer = c.nextTransfer, false
		if req.FileTransfer {
			namespace := peer + "/" + decimal(uint64(record.PairedAt)) + "/" + decimal(record.RevokedEpoch)
			if c.store != nil {
				namespace += "/" + c.store.identity.DeviceID
			}
			sink.transfer = newTransferControl(c.ctx, namespace)
		}
	}
	c.mu.Unlock()

	release := func() {
		if sink.transfer != nil {
			sink.transfer.close()
		}
		if c.ports != nil {
			c.ports.close()
		}
		c.mu.Lock()
		c.activePeer = ""
		c.mu.Unlock()
	}
	var session *clientcore.Session
	var err error
	if c.store != nil {
		err = c.ports.open(c.ctx, network, c.store, &req, sink)
	}
	c.mu.Lock()
	if err == nil {
		if c.closing || sink.stopped {
			err = clientcore.ErrClosed
		} else {
			session, err = c.runtime.Start(c.ctx, req)
		}
	}
	c.mu.Unlock()
	if err != nil {
		sink.Close()
		release()
		return failure(err)
	}
	c.work.Go(func() {
		err := session.Wait()
		release()
		if err != nil {
			if e := c.acquire(nil); e != nil {
				e.OnError("session_failed", "Video session ended")
				c.release()
			}
		}
		c.notify()
	})
	c.notify()
	return success
}

func (c *Client) disconnect() {
	c.stopPeer("")
}

func (c *Client) stopPeer(id string) {
	c.mu.Lock()
	if c.closing || id != "" && c.activePeer != id {
		c.mu.Unlock()
		return
	}
	session := c.runtime.Current()
	if c.sink != nil {
		c.sink.stopLocked()
	}
	c.mu.Unlock()
	if session != nil {
		session.BeginClose()
	}
}

func (c *Client) SetForeground(active bool) error {
	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		return clientcore.ErrClosed
	}
	c.foreground = active
	session := c.runtime.Current()
	if !active && c.sink != nil {
		c.sink.stopLocked()
	}
	c.mu.Unlock()
	if !active && session != nil {
		session.BeginClose()
	}
	c.notify()
	return nil
}

// Close fences entry synchronously. When called during a callback it
// schedules the drain instead of waiting for the callback's own ticket.
func (c *Client) Close() error {
	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		return nil
	}
	c.closing = true
	c.foreground = false
	network := c.network
	inCallback := c.callbacks != 0 || c.store != nil && c.store.secrets.calls.Load() != 0
	if c.callbacks == 0 {
		close(c.drained)
	}
	c.mu.Unlock()
	c.runtime.Disconnect()
	c.cancel()
	finish := func() {
		c.runtime.Close()
		c.work.Wait()
		<-c.drained
		network.revoke()
		c.mu.Lock()
		c.events = nil
		c.sink = nil
		// A closed gomobile handle may outlive the view. Drop the runtime's
		// identity and the native secret proxy along with the callback proxy.
		c.runtime, c.store, c.ports = nil, nil, nil
		c.mu.Unlock()
		close(c.done)
	}
	if inCallback {
		go finish()
	} else {
		finish()
	}
	return nil
}
