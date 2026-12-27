package winmanage

import (
	"context"

	"landremote/internal/manageipc"
)

// ClientConfig uses the protected locator (service) or the approved Worker
// launch record (view). In particular, Server is never learned from WELCOME.
type ClientConfig struct {
	Endpoint     Endpoint
	Server       Binding
	ServiceName  string
	Console      *Console
	ServiceEpoch string
	WorkerEpoch  string
	RouteToken   string
	Persistent   bool
}

func (cfg ClientConfig) checkSCM() error {
	if cfg.Endpoint.Channel == manageipc.View {
		if cfg.Server.Class != WorkerProcess || !manageipc.ValidID(cfg.WorkerEpoch) ||
			!manageipc.ValidID(cfg.ServiceEpoch) || !manageipc.ValidNonce(cfg.RouteToken) {
			return ErrIdentity
		}
		return nil
	}
	if cfg.Server.Class != ServiceProcess || cfg.RouteToken != "" {
		return ErrIdentity
	}
	pid, err := runningPID(cfg.ServiceName)
	if err != nil {
		return err
	}
	if pid != cfg.Server.PID {
		return ErrIdentity
	}
	return nil
}

func Dial(ctx context.Context, cfg ClientConfig) (*Conn, error) {
	name, err := cfg.Endpoint.Name()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, HandshakeTimeout)
	defer cancel()
	lease, err := leaseFor(cfg.Console, cfg.Endpoint.Channel)
	if err != nil {
		return nil, err
	}
	defer onCancel(lease.ctx, cancel)()
	if err = cfg.checkSCM(); err != nil {
		return nil, err
	}
	socket, h, err := openClient(ctx, name)
	if err != nil {
		return nil, err
	}
	p, err := pinPeer(h, true)
	if err != nil {
		socket.Close()
		return nil, err
	}
	release := func() { socket.Close(); p.close() }
	verified := false
	defer func() {
		if !verified {
			release()
		}
	}()
	check := func(ctx context.Context) (Caller, error) {
		if ctx.Err() != nil {
			return Caller{}, ctx.Err()
		}
		c, err := p.verify(h, true, cfg.Server, cfg.Endpoint, lease)
		if err != nil {
			return Caller{}, err
		}
		if err = cfg.checkSCM(); err != nil {
			return Caller{}, err
		}
		return c, ctx.Err()
	}
	if _, err = check(ctx); err != nil {
		return nil, err
	}
	// The first byte (including the one-use view credential) goes only to
	// the verified service/Worker. Pin that process until the pipe closes.
	hello := manageipc.NewHello(cfg.Endpoint.Channel, cfg.Endpoint.InstallationID, cfg.RouteToken)
	stop := interrupt(ctx, socket)
	w, err := clientHandshake(socket, hello)
	stop()
	if err != nil {
		return nil, err
	}
	if cfg.ServiceEpoch != "" && w.ServiceEpoch != cfg.ServiceEpoch || w.WorkerEpoch != cfg.WorkerEpoch {
		return nil, ErrIdentity
	}
	if _, err = check(ctx); err != nil {
		return nil, err
	}
	session, err := manageipc.NewSession(hello, w, cfg.Persistent)
	if err != nil {
		return nil, err
	}
	verified = true
	return newConn(lease.ctx, socket, session, cfg.Endpoint, false, cfg.Persistent, check, release), nil
}

func clientHandshake(s stream, hello manageipc.Hello) (manageipc.Welcome, error) {
	if err := manageipc.WriteHello(s, hello); err != nil {
		return manageipc.Welcome{}, err
	}
	return manageipc.ReadWelcome(s)
}
