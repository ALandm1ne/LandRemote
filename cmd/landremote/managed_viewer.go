package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"

	"landremote/internal/manageipc"
	"landremote/internal/rendezvous"
)

type managedViewerBackend interface {
	ControllerPeerSource
	acquireViewerLease(context.Context, string, bool) (func(), error)
}

var _ managedViewerBackend = (*managedBackend)(nil)
var _ controllerBackend = (*managedBackend)(nil)

func (m *managedBackend) viewerContext() context.Context  { return m.ctx }
func (m *managedBackend) observation() *workbenchSnapshot { return m.snapshot.Load() }
func (*managedBackend) networkChanges() <-chan struct{}   { return nil }
func (*managedBackend) peerStore() *localPeerStore        { return nil }

func (m *managedBackend) CheckAllowed(deviceID string) (rendezvous.PeerRecord, ed25519.PublicKey, error) {
	if m == nil || m.ctx == nil || m.ctx.Err() != nil || m.recovery.Load() {
		return rendezvous.PeerRecord{}, nil, errManagedUnavailable
	}
	ctx, cancel := context.WithTimeout(m.ctx, workbenchTimeout)
	defer cancel()
	peers, err := m.publicPeers(ctx)
	if err != nil {
		return rendezvous.PeerRecord{}, nil, err
	}
	for _, p := range peers {
		if p.DeviceID == deviceID && p.Role == rendezvous.RoleHost && !p.IsRevoked() {
			key, err := p.PublicKey()
			return p, key, err
		}
	}
	return rendezvous.PeerRecord{}, nil, manageipc.ErrAccessDenied
}

func viewerCapabilityHash(readOnly bool) string {
	scope := "landremote/viewer/video/control"
	if readOnly {
		scope = "landremote/viewer/video/read-only"
	}
	digest := sha256.Sum256([]byte(scope))
	return hex.EncodeToString(digest[:])
}

type managedViewerSlot struct {
	mu     sync.Mutex
	active *managedViewerLease
}

type managedViewerLease struct {
	peer     rendezvous.PeerRecord
	self     string
	readOnly bool
	ticket   manageipc.Reply
	opened   bool
}

// The route is reserved before contacting the manager. Route credentials
// belong to this process and are consumed once, independently of close.
func (m *managedBackend) acquireViewerLease(ctx context.Context, peer string, readOnly bool) (func(), error) {
	s := m.observation()
	if s == nil || s.DeviceID == "" || m.dialViewer == nil || m.ctx.Err() != nil {
		return nil, errManagedUnavailable
	}
	l := &managedViewerLease{self: s.DeviceID, readOnly: readOnly}
	slot := &m.viewer
	slot.mu.Lock()
	if slot.active != nil {
		slot.mu.Unlock()
		return nil, manageipc.ErrBusy
	}
	slot.active = l
	slot.mu.Unlock()

	release := sync.OnceFunc(func() {
		slot.mu.Lock()
		id := l.ticket.Body.RouteID
		l.ticket.Body.RouteToken = ""
		slot.mu.Unlock()
		if manageipc.ValidID(id) {
			// Local cancellation cannot suppress terminal cleanup. An
			// ambiguous close must never be inferred to have freed S0.
			end, stop := context.WithTimeout(context.Background(), workbenchTimeout)
			_, err := m.invoke(end, manageipc.Control, "viewer.close", manageipc.Reference{ID: id})
			stop()
			if err != nil {
				m.requireRecovery()
			}
		}
		slot.mu.Lock()
		if slot.active == l {
			slot.active = nil
		}
		slot.mu.Unlock()
	})
	p, _, err := m.CheckAllowed(peer)
	if err != nil {
		release()
		return nil, err
	}
	reply, err := m.invoke(ctx, manageipc.Control, "viewer.open", manageipc.ViewerTarget{
		Host: peer, Kind: "video", CapabilityHash: viewerCapabilityHash(readOnly),
	})
	slot.mu.Lock()
	l.peer, l.ticket = p, reply
	current := m.observation()
	valid := slot.active == l && err == nil && ctx.Err() == nil && m.ctx.Err() == nil &&
		!m.recovery.Load() && current != nil && current.DeviceID == l.self &&
		manageipc.ValidID(reply.ServiceEpoch) && manageipc.ValidID(reply.Body.RouteID) && manageipc.ValidNonce(reply.Body.RouteToken)
	slot.mu.Unlock()
	if !valid {
		release()
		if err != nil {
			return nil, err
		}
		return nil, errManagedUnavailable
	}
	return release, nil
}

func (m *managedBackend) openSignal(ctx context.Context, peer string, cancel context.CancelFunc) (signalTransport, func(), error) {
	slot := &m.viewer
	slot.mu.Lock()
	l := slot.active
	if l == nil || l.opened || l.peer.DeviceID != peer || !manageipc.ValidNonce(l.ticket.Body.RouteToken) {
		slot.mu.Unlock()
		return nil, nil, manageipc.ErrAccessDenied
	}
	ticket := l.ticket
	l.opened = true
	l.ticket.Body.RouteToken = ""
	slot.mu.Unlock()
	conn, err := m.dialViewer(ctx, ticket)
	if err != nil {
		return nil, nil, err
	}
	current, _, err := m.CheckAllowed(peer)
	slot.mu.Lock()
	valid := slot.active == l && ctx.Err() == nil && err == nil && samePair(l.peer, current) && l.peer.PubKey == current.PubKey
	slot.mu.Unlock()
	if !valid {
		conn.Close()
		return nil, nil, manageipc.ErrAccessDenied
	}
	v := &managedSignalRoute{ctx: ctx, cancel: cancel, conn: conn, source: m, peer: l.peer, self: l.self,
		route: ticket.Body.RouteID, service: ticket.ServiceEpoch, readOnly: l.readOnly, in: make(chan rendezvous.RelayMessage, 16)}
	// Media is peer-to-peer and can continue while the signaling pipe is
	// idle. Fence it independently if the service stops renewing this owner.
	ticket.Body.RouteToken = ""
	watch, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer cancel()
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-watch.Done():
				return
			case <-m.ctx.Done():
				return
			case <-tick.C:
				check, end := context.WithTimeout(watch, 500*time.Millisecond)
				r, err := m.invoke(check, manageipc.Control, "service.status", manageipc.Empty{})
				end()
				if err != nil || m.recovery.Load() || !sameViewerGrant(ticket, r) {
					return
				}
			}
		}
	}()
	return v, sync.OnceFunc(func() { stop(); cancel(); conn.Close(); <-done }), nil
}

func sameViewerGrant(ticket, status manageipc.Reply) bool {
	if status.Phase != "management-ready" || status.ServiceEpoch != ticket.ServiceEpoch ||
		status.Generation != ticket.Generation || status.Revision != ticket.Revision || len(ticket.Body.Page) != 1 || len(status.Body.Page) != 2 {
		return false
	}
	worker, owner := status.Body.Page[0], status.Body.Page[1]
	return worker.ID == ticket.Body.Page[0].ID && worker.Revision == ticket.Revision && owner.ID == ticket.Body.RouteID &&
		owner.Status == "viewer" && owner.Revision == ticket.Revision
}
