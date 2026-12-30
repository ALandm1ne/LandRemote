package main

import (
	"context"
	"errors"
	"time"

	"landremote/internal/assist"
	"landremote/internal/rendezvous"
)

type assistInbound struct {
	*assistTask
	gate assistInputGate
	revoked chan struct{}
}

func (a *assistRuntime) publish(ctx context.Context, task *assistTask, signal assistSignal, id string) {
	defer func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.disableLocked()
		a.host = nil
		close(task.done)
	}()
	signal.cfg.Route = assist.RouteKey(signal.origin, id)
	backoff := time.Second
	for ctx.Err() == nil {
		a.mu.Lock()
		if !a.state.AllowIncoming {
			a.mu.Unlock()
			return
		}
		slot, cancel := context.WithCancel(ctx)
		code := a.state.Code
		a.cancelSlot = cancel
		a.state.HostPhase, a.state.HostError = "publishing", ""
		a.mu.Unlock()

		err := a.serveSlot(slot, signal, id, code)
		cancel()
		a.mu.Lock()
		a.cancelSlot = nil
		if ctx.Err() != nil {
			a.mu.Unlock()
			return
		}
		switch {
		case code != a.state.Code || err == nil:
			backoff = time.Second
		case errors.Is(err, rendezvous.ErrAssistSlotLocked):
			_ = a.rotateLocked()
			backoff = time.Second
		default:
			a.state.HostPhase, a.state.HostError = "error", assistConnectionError(err)
			a.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(30*time.Second, backoff*2)
			continue
		}
		a.mu.Unlock()
	}
}

// The directory owns the outer socket for the entire session. Forward
// cancellation until consume, then let the authenticated stream send Bye
// and flush its final record before shutting down the WebSocket.
func (a *assistRuntime) serveSlot(ctx context.Context, signal assistSignal, id, code string) error {
	socket, closeSocket := context.WithCancel(context.WithoutCancel(ctx))
	defer closeSocket()
	abort := context.AfterFunc(ctx, closeSocket)
	defer abort()
	host, err := rendezvous.DialAssistHost(socket, signal.cfg)
	if err != nil {
		return err
	}
	defer host.Close()
	phase := func(name string) {
		a.mu.Lock()
		if ctx.Err() == nil {
			a.state.HostPhase = name
		}
		a.mu.Unlock()
	}
	for {
		phase("ready")
		attempt, err := host.AcceptAttempt(ctx)
		if err != nil {
			return err
		}
		phase("connecting")
		auth, cancel := context.WithTimeout(ctx, 8*time.Second)
		channel, err := assist.HandshakeHost(auth, attempt.Conn(), assist.HandshakeConfig{
			Origin: signal.origin, AssistID: id, Code: code, Attempt: attempt.Attempt(),
		})
		cancel()
		if err != nil {
			release, stop := context.WithTimeout(ctx, 2*time.Second)
			err = attempt.Release(release)
			stop()
			if err != nil {
				return err
			}
			continue
		}
		defer channel.Close()
		release, err := a.reserveInbound()
		if err != nil {
			return err
		}
		defer release()
		consume, stop := context.WithTimeout(ctx, 2*time.Second)
		err = attempt.Consume(consume)
		stop()
		if err != nil {
			return err
		}
		abort()
		return a.serveInbound(ctx, signal, channel)
	}
}

// Publish the admission revision before consuming the reservation so an
// updater cannot act on an earlier idle snapshot.
func (a *assistRuntime) reserveInbound() (func(), error) {
	release, err := acquireSessionLease(a.dir)
	if err != nil {
		return nil, err
	}
	m := a.model
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.maintenance || m.ctx.Err() != nil || m.assistInbound {
		release()
		return nil, errUpdateMaintenanceActive
	}
	m.assistInbound = true
	m.activityChangedLocked(true)
	return func() {
		m.mu.Lock()
		m.assistInbound = false
		m.activityChangedLocked(false)
		m.mu.Unlock()
		release()
	}, nil
}

func (a *assistRuntime) serveInbound(parent context.Context, signal assistSignal, channel *assist.Channel) error {
	ctx, task := newAssistTask(parent)
	defer task.cancel()
	in := &assistInbound{assistTask:task, revoked:make(chan struct{}, 1)}
	a.mu.Lock()
	if ctx.Err() != nil || !a.state.AllowIncoming {
		a.mu.Unlock()
		return context.Canceled
	}
	a.inbound = in
	a.mu.Unlock()

	_ = a.runAssistSession(ctx, signal, channel, in, nil, false)
	in.gate.Revoke()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.inbound = nil
	if a.state.AllowIncoming {
		a.state.HostPhase = "publishing"
		if a.state.RefreshPolicy == assist.RefreshAfterSession || a.dueLocked() {
			_ = a.rotateLocked()
		}
	}
	close(task.done)
	// Every consumed slot is terminal. A media or helper failure must
	// never disable the next invitation or count as an auth failure.
	return nil
}
