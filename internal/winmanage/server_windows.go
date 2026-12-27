package winmanage

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
	"landremote/internal/manageipc"
)

func Supported() bool { return true }

// The single approved Console Worker must not accept a second route under
// a different name, even if the host constructed a second Server value.
var viewListener atomic.Bool

// Server is shared by the supervisor's listeners. The single view listener
// belongs to the designated SYSTEM Console Worker. A canceled listener must
// fully drain before it can be replaced.
type Server struct {
	listening sync.Map
}

type ServerConfig struct {
	Endpoint                  Endpoint
	Console                   *Console
	ServiceEpoch, WorkerEpoch string
	Route                     *Route
	Persistent                bool

	// Resolve consults the protected launch/installation policy on every
	// exchange. The argument contains primary token and process facts only.
	Resolve func(context.Context, Caller) (Binding, error)
}

type listener struct {
	cfg   ServerConfig
	lease consoleLease
	gate  *admission
	run   func(context.Context, *Conn)
}

// Serve blocks until shutdown. run owns the sequence of Handle and Invoke
// calls, and must honor ctx. No client receives the raw stream.
func (s *Server) Serve(ctx context.Context, cfg ServerConfig, run func(context.Context, *Conn)) error {
	name, err := cfg.Endpoint.Name()
	if err != nil {
		return err
	}
	ch := cfg.Endpoint.Channel
	if cfg.Resolve == nil || run == nil || !manageipc.ValidID(cfg.ServiceEpoch) ||
		((ch == manageipc.Worker || ch == manageipc.View) && !manageipc.ValidID(cfg.WorkerEpoch)) ||
		(ch == manageipc.View) != (cfg.Route != nil) {
		return ErrIdentity
	}
	if _, busy := s.listening.LoadOrStore(ch, true); busy {
		return manageipc.ErrBusy
	}
	defer s.listening.Delete(ch)
	if ch == manageipc.View {
		if !viewListener.CompareAndSwap(false, true) {
			return manageipc.ErrBusy
		}
		defer viewListener.Store(false)
	}
	lease, err := leaseFor(cfg.Console, ch)
	if err != nil {
		return err
	}
	sddl, err := PipeSDDL(ch, lease.LogonSID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer onCancel(lease.ctx, cancel)()
	l := listener{cfg: cfg, lease: lease, gate: newAdmission(ch), run: run}
	return servePipes(ctx, name, sddl, capacity(ch), l.accept)
}

// Each slot owns one handle. Create its replacement before releasing the
// current one, even after malformed input. An initial name collision is fatal.
func servePipes(ctx context.Context, name, sddl string, n int, accept func(context.Context, windows.Handle, stream)) error {
	ctx, cancel := context.WithCancelCause(ctx)
	var wg sync.WaitGroup
	for i := 0; i < n && ctx.Err() == nil; i++ {
		h, err := createPipe(name, sddl, i == 0)
		if err != nil {
			cancel(err)
			break
		}
		wg.Add(1)
		go func(h windows.Handle) {
			defer wg.Done()
			for {
				err := connect(ctx, h)
				var s stream
				if err == nil {
					f, e := winio.NewOpenFile(h)
					if e != nil {
						windows.CloseHandle(h)
						cancel(e)
						return
					}
					s = f.(stream)
					accept(ctx, h, s)
				} else if err != windows.ERROR_NO_DATA && err != windows.ERROR_BROKEN_PIPE {
					cancel(err)
				}
				var next windows.Handle
				if ctx.Err() == nil {
					next, err = createPipe(name, sddl, false)
					if err != nil {
						cancel(err)
						next = 0
					}
				}
				if s != nil {
					_ = s.Close()
				} else {
					_ = windows.CloseHandle(h)
				}
				if next == 0 {
					return
				}
				h = next
			}
		}(h)
	}
	wg.Wait()
	cancel(nil)
	return context.Cause(ctx)
}

func (l *listener) accept(parent context.Context, h windows.Handle, s stream) {
	ctx, cancel := context.WithTimeout(parent, HandshakeTimeout)
	defer cancel()
	stop := interrupt(ctx, s)
	defer func() {
		if stop != nil {
			stop()
		}
	}()
	p, err := pinPeer(h, false)
	if err != nil {
		return
	}
	defer p.close()
	// A single reader consumes exactly the HELLO. Do not buffer the next
	// frame before binding the security context associated with this read.
	hello, err := manageipc.ReadHello(s)
	if err != nil || hello.Channel != l.cfg.Endpoint.Channel || hello.InstallationID != l.cfg.Endpoint.InstallationID {
		return
	}
	effective, err := identify(h)
	if err != nil || !p.sameToken(effective) || ctx.Err() != nil {
		return
	}
	binding, err := l.cfg.Resolve(ctx, p.facts)
	if err != nil {
		return
	}
	verify := func(ctx context.Context) (Caller, error) {
		if ctx.Err() != nil {
			return Caller{}, ctx.Err()
		}
		fresh, err := l.cfg.Resolve(ctx, p.facts)
		if err != nil || fresh != binding {
			return Caller{}, ErrIdentity
		}
		return p.verify(h, false, binding, l.cfg.Endpoint, l.lease)
	}
	if _, err = p.verify(h, false, binding, l.cfg.Endpoint, l.lease); err != nil || ctx.Err() != nil {
		return
	}
	switch hello.Channel {
	case manageipc.Worker:
		// One main binding, with a second listener reserved for reconstruction.
		select {
		case l.gate.worker <- struct{}{}:
			defer func() { <-l.gate.worker }()
		default:
			return
		}
	case manageipc.View:
		if l.cfg.Route.consume(l.cfg.Endpoint, l.cfg.WorkerEpoch, binding, hello.RouteToken) != nil {
			return
		}
	}
	w := manageipc.NewWelcome(hello, l.cfg.ServiceEpoch, l.cfg.WorkerEpoch)
	session, err := manageipc.NewSession(hello, w, l.cfg.Persistent)
	if err != nil {
		return
	}
	err = manageipc.WriteWelcome(s, w)
	stop()
	stop = nil
	if err != nil || ctx.Err() != nil {
		session.Close()
		return
	}
	cancel()
	// The listener, not the callback, owns the native handle and process pin.
	c := newConn(parent, s, session, l.cfg.Endpoint, true, l.cfg.Persistent, verify, func() {})
	c.gate = l.gate
	defer c.Close()
	l.run(c.ctx, c)
}
