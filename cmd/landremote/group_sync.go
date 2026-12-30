package main

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"landremote/internal/devicegroup"
	"landremote/internal/rendezvous"
)

const groupRelayLimit = 64 << 10

var errGroupFrame = errors.New("device group exceeds relay frame limit")

// The legacy standalone worker and its workbench share the state directory.
// Store serializes in-process operations. Use the same writer lease on both
// sides of the pipe so a receipt cannot overwrite a newer roster.
func lockGroup(dir string) (func(), error) {
	path, err := canonicalStorePath(filepath.Join(dir, "group-state.json"))
	if err != nil {
		return nil, err
	}
	return lockStore(path)
}

// Check under the writer lease. A stale workbench must not initialize
// group trust after the resident has replaced this device's identity.
func checkGroupIdentity(dir string, id *rendezvous.Identity) error {
	current, err := rendezvous.LoadExistingIdentity(dir)
	if err != nil {
		return err
	}
	if id == nil || current.DeviceID != id.DeviceID {
		return devicegroup.ErrUnauthorized
	}
	return nil
}

type groupInvitation struct {
	from  string
	state devicegroup.GroupState
}

type groupSync struct {
	dir     string
	id      *rendezvous.Identity
	store   *devicegroup.Store
	client  signalTransport
	guard   *rendezvous.ReplayGuard
	changed func()

	mu     sync.Mutex
	invite *groupInvitation
	in     chan rendezvous.RelayMessage
	events chan rendezvous.ClientEvent
	out    chan *rendezvous.Envelope
}

func newGroupSync(dir string, id *rendezvous.Identity, client signalTransport, changed func()) *groupSync {
	store, err := devicegroup.NewStore(dir, id)
	if err != nil || client == nil {
		return nil
	}
	return &groupSync{
		dir: dir, id: id, store: store, client: client, changed: changed, guard: rendezvous.NewReplayGuard(),
		in: make(chan rendezvous.RelayMessage, 16), events: make(chan rendezvous.ClientEvent, 64), out: make(chan *rendezvous.Envelope, 16),
	}
}

// Group verification and writes must never backpressure media signaling.
// A missed state or ack remains pending and can be retried by sync-now.
func (g *groupSync) enqueue(m rendezvous.RelayMessage) {
	if g != nil {
		select {
		case g.in <- m:
		default:
		}
	}
}

func (g *groupSync) presence(ev rendezvous.ClientEvent) {
	if g != nil && (ev.Type == rendezvous.EventPeerOnline || ev.Type == rendezvous.EventPeerOffline ||
		ev.Type == rendezvous.EventSignalDown || ev.Type == rendezvous.EventRelayOffline) {
		select {
		case g.events <- ev:
		default:
		}
	}
}

func (g *groupSync) run(ctx context.Context) {
	g.broadcast()
	for {
		select {
		case <-ctx.Done():
			return
		case m := <-g.in:
			_ = g.receive(m)
		case ev := <-g.events:
			g.peerPresence(ev)
		case departing := <-g.out:
			if departing != nil {
				_ = g.client.SendRelay(departing.To, *departing)
			}
			g.broadcast()
		}
	}
}

func (g *groupSync) revalidate() {
	if g.changed != nil {
		g.changed()
	}
}

func (g *groupSync) push(removed string) error {
	g.revalidate()
	var departing *rendezvous.Envelope
	if removed != "" {
		// Capture only the signed removal revision. Queued edits may advance
		// the roster before delivery, and a former member must never receive
		// newer rosters. IPC cannot choose an arbitrary relay destination.
		snap, err := g.store.Load()
		if err != nil {
			return err
		}
		s := snap.Group
		_, member := s.Member(removed)
		if snap.Conflict || member || len(s.Edits) == 0 {
			return devicegroup.ErrUnauthorized
		}
		last := s.Edits[len(s.Edits)-1]
		if last.DeviceID != removed || last.Before == nil {
			return devicegroup.ErrUnauthorized
		}
		p, err := s.SyncPayload(rendezvous.GroupSyncState)
		if err != nil {
			return err
		}
		e, err := groupEnvelope(g.id, removed, p)
		if err != nil {
			return err
		}
		departing = &e
	}
	select {
	case g.out <- departing:
		return nil
	default:
		return errRelaySend
	}
}

// A LAN or direct media connection says nothing about whether the selected
// WireRelay server can reach a member. Observe only that server for sync.
func (g *groupSync) relay(peer string) signalTransport {
	switch c := g.client.(type) {
	case *RouteCoordinator:
		if entry := c.groupRelay(peer); entry != nil && entry.server != nil {
			return entry.server
		}
	case *multiSignalClient:
		if server := c.server(peer); server != nil {
			return server
		}
	case *directSignalClient:
		// No WireRelay on a direct-only profile.
	default:
		return c
	}
	return nil
}

func (g *groupSync) setOffline(id string, offline bool) error {
	unlock, err := lockGroup(g.dir)
	if err != nil {
		return err
	}
	defer unlock()
	return g.store.SetOffline(id, offline)
}

func (g *groupSync) peerPresence(ev rendezvous.ClientEvent) {
	snap, err := g.store.Load()
	if err != nil || snap.Conflict {
		return
	}
	if ev.Type == rendezvous.EventSignalDown {
		// Other profiles can remain connected during a single-server outage.
		for id, p := range snap.Peers {
			if p.State == devicegroup.Conflict || p.State == devicegroup.Offline {
				continue
			}
			if server := g.relay(id); server == nil || !server.Connected() {
				_ = g.setOffline(id, true)
			}
		}
		return
	}
	peer, ok := snap.Peers[ev.Peer]
	if !ok || peer.State == devicegroup.Conflict {
		return
	}
	server := g.relay(ev.Peer)
	offline := server == nil || !server.PeerOnline(ev.Peer)
	if (peer.State == devicegroup.Offline) != offline && g.setOffline(ev.Peer, offline) != nil {
		return
	}
	if ev.Type == rendezvous.EventRelayOffline && server != nil && offline {
		server.Watch(ev.Peer)
	}
	if _, member := snap.Group.Member(g.id.DeviceID); member && !offline && peer.AppliedRevision < snap.Group.RosterRevision {
		_ = g.send(snap.Group, ev.Peer, rendezvous.GroupSyncState)
	}
}

func (g *groupSync) broadcast() {
	snap, err := g.store.Load()
	if err != nil || snap.Conflict {
		return
	}
	state := snap.Group
	if _, member := state.Member(g.id.DeviceID); !member {
		return
	}
	p, err := state.SyncPayload(rendezvous.GroupSyncState)
	if err != nil {
		return
	}
	for id, peer := range snap.Peers {
		server := g.relay(id)
		if server == nil || !server.Connected() {
			if peer.State != devicegroup.Offline && peer.State != devicegroup.Conflict {
				_ = g.setOffline(id, true)
			}
			if server != nil {
				server.Watch(id)
			}
			continue
		}
		if !server.PeerOnline(id) {
			server.Watch(id)
			continue
		}
		if env, err := groupEnvelope(g.id, id, p); err == nil {
			_ = g.client.SendRelay(id, env)
		}
	}
}

func checkGroupFrame(env rendezvous.Envelope) error {
	// The forwarded form ("from") is two bytes longer than the submitted
	// form ("to"). Both IDs are fixed length for a valid envelope.
	frame, err := json.Marshal(rendezvous.WireMessage{Type: rendezvous.WireRelay, From: env.From, Envelope: &env})
	if err != nil || len(frame) > groupRelayLimit {
		return errGroupFrame
	}
	return nil
}

func groupEnvelope(id *rendezvous.Identity, to string, p rendezvous.GroupSyncPayload) (rendezvous.Envelope, error) {
	env, err := rendezvous.SignEnvelope(id, to, rendezvous.KindGroupSync, p.GroupID, p.Revision, 0, p, time.Now())
	if err != nil {
		return env, err
	}
	return env, checkGroupFrame(env)
}

func (g *groupSync) send(state devicegroup.GroupState, peer, kind string) error {
	p, err := state.SyncPayload(kind)
	if err != nil {
		return err
	}
	env, err := groupEnvelope(g.id, peer, p)
	if err != nil {
		return err
	}
	return g.client.SendRelay(peer, env)
}

func (g *groupSync) receive(m rendezvous.RelayMessage) error {
	e := m.Envelope
	if e.Kind != rendezvous.KindGroupSync || m.From != e.From || m.From == g.id.DeviceID || e.To != g.id.DeviceID || e.Attempt != 0 {
		return rendezvous.ErrWrongRecipient
	}
	if err := checkGroupFrame(e); err != nil {
		return err
	}
	var p rendezvous.GroupSyncPayload
	if jsonv2.Unmarshal(e.Payload, &p, jsonv2.RejectUnknownMembers(true)) != nil || p.GroupID != e.SessionID || p.Revision != e.Epoch {
		return devicegroup.ErrInvalidState
	}
	snap, err := g.store.Load()
	invitation := errors.Is(err, os.ErrNotExist)
	if invitation {
		// A signed but unsolicited roster cannot establish trust. Keep at
		// most one candidate in memory until the local user pins the ID.
		if p.Kind != rendezvous.GroupSyncState ||
			jsonv2.Unmarshal(p.StateJSON, &snap.Group, jsonv2.RejectUnknownMembers(true)) != nil {
			return devicegroup.ErrInvalidState
		}
	} else if err != nil {
		return err
	}
	state := snap.Group
	peer, ok := state.Member(m.From)
	if !ok || state.GroupID != p.GroupID || len(peer.DevicePub) != ed25519.PublicKeySize ||
		rendezvous.DeviceIDFromPublic(peer.DevicePub) != m.From {
		return devicegroup.ErrUnauthorized
	}
	now := time.Now()
	if err := rendezvous.VerifyEnvelope(e, peer.DevicePub, m.From, g.id.DeviceID, now); err != nil {
		return err
	}
	if err := g.guard.CheckNonce(m.From, e.SessionID, e.Nonce, now); err != nil {
		return err
	}
	if invitation {
		_, admin := state.Admin(m.From)
		_, local := state.Member(g.id.DeviceID)
		if !admin || state.Verify(p.GroupID) != nil || p.Revision != state.RosterRevision ||
			p.AdminRevision != state.AdminRevision || p.Digest != state.Digest() {
			return devicegroup.ErrUnauthorized
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		if prev := g.invite; prev != nil && prev.state.GroupID == p.GroupID {
			if prev.state.RosterRevision >= p.Revision {
				return devicegroup.ErrStaleRevision
			}
			g.invite = nil // A newer removal also withdraws a pending invite.
		}
		if !local {
			return devicegroup.ErrUnauthorized
		}
		g.invite = &groupInvitation{from: m.From, state: state}
		return nil
	}
	if p.Kind == rendezvous.GroupSyncRequest && len(p.StateJSON) == 0 && !snap.Conflict {
		return g.send(state, m.From, rendezvous.GroupSyncState)
	}
	unlock, err := lockGroup(g.dir)
	if err != nil {
		return err
	}
	if p.Kind == rendezvous.GroupSyncAck {
		defer unlock()
		return g.store.Confirm(m.From, p, now)
	}
	err = g.store.ApplyRemote(p)
	unlock()
	if err == nil || errors.Is(err, devicegroup.ErrEquivocationConflict) {
		g.revalidate()
	}
	if err != nil && !errors.Is(err, devicegroup.ErrStaleRevision) {
		return err
	}
	// A lost receipt must be recoverable. Acknowledge an identical resend
	// with a fresh nonce, never an older state or a conflicting history.
	current, err := g.store.Load()
	if err != nil {
		return err
	}
	if current.Conflict || current.Group.Digest() != p.Digest {
		return devicegroup.ErrStaleRevision
	}
	return g.send(current.Group, m.From, rendezvous.GroupSyncAck)
}

func (g *groupSync) join(pinned string) error {
	g.mu.Lock()
	candidate := g.invite
	if candidate == nil || pinned != candidate.state.GroupID {
		g.mu.Unlock()
		return devicegroup.ErrUnauthorized
	}
	unlock, err := lockGroup(g.dir)
	if err == nil {
		if err = checkGroupIdentity(g.dir, g.id); err == nil {
			err = g.store.Initialize(pinned, candidate.state)
		}
		unlock()
		if err == nil {
			g.invite = nil
		}
	}
	g.mu.Unlock()
	if err != nil {
		return err
	}
	g.revalidate()
	_ = g.send(candidate.state, candidate.from, rendezvous.GroupSyncAck)
	return nil
}
