package main

import (
	"context"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"

	"landremote/internal/rendezvous"
)

// Pushes carry transitions; periodic status requests renew an unchanged host.
// A WSS presence event can never extend a host's signed observation.
const peerStatusRefresh = 15 * time.Second
const peerStatusLease = 2 * peerStatusRefresh

type PeerStatus struct {
	rendezvous.HostStatusPayload
	ID, Label             string
	GroupAccess           bool `json:"groupAccess,omitempty"`
	Online, PresenceKnown bool
	epoch                 uint64
	expires               time.Time
	presenceVersion       uint64
	presenceToken         rendezvous.PresenceToken
	pair                  PairGen
}

// A later online transition cannot carry a signed lease across a disconnect,
// even if the tracker never observed the intermediate offline state.
func (r *PeerStatus) observe(p rendezvous.PeerPresence) {
	if r.presenceVersion != p.Version || r.presenceToken != p.PresenceToken || !p.Online {
		r.HostStatusPayload = rendezvous.HostStatusPayload{}
		r.expires = time.Time{}
		r.presenceVersion = p.Version
		r.presenceToken = p.PresenceToken
	}
	r.Online, r.PresenceKnown = p.Online, p.Known
}

type statusPresence interface {
	PeerPresence(string) rendezvous.PeerPresence
	PresenceChanged() <-chan struct{}
}

type PeerStatusTracker struct {
	id               *rendezvous.Identity
	store            *localPeerStore
	c                signalTransport
	source           statusPresence
	guard            *rendezvous.ReplayGuard
	clock            statusClock
	mu               sync.RWMutex
	rows             map[string]PeerStatus
	refresh, changed chan struct{}
	reloadRequest    chan chan error
	initialized      bool
}

func newPeerStatusTracker(id *rendezvous.Identity, s *localPeerStore, c signalTransport) *PeerStatusTracker {
	// The resident router owns the stream readers. Its underlying client
	// also exposes the same live presence snapshots as the standalone CLI.
	transport := c
	if r, ok := c.(*signalRoute); ok {
		transport = r.signalTransport
	}
	source, _ := transport.(statusPresence)
	return &PeerStatusTracker{
		id: id, store: s, c: c, source: source, guard: mediaReplayGuard(c),
		rows: make(map[string]PeerStatus), refresh: make(chan struct{}, 1),
		changed: make(chan struct{}), reloadRequest: make(chan chan error),
	}
}

func pulse(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (t *PeerStatusTracker) Refresh() { pulse(t.refresh) }

// Changed broadcasts to all snapshot consumers. Obtain it before Snapshot
// to avoid a lost wakeup between inspecting the rows and waiting.
func (t *PeerStatusTracker) Changed() <-chan struct{} {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.changed
}

func (t *PeerStatusTracker) notify() {
	t.mu.Lock()
	close(t.changed)
	t.changed = make(chan struct{})
	t.mu.Unlock()
}

func (t *PeerStatusTracker) refreshNow(ctx context.Context) error {
	ack := make(chan error, 1)
	select {
	case t.reloadRequest <- ack:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-ack:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (t *PeerStatusTracker) Snapshot() ([]PeerStatus, bool) { return t.snapshotAt(time.Now()) }

func (t *PeerStatusTracker) snapshotAt(now time.Time) ([]PeerStatus, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	rows := make([]PeerStatus, 0, len(t.rows))
	complete := t.initialized
	for _, r := range t.rows {
		if t.source != nil {
			// Revoke Ready immediately, even while the run loop is blocked.
			r.observe(t.source.PeerPresence(r.ID))
		}
		if !now.Before(r.expires) {
			r.HostStatusPayload = rendezvous.HostStatusPayload{}
		}
		rows = append(rows, r)
		complete = complete && r.PresenceKnown && (!r.Online || r.UpdatedAt != 0)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	return rows, complete
}

func (t *PeerStatusTracker) request(id string) {
	e, err := rendezvous.SignEnvelope(t.id, id, rendezvous.KindStatusReq, statusSession, statusEpoch(t.c, id, &t.clock), 0, rendezvous.StatusReqPayload{}, time.Now())
	if err == nil {
		_ = t.c.SendRelay(id, e)
	}
}

func (t *PeerStatusTracker) reload() error { return t.reloadPeers(false) }

func (t *PeerStatusTracker) reloadPeers(keepFresh bool) error {
	peers, e := t.store.accessList(rendezvous.RoleHost)
	if e != nil {
		return e
	}
	t.mu.Lock()
	next := make(map[string]PeerStatus)
	for _, p := range peers {
		if p.CanControlHost() && !p.IsRevoked() {
			row := t.rows[p.DeviceID]
			if row.pair != generationOf(p) {
				row = PeerStatus{}
			}
			if !keepFresh {
				row = PeerStatus{epoch: row.epoch}
			}
			row.pair = generationOf(p)
			if t.source != nil {
				row.observe(t.source.PeerPresence(p.DeviceID))
			} else {
				online := t.c.Connected() && t.c.PeerOnline(p.DeviceID)
				row.observe(rendezvous.PeerPresence{Known: online, Online: online})
			}
			row.ID = p.DeviceID
			row.Label = p.Label
			row.GroupAccess = accessSource(p) == "group"
			next[row.ID] = row
		}
	}
	t.rows = next
	t.initialized = true
	t.mu.Unlock()
	for _, p := range peers {
		if p.CanControlHost() && !p.IsRevoked() {
			t.c.Watch(p.DeviceID)
			if t.c.PeerOnline(p.DeviceID) {
				t.request(p.DeviceID)
			}
		}
	}
	t.notify()
	return nil
}

// One wakeup may cover multiple transitions across several peers.
func (t *PeerStatusTracker) reconcilePresence() {
	var query []string
	changed := false
	t.mu.Lock()
	for id, r := range t.rows {
		p := t.source.PeerPresence(id)
		if p.Version == r.presenceVersion && p.PresenceToken == r.presenceToken {
			continue
		}
		r.observe(p)
		t.rows[id] = r
		changed = true
		if p.Online {
			query = append(query, id)
		}
	}
	t.mu.Unlock()
	if changed {
		t.notify()
	}
	for _, id := range query {
		t.request(id)
	}
}

func (t *PeerStatusTracker) presence(ev rendezvous.ClientEvent) {
	// Drain routed events for all transports. Only transports without
	// versioned snapshots need to act on the individual edges.
	if t.source != nil || ev.Type == rendezvous.EventSignalUp {
		return
	}
	t.mu.Lock()
	for id, r := range t.rows {
		if ev.Type == rendezvous.EventSignalDown || id == ev.Peer {
			switch ev.Type {
			case rendezvous.EventPeerOnline:
				r.observe(rendezvous.PeerPresence{Known: true, Online: true})
			case rendezvous.EventSignalDown, rendezvous.EventPeerOffline, rendezvous.EventRelayOffline:
				r.observe(rendezvous.PeerPresence{Known: ev.Type == rendezvous.EventPeerOffline})
			}
			t.rows[id] = r
		}
	}
	_, known := t.rows[ev.Peer]
	t.mu.Unlock()
	if known && ev.Type == rendezvous.EventPeerOnline {
		t.request(ev.Peer)
	} else if known && ev.Type == rendezvous.EventRelayOffline {
		t.c.Watch(ev.Peer)
	}
	t.notify()
}

func (t *PeerStatusTracker) accept(m rendezvous.RelayMessage) {
	e := m.Envelope
	if e.SessionID != statusSession || m.From != e.From || !t.c.Connected() || !t.c.PeerOnline(m.From) {
		return
	}
	rec, pub, err := t.store.outbound(m.From)
	if err != nil || !rec.CanControlHost() {
		return
	}
	now := time.Now()
	p, err := rendezvous.OpenHostStatus(t.id, pub, e, now)
	if err != nil || p.UpdatedAt != e.Timestamp || t.guard.CheckNonce(m.From, statusSession, e.Nonce, now) != nil {
		return
	}
	ip, _ := netip.ParseAddr(p.LANIP)
	profile := activeProfile(t.c, m.From)
	p.LANIP = privateIP(ip)
	if c := coordinatorFor(t.c); c != nil {
		p.LANIP = ""
		if a := c.active(directKey{m.From, statusSession}); a.valid() && a.ApprovedEgress.AllowsPeer(ip) {
			p.LANIP = ip.String()
		}
	} else if extendedCandidates(profile) {
		p.LANIP = ""
		if f, err := profileFilter(profile); err == nil && f.AllowsPeerAddress(ip) {
			p.LANIP = ip.String()
		}
	}
	// Preserve ordering even for an authenticated but incompatible replacement:
	// ignoring it would leave the previous ready/control claim visible.
	if p.SessionState != hostOrdinaryDesktop && p.SessionState != hostDesktopSwitching && p.SessionState != hostLoginScreen {
		p.SessionState = hostDesktopUnknown
	}
	if p.ServiceBacked || (p.Ready && p.Busy) || (p.ControlMode != "" && p.ControlMode != "desktop") {
		p.SessionState = hostDesktopUnknown
	}
	if p.LANIP == "" || (p.SessionState != hostOrdinaryDesktop && p.SessionState != hostLoginScreen) {
		p.Ready, p.ControlMode = false, ""
	}
	if !p.Ready && !p.Busy {
		p.ControlMode = ""
	}
	t.mu.Lock()
	r, ok := t.rows[m.From]
	if !ok || e.Epoch <= r.epoch || r.pair != generationOf(rec) {
		t.mu.Unlock()
		return
	}
	if t.source != nil {
		current := t.source.PeerPresence(m.From)
		if !current.Online || m.PresenceVersion != current.Version || m.PresenceToken != current.PresenceToken {
			t.mu.Unlock()
			return
		}
		r.observe(current)
	}
	r.HostStatusPayload = p
	// Bound freshness by both signed sample time and local receipt time (clock skew).
	age := max(time.Duration(0), now.Sub(time.Unix(p.UpdatedAt, 0)))
	r.expires = now.Add(peerStatusLease - age)
	r.epoch = e.Epoch
	r.Online = true
	r.PresenceKnown = true
	t.rows[m.From] = r
	t.mu.Unlock()
	if coordinatorFor(t.c) == nil && now.Before(r.expires) && p.LANIP != "" && p.LANIP != rec.LastLANIP {
		_ = t.store.updateHint(rec, p.LANIP)
	}
	t.notify()
}

func (t *PeerStatusTracker) Run(ctx context.Context) error {
	poll := time.NewTicker(peerStatusRefresh)
	defer poll.Stop()
	var changed <-chan struct{}
	if t.source != nil {
		changed = t.source.PresenceChanged()
	}
	if err := t.reload(); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case ack := <-t.reloadRequest:
			err := t.reload()
			ack <- err
			if err != nil {
				return err
			}
		case <-poll.C:
			if err := t.reloadPeers(true); err != nil {
				return err
			}
		case <-t.refresh:
			if err := t.reload(); err != nil {
				return err
			}
		case <-changed:
			t.reconcilePresence()
		case ev := <-t.c.Events():
			if t.source == nil && ev.Type == rendezvous.EventSignalUp {
				if err := t.reload(); err != nil {
					return err
				}
			} else {
				t.presence(ev)
			}
		case msg := <-t.c.Incoming():
			t.accept(msg)
		}
	}
}

func peerSummary(p PeerStatus, redact bool) string {
	state := "离线"
	if !p.PresenceKnown || p.Online && p.UpdatedAt == 0 {
		state = "等待状态"
	} else if p.Online {
		if p.Busy {
			state = "忙碌"
		} else if p.Ready {
			state = "在线就绪"
		} else {
			state = "未就绪"
		}
	}
	label := p.Label
	if label == "" {
		label = p.Hostname
	}
	label = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, label)
	ip := p.LANIP
	if redact && ip != "" {
		ip = "<已脱敏>"
	}
	mode := ""
	if p.UpdatedAt != 0 && (p.SessionState == hostOrdinaryDesktop || p.SessionState == hostLoginScreen) && (p.Ready || p.Busy) {
		mode = "仅查看"
		if p.Busy {
			mode = "未开放控制"
		}
		if p.ControlMode == "desktop" {
			mode = "控制"
		}
	}
	return fmt.Sprintf("[%s] %s (%s)  %s  %s", state, label, rendezvous.ShortID(p.ID), ip, mode)
}
