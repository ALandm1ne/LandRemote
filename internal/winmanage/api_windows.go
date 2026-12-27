// Package winmanage binds Wire v2 sessions to authenticated local Windows
// processes. Its caller supplies the protected installation and launch records.
package winmanage

import (
	"context"
	"errors"
	"io"
	"sync"

	"landremote/internal/manageipc"
)

var ErrIdentity = errors.New("management endpoint identity mismatch")

// Handler is called with a typed and decoded operation. Authorize must derive
// owner, operator, approval, target and state from the protected supervisor.
// Execute owns the durable revision CAS and receipt transaction.
type Handler interface {
	Authorize(context.Context, Caller, manageipc.Command) (manageipc.Authorization, error)
	Execute(context.Context, Caller, manageipc.Command) manageipc.Reply
}

// Conn permits one request/reply exchange at a time. On worker and view
// channels either endpoint may initiate an exchange in its assigned turn.
type Conn struct {
	mu         sync.Mutex
	session    *manageipc.Session
	server     bool
	persistent bool
	used       bool
	endpoint   Endpoint
	s          stream
	gate       *admission
	verify     func(context.Context) (Caller, error)
	ctx        context.Context
	cancel     context.CancelFunc
	stop       func()
	release    func()
}

func newConn(parent context.Context, s stream, session *manageipc.Session, endpoint Endpoint,
	server, persistent bool, verify func(context.Context) (Caller, error), release func()) *Conn {
	ctx, cancel := context.WithCancel(parent)
	return &Conn{session: session, server: server, persistent: persistent, endpoint: endpoint, s: s,
		verify: verify, ctx: ctx, cancel: cancel, release: release, stop: interrupt(ctx, s)}
}

// Close interrupts in-flight I/O and joins the operation and callback before
// releasing its pins. A handler requests shutdown through context cancellation.
func (c *Conn) Close() error {
	c.cancel()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.session != nil {
		c.stop()
		c.session.Close()
		c.session = nil
		c.release()
	}
	return nil
}

func (c *Conn) direction(outbound bool) manageipc.Direction {
	if c.server == outbound {
		return manageipc.ToClient
	}
	return manageipc.ToServer
}

func (c *Conn) exchange(ctx context.Context, f func(context.Context) error) error {
	if !c.mu.TryLock() {
		return manageipc.ErrBusy
	}
	defer c.mu.Unlock()
	if c.session == nil || c.ctx.Err() != nil || c.used && !c.persistent {
		return io.ErrClosedPipe
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.used = true
	// Canceled frames cannot be resumed on a partially consumed byte stream.
	join := onCancel(ctx, c.cancel)
	defer join()
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	unlink := onCancel(c.ctx, cancel)
	defer unlink()
	err := f(run)
	if run.Err() != nil {
		err = run.Err()
	} else if c.ctx.Err() != nil {
		err = c.ctx.Err()
	}
	if err != nil {
		c.cancel()
	}
	return err
}

func (c *Conn) Invoke(ctx context.Context, req manageipc.Request) (manageipc.Reply, error) {
	rule, ok := manageipc.Lookup(c.endpoint.Channel, c.direction(true), req.Operation)
	if !ok {
		return manageipc.Reply{}, manageipc.ErrAccessDenied
	}
	ctx, cancel := context.WithTimeout(ctx, rule.Deadline)
	defer cancel()
	var reply manageipc.Reply
	err := c.exchange(ctx, func(ctx context.Context) error {
		if _, err := c.verify(ctx); err != nil {
			return err
		}
		if err := c.session.WriteRequest(c.s, c.direction(true), req); err != nil {
			return err
		}
		r, err := c.session.ReadReply(c.s, c.direction(false))
		if err != nil {
			return err
		}
		if _, err = c.verify(ctx); err != nil {
			return err
		}
		reply = r
		return nil
	})
	if err != nil {
		return manageipc.Reply{}, err
	}
	return reply, nil
}

// Handle processes exactly one incoming exchange. There is no socket or raw
// request accessor. Every inbound command passes the same authorizer.
func (c *Conn) Handle(ctx context.Context, h Handler) error {
	if h == nil {
		return manageipc.ErrAccessDenied
	}
	return c.exchange(ctx, func(ctx context.Context) error {
		cmd, err := c.session.ReadRequest(c.s, c.direction(false))
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(ctx, cmd.Rule.Deadline)
		defer cancel()
		defer onCancel(ctx, c.cancel)()
		caller, err := c.verify(ctx)
		if err != nil {
			return err
		}
		reply := c.dispatch(ctx, h, caller, cmd)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err = c.verify(ctx); err != nil {
			return err
		}
		reply.Operation, reply.OperationID = cmd.Request.Operation, cmd.Request.OperationID
		return c.session.WriteReply(c.s, c.direction(true), reply)
	})
}

func (c *Conn) dispatch(ctx context.Context, h Handler, caller Caller, cmd manageipc.Command) manageipc.Reply {
	denied := manageipc.Reply{Code: manageipc.ErrAccessDenied.Error()}
	if c.endpoint.Channel == manageipc.View && !matchesRoute(cmd.Body, c.endpoint.InstanceID) {
		return denied
	}
	if c.gate != nil {
		done, ok := c.gate.take(ctx, caller)
		if !ok {
			return manageipc.Reply{Code: manageipc.ErrBusy.Error()}
		}
		defer done()
	}
	auth, err := h.Authorize(ctx, caller, cmd)
	if err != nil || cmd.Authorize(auth) != nil || ctx.Err() != nil {
		return denied
	}
	latest, err := c.verify(ctx)
	if err != nil || latest != caller || ctx.Err() != nil {
		return denied
	}
	return h.Execute(ctx, caller, cmd)
}
