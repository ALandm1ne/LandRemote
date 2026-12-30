package controller

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"testing"
	"time"

	"landremote/internal/rendezvous"
)

const (
	statusSession      = "status"
	statusProbeTimeout = 3500 * time.Millisecond
	statusLease        = 30 * time.Second // same signed observation lifetime as the desktop tracker
)

// Explicit projections only. HostStatusPayload also contains private host
// details, and currently has no version field, so AppVersion remains empty.
type peerStatus struct {
	PeerID       string `json:"peer_id"`
	State        string `json:"state"`
	DesktopState string `json:"desktop_state"`
	ControlMode  string `json:"control_mode"`
	AppVersion   string `json:"app_version"`
	UpdatedAt    int64  `json:"updated_at"`
}

type peerStatusCache struct {
	rows     []peerStatus
	revision uint64
	expires  time.Time
}

func peerStatusesJSON(statuses []peerStatus) string {
	if statuses == nil {
		statuses = []peerStatus{}
	}
	data, _ := json.Marshal(struct {
		OK       bool         `json:"ok"`
		Statuses []peerStatus `json:"statuses"`
	}{true, statuses})
	return string(data)
}

func (c *Client) probePeerStatuses() string {
	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		return closed
	}
	// Never register a second WSS socket while another operation owns the
	// identity. Registration would replace the session's signaling channel.
	if c.managing || c.activePeer != "" || c.sink != nil {
		cache := c.statusCache
		if cache.revision != c.networkRevision || !time.Now().Before(cache.expires) {
			cache.rows = nil
		}
		c.mu.Unlock()
		return peerStatusesJSON(cache.rows)
	}
	if c.store == nil {
		c.mu.Unlock()
		return failure(errSecretUnavailable)
	}
	c.managing = true
	c.work.Add(1)
	if c.statusGuard == nil {
		c.statusGuard = rendezvous.NewReplayGuard()
	}
	store, profile, network := c.store, c.profile, c.network
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.managing = false
		c.mu.Unlock()
		c.work.Done()
	}()

	// Keep the approved inventory and generation. A shorter child authority
	// also interrupts blocked TLS, Watch and relay writes on timeout or Close.
	probe := *network
	probe.ctx, probe.revoke = context.WithTimeout(network.ctx, statusProbeTimeout)
	defer probe.revoke()
	stop := context.AfterFunc(c.ctx, probe.revoke)
	defer stop()
	if err := store.checkUnlocked(); err != nil {
		return failure(err)
	}
	peers, pending, err := store.directory()
	if err != nil {
		return failure(err)
	}
	rows := make([]peerStatus, 0, len(peers))
	watches := make(map[string]*statusWatch)
	for _, peer := range peers {
		id := peer.DeviceID
		if peer.Role != rendezvous.RoleHost || peer.IsRevoked() || pending[id] != "" {
			continue
		}
		rows = append(rows, peerStatus{PeerID: id, State: "unknown"})
		pub, err := peer.PublicKey()
		if err == nil {
			watches[id] = &statusWatch{pub: pub, row: &rows[len(rows)-1]}
		}
	}
	if len(watches) != 0 && probe.ctx.Err() == nil {
		if route, err := store.route(profile, ""); err == nil && route.server.URL != "" {
			watchStatuses(&probe, route, watches, c.statusGuard)
		}
	}

	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		return closed
	}
	now, lease := time.Now(), statusLease
	for i, row := range rows {
		age := now.Sub(time.Unix(row.UpdatedAt, 0))
		if network.ctx.Err() != nil || row.UpdatedAt != 0 && age >= statusLease {
			rows[i] = peerStatus{PeerID: row.PeerID, State: "unknown"}
		} else if row.UpdatedAt != 0 {
			lease = min(lease, statusLease-age)
		}
	}
	c.statusCache = peerStatusCache{rows, c.networkRevision, now.Add(lease)}
	c.mu.Unlock()
	return peerStatusesJSON(rows)
}

type statusWatch struct {
	pub      ed25519.PublicKey
	row      *peerStatus
	presence rendezvous.PeerPresence
}

func watchStatuses(a *networkAuthority, route signalRoute, watches map[string]*statusWatch, guard *rendezvous.ReplayGuard) {
	// Automatic refresh may not fall back to OS discovery without a native
	// approval. The existing literal loopback profile is for local tests.
	policy := networkPolicy{route.profile, a}
	if a.native == nil && !(testing.Testing() && policy.loopback()) {
		return
	}
	for id := range watches {
		if !route.allowsPeer(id) {
			delete(watches, id)
		}
	}
	if len(watches) == 0 || a.ctx.Err() != nil {
		return
	}
	// Match desktop connection preflight before WSS can perform even a DNS
	// lookup. The dial policy still checks each resolved endpoint and socket.
	if _, err := policy.Resolve(a.ctx, route.profile.ID); err != nil {
		return
	}
	cfg := route.wssConfig(a)
	cfg.PolicyGen = a.generation
	signal, err := rendezvous.StartClient(a.ctx, cfg)
	if err != nil {
		return
	}
	defer signal.Close()
	for id := range watches {
		if a.ctx.Err() != nil {
			return
		}
		signal.Watch(id)
	}
	for a.ctx.Err() == nil {
		var message rendezvous.RelayMessage
		select {
		case <-a.ctx.Done():
			return
		case <-signal.PresenceChanged():
		case message = <-signal.Incoming():
		case event := <-signal.Events():
			if event.Type != rendezvous.EventSignalDown || a.ctx.Err() != nil {
				continue
			}
			for id, watch := range watches {
				*watch.row = peerStatus{PeerID: id, State: "unknown"}
			}
			return
		}
		// PresenceChanged coalesces transitions. A replacement invalidates
		// both the observed status and any queued reply for the old socket.
		complete := true
		for id, watch := range watches {
			if a.ctx.Err() != nil {
				return
			}
			watch.observe(cfg.Identity, signal)
			if id == message.From && signal.CurrentRelay(message) {
				watch.accept(cfg.Identity, guard, message, time.Now())
			}
			complete = complete && watch.presence.Known && (!watch.presence.Online || watch.row.UpdatedAt != 0)
		}
		if complete {
			return
		}
	}
}

func (w *statusWatch) observe(identity *rendezvous.Identity, signal *rendezvous.Client) {
	id := w.row.PeerID
	p := signal.PeerPresence(id)
	if p == w.presence {
		return
	}
	w.presence = p
	*w.row = peerStatus{PeerID: id, State: "unknown"}
	if !p.Known {
		return
	}
	if !p.Online {
		w.row.State = "offline"
		return
	}
	w.row.State = "online"
	now := time.Now()
	req, err := rendezvous.SignEnvelope(identity, id, rendezvous.KindStatusReq, statusSession,
		uint64(now.UnixNano()), 0, rendezvous.StatusReqPayload{}, now)
	if err == nil {
		_ = signal.SendRelay(id, req)
	}
}

func (w *statusWatch) accept(identity *rendezvous.Identity, guard *rendezvous.ReplayGuard, m rendezvous.RelayMessage, now time.Time) {
	e := m.Envelope
	if !w.presence.Online || m.PresenceToken != w.presence.PresenceToken || m.PresenceVersion != w.presence.Version ||
		e.SessionID != statusSession || m.From != w.row.PeerID || e.From != m.From {
		return
	}
	p, err := rendezvous.OpenHostStatus(identity, w.pub, e, now)
	if err != nil || p.UpdatedAt != e.Timestamp || now.Sub(time.Unix(p.UpdatedAt, 0)) >= statusLease {
		return
	}
	// Use a separate replay window and epoch floor for status only. No
	// media state or persisted pairing data is updated by these observations.
	if _, err := guard.AcceptOffer(m.From, statusSession, e.Epoch, e.Nonce, now); err != nil {
		return
	}
	*w.row = signedPeerStatus(m.From, p)
}

func signedPeerStatus(id string, p rendezvous.HostStatusPayload) peerStatus {
	row := peerStatus{PeerID: id, State: "online", DesktopState: "unknown", UpdatedAt: p.UpdatedAt}
	switch p.SessionState {
	case "login-screen":
		row.DesktopState = "login-screen"
		fallthrough
	case "switching":
		row.State = "restricted"
		return row
	case "ordinary-desktop":
		row.DesktopState = "ordinary-desktop"
	}
	if p.Busy || p.ActivePeer != "" {
		row.State = "busy"
	} else if p.Ready && row.DesktopState == "ordinary-desktop" && !p.ServiceBacked {
		switch p.ControlMode {
		case "desktop":
			row.State, row.ControlMode = "ready", "desktop"
		case "", "read-only":
			row.State, row.ControlMode = "ready", "read-only"
		}
	}
	return row
}
