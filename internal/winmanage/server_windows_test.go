package winmanage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"landremote/internal/manageipc"
)

type emergencyHandler struct{}

func (emergencyHandler) Authorize(context.Context, Caller, manageipc.Command) (manageipc.Authorization, error) {
	return manageipc.Authorization{Caller: manageipc.CallerC0, State: manageipc.Draining}, nil
}
func (emergencyHandler) Execute(_ context.Context, _ Caller, c manageipc.Command) manageipc.Reply {
	if c.Request.Operation != "policy.revoke" || c.Request.Body != nil {
		return manageipc.Reply{Code: "access-denied"}
	}
	return manageipc.Reply{Code: "ok", Committed: true, Applied: true}
}

func TestPipeHandshakeBinding(t *testing.T) {
	facts, name, err := processFacts(windows.CurrentProcess())
	if err != nil {
		t.Fatal(err)
	}
	e := Endpoint{Channel: manageipc.Emergency, InstallationID: manageipc.NewID()}
	binding := Binding{InstallationID: e.InstallationID, PID: facts.PID, ParentPID: facts.ParentPID,
		SessionID: facts.SessionID, ProcessCreated: facts.ProcessCreated, Image: testImage(t, name), Class: ConsoleProcess}
	lease := consoleLease{ConsoleUser: ConsoleUser{SessionID: facts.SessionID, UserSID: facts.UserSID,
		LogonSID: facts.LogonSID, AuthID: facts.AuthID}, epoch: 1, ctx: t.Context()}
	facts.ProcessClass, facts.ConsoleEpoch = ConsoleProcess, lease.epoch
	for _, stale := range []bool{false, true} {
		want := binding
		if stale {
			want.ProcessCreated++
		}
		h, s, _, c := pair(t)
		ctx, cancel := context.WithTimeout(t.Context(), HandshakeTimeout)
		defer cancel()
		defer interrupt(ctx, c)()
		done := make(chan struct{})
		dispatched := make(chan error, 1)
		cfg := ServerConfig{Endpoint: e, ServiceEpoch: manageipc.NewID(),
			Resolve: func(context.Context, Caller) (Binding, error) { return want, nil }}
		l := listener{cfg: cfg, lease: lease, gate: newAdmission(e.Channel),
			run: func(ctx context.Context, conn *Conn) { dispatched <- conn.Handle(ctx, emergencyHandler{}) }}
		go func() {
			defer close(done)
			defer s.Close()
			l.accept(ctx, h, s)
		}()
		hello := manageipc.NewHello(e.Channel, e.InstallationID, "")
		w, err := clientHandshake(c, hello)
		if stale || !lease.current() || !facts.allowed(e.Channel, false, lease) {
			if err == nil {
				t.Fatal("unauthorized process received WELCOME")
			}
			<-done
			if len(dispatched) != 0 {
				t.Fatal("dispatched unverified process")
			}
			if !stale {
				t.Logf("test token denied (active console=%t, interactive=%t, restricted=%t, network=%t, app container=%t)",
					lease.current(), facts.Interactive, facts.Restricted, facts.Network, facts.AppContainer)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		session, err := manageipc.NewSession(hello, w, false)
		if err != nil {
			t.Fatal(err)
		}
		if err = session.WriteRequest(c, manageipc.ToServer, manageipc.Request{Operation: "policy.revoke", OperationID: manageipc.NewID()}); err != nil {
			t.Fatal(err)
		}
		r, err := session.ReadReply(c, manageipc.ToClient)
		if err != nil || !r.Applied {
			t.Fatal("expected emergency receipt", err)
		}
		<-done
		if err := <-dispatched; err != nil {
			t.Fatal(err)
		}
	}
}

// An unprivileged NTFS account can exercise the kernel transport and effective
// token, but is not a production SYSTEM listener. Use only the disposable DACL.
func emergencyRPC(ctx context.Context, h windows.Handle, s stream, a *admission) error {
	defer interrupt(ctx, s)()
	p, err := pinPeer(h, false)
	if err != nil {
		return err
	}
	defer p.close()
	hello, err := manageipc.ReadHello(s)
	if err != nil {
		return err
	}
	effective, err := identify(h)
	if err != nil || !p.sameToken(effective) {
		return ErrIdentity
	}
	w := manageipc.NewWelcome(hello, manageipc.NewID(), "")
	session, err := manageipc.NewSession(hello, w, false)
	if err != nil {
		return err
	}
	if err = manageipc.WriteWelcome(s, w); err != nil {
		return err
	}
	verified := func(context.Context) (Caller, error) { return p.facts, nil }
	conn := newConn(ctx, s, session, Endpoint{Channel: hello.Channel}, true, false, verified, func() {})
	defer conn.Close()
	conn.gate = a
	return conn.Handle(ctx, emergencyHandler{})
}

func TestEmergencyCapacity(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ordinary := newAdmission(manageipc.Control)
	emergency := newAdmission(manageipc.Emergency)
	if cap(ordinary.slots) != 64 || cap(emergency.slots) != 4 {
		t.Fatal("incorrect queue bounds")
	}
	for i := range 16 {
		c := Caller{UserSID: fmt.Sprint(i)}
		for range 4 {
			release, ok := ordinary.take(ctx, c)
			if !ok {
				t.Fatal("premature saturation")
			}
			defer release()
		}
		if _, ok := ordinary.take(ctx, c); ok {
			t.Fatal("exceeded principal cap")
		}
	}
	if _, ok := ordinary.take(ctx, Caller{UserSID: "other"}); ok {
		t.Fatal("exceeded queue cap")
	}
	if capacity(manageipc.Control) != 16 || capacity(manageipc.Emergency) != 4 || capacity(manageipc.Worker) != 2 ||
		capacity(manageipc.Maint) != 2 || capacity(manageipc.View) != 1 || capacity(manageipc.Admin) != 4 {
		t.Fatal("incorrect listener capacity")
	}

	controlName := testName(t, manageipc.Control)
	emergencyName := testName(t, manageipc.Emergency)
	sd := testSD(t)
	entered := make(chan struct{}, 16)
	stopped := make(chan error, 2)
	result := make(chan error, 1)
	go func() {
		stopped <- servePipes(ctx, controlName, sd, 16, func(ctx context.Context, h windows.Handle, s stream) {
			defer interrupt(ctx, s)()
			entered <- struct{}{}
			_, _ = manageipc.ReadHello(s)
		})
	}()
	go func() {
		stopped <- servePipes(ctx, emergencyName, sd, 4, func(ctx context.Context, h windows.Handle, s stream) {
			result <- emergencyRPC(ctx, h, s, emergency)
		})
	}()
	joined := false
	defer func() {
		cancel()
		if !joined {
			for range 2 {
				select {
				case <-stopped:
				case <-time.After(HandshakeTimeout):
					t.Error("listener cancellation stuck")
				}
			}
		}
	}()
	dial := func(name string) stream {
		for {
			s, _, err := openClient(ctx, name)
			if err == nil {
				t.Cleanup(func() { s.Close() })
				deadline, _ := ctx.Deadline()
				_ = s.SetDeadline(deadline)
				return s
			}
			if !errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || ctx.Err() != nil {
				t.Fatal("dial", err)
			}
			time.Sleep(time.Millisecond)
		}
	}
	for range 16 {
		dial(controlName)
	}
	for range 16 {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("control slots not occupied")
		}
	}

	socket := dial(emergencyName)
	hello := manageipc.NewHello(manageipc.Emergency, manageipc.NewID(), "")
	w, err := clientHandshake(socket, hello)
	if err != nil {
		t.Fatal("emergency handshake", err)
	}
	session, err := manageipc.NewSession(hello, w, false)
	if err != nil {
		t.Fatal(err)
	}
	conn := newConn(ctx, socket, session, Endpoint{Channel: hello.Channel}, false, false, func(context.Context) (Caller, error) { return Caller{}, nil }, func() {})
	defer conn.Close()
	req := manageipc.Request{Operation: "policy.revoke", OperationID: manageipc.NewID()}
	reply, err := conn.Invoke(ctx, req)
	if err != nil || reply.Code != "ok" || !reply.Applied {
		t.Fatalf("emergency unavailable %+v %v", reply, err)
	}
	if _, err = conn.Invoke(ctx, req); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal("short connection reused", err)
	}
	if err = <-result; err != nil {
		t.Fatal(err)
	}
	cancel()
	joined = true
	for range 2 {
		select {
		case err := <-stopped:
			if !errors.Is(err, context.Canceled) {
				t.Fatal("listener error", err)
			}
		case <-time.After(HandshakeTimeout):
			t.Fatal("listener did not join")
		}
	}
}
