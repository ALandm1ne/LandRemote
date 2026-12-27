package main

import (
	"context"
	"errors"
	"sync"

	"landremote/internal/rendezvous"
)

type signalTransport interface {
	Incoming() <-chan rendezvous.RelayMessage
	Events() <-chan rendezvous.ClientEvent
	Watch(string)
	WaitConnected(context.Context) error
	SendRelay(string, rendezvous.Envelope) error
	Connected() bool
	PeerOnline(string) bool
}

type signalRoute struct {
	signalTransport
	in       chan rendezvous.RelayMessage
	events   chan rendezvous.ClientEvent
	ctx      context.Context
	overflow context.CancelFunc
}

func (r *signalRoute) Incoming() <-chan rendezvous.RelayMessage { return r.in }
func (r *signalRoute) Events() <-chan rendezvous.ClientEvent    { return r.events }

// SignalRouter owns the only reader of the device's WSS channels. Queue sends
// apply backpressure and can always be interrupted by route or runtime shutdown.
type SignalRouter struct {
	client       signalTransport
	host, status *signalRoute
	mu           sync.Mutex
	viewer       *viewerRoute
	sessionActivityClock
	maintenance bool
	dir         string // set before the resident starts accepting routes
}

type viewerRoute struct {
	*signalRoute
	router        *SignalRouter
	peer, session string
}

func newRoute(ctx context.Context, c signalTransport) *signalRoute {
	return &signalRoute{c, make(chan rendezvous.RelayMessage, 64), make(chan rendezvous.ClientEvent, 32), ctx, nil}
}

func newSignalRouter(ctx context.Context, c signalTransport) *SignalRouter {
	return &SignalRouter{client: c, host: newRoute(ctx, c), status: newRoute(ctx, c)}
}

func (r *SignalRouter) openViewer(ctx context.Context, peer string) (*viewerRoute, func(), error) {
	return r.reserveViewer(ctx, peer, false)
}

func (r *SignalRouter) reserveViewer(ctx context.Context, peer string, remote bool) (*viewerRoute, func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.maintenance {
		return nil, nil, errUpdateMaintenanceActive
	}
	if r.viewer != nil {
		return nil, nil, errors.New("viewer already open")
	}
	if r.dir != "" {
		release, err := acquireSessionAdmission(r.dir)
		if err != nil {
			return nil, nil, err
		}
		defer release()
	}
	ctx, cancel := context.WithCancel(ctx)
	v := &viewerRoute{newRoute(ctx, r.client), r, peer, ""}
	if remote {
		v.overflow = cancel
	}
	r.viewer = v
	r.activityChangedLocked(true)
	return v, func() {
		cancel()
		r.mu.Lock()
		if r.viewer == v {
			r.viewer = nil
			r.activityChangedLocked(false)
		}
		r.mu.Unlock()
	}, nil
}

func (v *viewerRoute) SendRelay(to string, e rendezvous.Envelope) error {
	// Existing routes may still send their signed BYE during teardown.
	if e.Kind == rendezvous.KindHello || e.Kind == rendezvous.KindOffer {
		v.router.mu.Lock()
		if v.router.maintenance || v.router.dir != "" && isMaintenanceAdmissionActive(v.router.dir) {
			v.router.mu.Unlock()
			return errUpdateMaintenanceActive
		}
		if e.Kind == rendezvous.KindHello && to == v.peer {
			if v.session != "" && v.session != e.SessionID {
				v.router.activityChangedLocked(true)
			}
			v.session = e.SessionID
		}
		if e.Kind == rendezvous.KindOffer && to == v.peer {
			v.router.activityChangedLocked(true)
		}
		v.router.mu.Unlock()
	}
	return v.signalTransport.SendRelay(to, e)
}

func (r *SignalRouter) destination(m rendezvous.RelayMessage) *signalRoute {
	switch m.Envelope.Kind {
	case rendezvous.KindHostStatus:
		return r.status
	case rendezvous.KindReady, rendezvous.KindAnswer, rendezvous.KindStale, rendezvous.KindBye, rendezvous.KindVideoPath, rendezvous.KindInputPath:
		r.mu.Lock()
		v := r.viewer
		if v != nil && v.peer == m.From && v.session != "" && v.session == m.Envelope.SessionID {
			r.mu.Unlock()
			return v.signalRoute
		}
		r.mu.Unlock()
	}
	return r.host
}

func (r *SignalRouter) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case m, ok := <-r.client.Incoming():
			if !ok {
				return
			}
			dst := r.destination(m)
			// A stalled viewer must never backpressure inbound host or status
			// delivery. Terminate its route instead of dropping a session frame.
			if dst.overflow != nil {
				select {
				case dst.in <- m:
				default:
					dst.overflow()
				}
				continue
			}
			select {
			case dst.in <- m:
			case <-dst.ctx.Done():
			case <-ctx.Done():
				return
			}
		case ev, ok := <-r.client.Events():
			if !ok {
				return
			}
			for _, dst := range []*signalRoute{r.host, r.status} {
				select {
				case dst.events <- ev:
				case <-ctx.Done():
					return
				}
			}
		}
	}
}
