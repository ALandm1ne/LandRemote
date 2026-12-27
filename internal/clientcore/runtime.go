package clientcore

import (
	"context"
	"errors"
	"math"
	"sync"

	"landremote/internal/rendezvous"
)

var (
	ErrClosed      = errors.New("controller: closed")
	ErrBusy        = errors.New("controller: session already active")
	ErrPorts       = errors.New("controller: platform adapters unavailable")
	ErrNegotiation = errors.New("controller: invalid negotiation or path")
	ErrOverloaded  = errors.New("controller: decoder overloaded")
)

type Request struct {
	PeerID, ProfileID          string
	Hardware, Policy, Approved DecodeLimits
	Sink                       VideoSink
}

// Lock order is Runtime -> Session -> epoch -> Presentation -> input.
// Epoch and input state are owned by the session worker. No port call,
// wait or callback runs under an application lock.
type Runtime struct {
	mu      sync.Mutex
	ports   Ports
	history CapabilityHistory
	epoch   uint64
	current *Session
	closed  bool
}

func NewRuntime(ports Ports) *Runtime {
	if ports.Clock == nil {
		ports.Clock = realClock{}
	}
	return &Runtime{ports: ports}
}

// Start reserves a single epoch before starting any I/O. The returned
// session reports asynchronous failures through Wait. A reconnect always
// uses a fresh session ID, sink, authenticated path and epoch.
func (r *Runtime) Start(parent context.Context, req Request) (*Session, error) {
	if err := parent.Err(); err != nil {
		return nil, err
	}
	p := r.ports
	if p.Repository == nil || p.Policy == nil || p.Factory == nil || p.Signal == nil || p.Identity == nil || req.Sink == nil || req.PeerID == "" {
		return nil, ErrPorts
	}
	if _, err := IntersectBudget(req.Hardware, req.Policy, req.Approved, DecodeLimits{}); err != nil {
		return nil, err
	}
	id, err := rendezvous.RandomHex(16)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, ErrClosed
	}
	if r.current != nil {
		r.mu.Unlock()
		return nil, ErrBusy
	}
	// Reserve one further epoch for the terminal BYE.
	if r.epoch >= math.MaxUint64-1 {
		r.mu.Unlock()
		return nil, ErrRetired
	}
	r.epoch++
	s := &Session{runtime: r, req: req, id: id, epoch: r.epoch, state: Authorizing,
		replay: rendezvous.NewReplayGuard(), done: make(chan struct{}), workerDone: make(chan struct{})}
	s.ctx, s.cancel = context.WithCancel(parent)
	r.current = s
	r.mu.Unlock()
	context.AfterFunc(s.ctx, func() { s.BeginClose() })
	go s.run()
	return s, nil
}

func (r *Runtime) Current() *Session {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.current
}

func (r *Runtime) Disconnect() {
	if s := r.Current(); s != nil {
		s.BeginClose()
	}
}

func (r *Runtime) Close() error {
	r.mu.Lock()
	r.closed = true
	s := r.current
	r.mu.Unlock()
	if s == nil {
		return nil
	}
	s.BeginClose()
	return s.Wait()
}
