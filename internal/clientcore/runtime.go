package clientcore

import (
	"context"
	"errors"
	"math"
	"sync"

	"landremote/internal/media"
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
	ReadOnly                   bool
	Audio                      bool
	Display                    bool
	FileTransfer               bool
	ControlMode                string
	PresentAttestationCaps     media.PresentAttestationCaps
	OnControl                  func(ControlEvent)
	PeerID, ProfileID          string
	Hardware, Policy, Approved DecodeLimits
	Sink                       VideoSink
}

// Lock order is Runtime -> Session -> control -> Presentation.
// Native callbacks always run unlocked. Control serializes admission
// and bounded binary writes on the session's private channel.
type Runtime struct {
	mu                        sync.Mutex
	ports                     Ports
	history, controlHistory   CapabilityHistory
	presentFloor, editorFloor uint64
	generation                uint64
	current                   *Session
	closed                    bool
}

func NewRuntime(ports Ports) *Runtime {
	if ports.Clock == nil {
		ports.Clock = realClock{}
	}
	return &Runtime{ports: ports}
}

// Start reserves a new local generation before starting any I/O. A reconnect
// has its own session ID, decoder lifetime and authenticated path.
func (r *Runtime) Start(parent context.Context, req Request) (*Session, error) {
	if err := parent.Err(); err != nil {
		return nil, err
	}
	if err := req.normalizeMode(); err != nil {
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
	if r.generation == math.MaxUint64 {
		r.mu.Unlock()
		return nil, ErrRetired
	}
	r.generation++
	s := &Session{runtime: r, req: req, id: id, epoch: r.generation, state: Authorizing,
		replay: rendezvous.NewReplayGuard(), done: make(chan struct{}), workerDone: make(chan struct{})}
	s.ctx, s.cancel = context.WithCancel(parent)
	if !req.ReadOnly {
		s.control = newControl(s, r.presentFloor, r.editorFloor)
	}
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
