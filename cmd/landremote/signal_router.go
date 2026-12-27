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
	maintenance           bool
	maintenanceGeneration uint64
	dir                   string // set before the resident starts accepting routes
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
	if r.maintenance {
		r.mu.Unlock()
		return nil, nil, errUpdateMaintenanceActive
	}
	if r.viewer != nil {
		r.mu.Unlock()
		return nil, nil, errors.New("viewer already open")
	}
	ctx, cancel := context.WithCancel(ctx)
	v := &viewerRoute{newRoute(ctx, r.client), r, peer, ""}
	if remote {
		v.overflow = cancel
	}
	r.viewer = v
	r.activityChangedLocked(true)
	round, maintenance := r.activityRevision, r.maintenanceGeneration
	r.mu.Unlock()
	release := sync.OnceFunc(func() {
		cancel()
		r.mu.Lock()
		if r.viewer == v {
			r.viewer = nil
			r.activityChangedLocked(false)
		}
		r.mu.Unlock()
	})
	// Until admission completes the reserved route has no session and
	// cannot receive frames. A concurrent Begin observes an occupied slot.
	if r.dir != "" {
		end, err := acquireSessionAdmission(r.dir)
		if err != nil {
			release()
			return nil, nil, err
		}
		defer end()
	}
	r.mu.Lock()
	valid := v.currentLocked(round, maintenance)
	r.mu.Unlock()
	if !valid {
		release()
		return nil, nil, errUpdateMaintenanceActive
	}
	return v, release, nil
}

func (v *viewerRoute) currentLocked(round, maintenance uint64) bool {
	return v.router.viewer == v && !v.router.maintenance && v.router.maintenanceGeneration == maintenance &&
		v.router.activityRevision == round && v.ctx.Err() == nil
}

func (v *viewerRoute) SendRelay(to string, e rendezvous.Envelope) error {
	// Existing routes may still send their signed BYE during teardown.
	if e.Kind == rendezvous.KindHello || e.Kind == rendezvous.KindOffer {
		v.router.mu.Lock()
		round, maintenance := v.router.activityRevision, v.router.maintenanceGeneration
		valid := to == v.peer && v.currentLocked(round, maintenance)
		v.router.mu.Unlock()
		if !valid {
			return errUpdateMaintenanceActive
		}
		var end func()
		if v.router.dir != "" {
			var err error
			end, err = acquireSessionAdmission(v.router.dir)
			if err != nil {
				return err
			}
		}
		v.router.mu.Lock()
		if !v.currentLocked(round, maintenance) {
			v.router.mu.Unlock()
			if end != nil {
				end()
			}
			return errUpdateMaintenanceActive
		}
		if e.Kind == rendezvous.KindHello {
			if v.session != "" && v.session != e.SessionID {
				v.router.activityChangedLocked(true)
			}
			v.session = e.SessionID
		}
		if e.Kind == rendezvous.KindOffer {
			v.router.activityChangedLocked(true)
		}
		v.router.mu.Unlock()
		if end != nil {
			end()
		}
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
