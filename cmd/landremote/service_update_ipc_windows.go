package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"io"
	"net"
	"time"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
	"landremote/internal/manageipc"
	"landremote/internal/winmanage"
	"landremote/internal/winservice"
	"landremote/internal/winupdate"
)

// A short-lived return channel for a single maintenance projection. Only
// the exact logon and process already authenticated by the B2 Control
// endpoint can exercise it. No listener exists without an eligible caller.
// The pipe name contains a digest, never the HELLO challenge itself.
type serviceTicket struct {
	route   serviceUpdateRoute
	owner   approvalPrincipal
	expires time.Time
	display uint64
	cancel  context.CancelFunc
}

func (r serviceUpdateRoute) pipeName() string {
	return `\\.\pipe\LandRemote-Update-` + updateDigest("update-return", r.ticket)
}

func (u *serviceUpdates) offer(p approvalPrincipal, reply *manageipc.Reply) {
	r, reason := u.current()
	reply.Body.Next = serviceOfferPrefix + reason
	if r == nil {
		return
	}
	reply.Body.Next = serviceOfferPrefix + "invalid"
	w := u.a.control
	if !p.valid() || p.Admin || p.Console != w.consoleEpoch || p.Session != w.user.SessionID || p.Logon != w.user.LogonSID ||
		p.User != w.user.UserSID || p.Auth != w.user.AuthID || !principalLive(p) || u.ctx.Err() != nil || u.active.Load() != nil {
		return
	}
	policy, err := readUpdatePolicy()
	if err != nil || policy != r.policy || !policy.Silent {
		return
	}
	preview := *reply
	preview.ServiceEpoch = w.serviceEpoch
	scope, err := managedInstallProjection(w.writer.latest.Load().Current.InstallationID, preview)
	if err != nil {
		return
	}
	u.ticketMu.Lock()
	defer u.ticketMu.Unlock()
	t := u.ticket
	if t != nil {
		if p != t.owner && principalLive(t.owner) {
			return
		}
		if p != t.owner || scope != t.route.scope || t.route.digest != r.digest || t.display != u.displayEpoch.Load() || time.Until(t.expires) < 10*time.Second {
			t.cancel()
			u.ticket, t = nil, nil
		}
	}
	if t == nil {
		sddl, err := winmanage.PipeSDDL(manageipc.Control, p.Logon)
		if err != nil {
			return
		}
		route := serviceUpdateRoute{ticket: manageipc.NewNonce(), digest: r.digest, target: r.candidate.Version, scope: scope}
		listener, err := winio.ListenPipe(route.pipeName(), &winio.PipeConfig{SecurityDescriptor: sddl, InputBufferSize: 4096, OutputBufferSize: 4096})
		if err != nil {
			return
		}
		t = &serviceTicket{route: route, owner: p, expires: time.Now().Add(2 * time.Minute), display: u.displayEpoch.Load()}
		handshake, cancel := context.WithDeadline(u.ctx, t.expires)
		t.cancel = cancel
		u.ticket = t
		w.join.Go(func() { u.serveTicket(handshake, t, listener) })
	}
	reply.Body.Next, reply.Body.Digest = serviceOfferPrefix+t.route.ticket, t.route.digest
}

func (u *serviceUpdates) serveTicket(handshake context.Context, t *serviceTicket, l net.Listener) {
	stop := context.AfterFunc(handshake, func() { l.Close() })
	conn, err := l.Accept()
	stop()
	t.cancel()
	l.Close()
	u.ticketMu.Lock()
	current := u.ticket == t
	if current {
		u.ticket = nil
	}
	u.ticketMu.Unlock()
	if err != nil {
		return
	}
	defer conn.Close()
	if !current {
		return
	}
	closeOnExit := context.AfterFunc(u.ctx, func() { conn.Close() })
	defer closeOnExit()
	p, r := t.owner, t.route
	w := u.a.control
	fd, ok := conn.(interface{ Fd() uintptr })
	if !ok {
		return
	}
	owner := func() bool {
		var pid uint32
		h := windows.Handle(fd.Fd())
		d := w.writer.latest.Load()
		return windows.GetNamedPipeClientProcessId(h, &pid) == nil && pid == p.PID && consoleClient(h) && principalLive(p) &&
			p.Console == w.consoleEpoch && r.scope.ServiceEpoch == w.serviceEpoch && r.scope.Generation == d.Current.Generation &&
			r.scope.DenyRevision == d.Floor && t.display == u.displayEpoch.Load()
	}
	if !owner() || time.Now().After(t.expires) || conn.SetDeadline(time.Now().Add(5*time.Second)) != nil {
		return
	}
	hello, err := manageipc.ReadHello(conn)
	if err != nil || hello.InstallationID != r.scope.InstallationID || hello.Channel != manageipc.Control || hello.ClientNonce != r.ticket {
		return
	}
	welcome := manageipc.NewWelcome(hello, w.serviceEpoch, w.worker.WorkerEpoch)
	if manageipc.WriteWelcome(conn, welcome) != nil {
		return
	}
	var q manageipc.Request
	if readUpdateFrame(conn, &q) != nil {
		return
	}
	var intent serviceInstallIntent
	if json.Unmarshal(q.Body, &intent, json.RejectUnknownMembers(true)) != nil || !r.accepts(intent) {
		return
	}
	link := serviceUpdateLink{conn: conn, welcome: welcome, intent: intent, valid: owner}
	if !link.matches(q, 1) || !owner() {
		return
	}
	release, _ := u.current()
	if release == nil || release.digest != r.digest || release.candidate.Version != r.target {
		return
	}
	op, err := u.reserve(release, w.gate.Snapshot(), r.scope.AdmissionRevision, intent.ID, owner)
	if err != nil {
		return
	}
	committed := false
	defer func() { op.finish(committed) }()
	if conn.SetDeadline(time.Now().Add(15*time.Minute)) != nil {
		return
	}
	tx, err := op.prepare()
	if err != nil {
		return
	}
	defer tx.Abort()
	if op.authorize() != nil || conn.SetDeadline(time.Now().Add(2*time.Minute)) != nil || link.reply(1, "prepared") != nil {
		return
	}
	q = manageipc.Request{}
	if readUpdateFrame(conn, &q) != nil || !link.matches(q, 2) || op.authorize() != nil {
		return
	}
	op.confirming.Store(true)
	err = tx.Commit(op.ctx)
	committed = err == nil || errors.Is(err, winupdate.ErrCommitUnknown)
	if err == nil {
		_ = link.reply(2, "committed")
	} else if !committed {
		_ = link.reply(2, "aborted")
	}
}

const serviceFrameLimit = 16 << 10

func readUpdateFrame(r io.Reader, v any) error {
	var prefix [4]byte
	if _, err := io.ReadFull(r, prefix[:]); err != nil {
		return err
	}
	size := binary.BigEndian.Uint32(prefix[:])
	if size == 0 || size > serviceFrameLimit {
		return manageipc.ErrInvalidFrame
	}
	raw := make([]byte, int(size))
	if _, err := io.ReadFull(r, raw); err != nil {
		return err
	}
	if raw[0] != '{' || json.Unmarshal(raw, v, json.RejectUnknownMembers(true)) != nil {
		return manageipc.ErrInvalidFrame
	}
	return nil
}

func writeUpdateFrame(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil || len(b) > serviceFrameLimit {
		return manageipc.ErrInvalidFrame
	}
	data := binary.BigEndian.AppendUint32(nil, uint32(len(b)))
	data = append(data, b...)
	n, err := w.Write(data)
	if err == nil && n != len(data) {
		return io.ErrShortWrite
	}
	return err
}

// Exactly two request/receipt pairs. The second message acknowledges the
// revalidated local permit. Only the service can commit the protected ledger.
type serviceUpdateLink struct {
	conn    net.Conn
	welcome manageipc.Welcome
	intent  serviceInstallIntent
	valid   func() bool
	ready   bool
}

func (l *serviceUpdateLink) request(seq uint64) manageipc.Request {
	body, _ := json.Marshal(l.intent)
	op := "update.begin_local"
	if seq == 2 {
		op = "update.confirm_local"
		body = []byte("{}")
	}
	return manageipc.Request{Version: manageipc.Version, ConnectionID: l.welcome.ConnectionID, ServiceEpoch: l.welcome.ServiceEpoch,
		WorkerEpoch: l.welcome.WorkerEpoch, Sequence: seq, Operation: op, OperationID: l.intent.ID, Body: body}
}

func (l *serviceUpdateLink) matches(q manageipc.Request, seq uint64) bool {
	expected := l.request(seq)
	return (seq == 1 || seq == 2) && q.Version == expected.Version && q.Operation == expected.Operation && q.OperationID == expected.OperationID &&
		q.ConnectionID == expected.ConnectionID && q.ServiceEpoch == expected.ServiceEpoch && q.WorkerEpoch == expected.WorkerEpoch &&
		q.Sequence == seq && q.IfRevision == nil && q.TargetSession == "" && bytes.Equal(q.Body, expected.Body)
}

func (l *serviceUpdateLink) response(seq uint64, phase string) manageipc.Reply {
	q := l.request(seq)
	return manageipc.Reply{Version: q.Version, ConnectionID: q.ConnectionID, ServiceEpoch: q.ServiceEpoch, Sequence: seq,
		Operation: q.Operation, OperationID: q.OperationID, Phase: phase, Code: "ok", Committed: phase == "committed"}
}
func (l *serviceUpdateLink) reply(seq uint64, phase string) error {
	return writeUpdateFrame(l.conn, l.response(seq, phase))
}

func dialServiceUpdate(ctx context.Context, loc installationLocator, r serviceUpdateRoute, intent serviceInstallIntent) (updateTransaction, error) {
	login, err := winservice.CurrentConsoleUser()
	if err != nil || !r.accepts(intent) || loc.ID != r.scope.InstallationID {
		return nil, winmanage.ErrIdentity
	}
	server, err := managerBinding(loc)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := winio.DialPipeAccess(ctx, r.pipeName(), winmanage.ClientAccess)
	if err != nil {
		return nil, err
	}
	success := false
	defer func() {
		if !success {
			conn.Close()
		}
	}()
	fd, ok := conn.(interface{ Fd() uintptr })
	if !ok {
		return nil, winmanage.ErrIdentity
	}
	valid := func() bool {
		h := windows.Handle(fd.Fd())
		var pid uint32
		current, e := managerBinding(loc)
		user, ue := winservice.CurrentConsoleUser()
		return e == nil && current == server && ue == nil && user == login &&
			windows.GetNamedPipeServerProcessId(h, &pid) == nil && pid == server.PID && systemServer(h)
	}
	hello := manageipc.NewHello(manageipc.Control, loc.ID, "")
	hello.ClientNonce = r.ticket
	if conn.SetDeadline(time.Now().Add(5*time.Second)) != nil || !valid() || manageipc.WriteHello(conn, hello) != nil {
		return nil, winmanage.ErrIdentity
	}
	welcome, err := manageipc.ReadWelcome(conn)
	if err != nil || welcome.InstallationID != loc.ID || welcome.Channel != hello.Channel || welcome.ClientNonce != hello.ClientNonce ||
		welcome.ServiceEpoch != r.scope.ServiceEpoch || !manageipc.ValidID(welcome.WorkerEpoch) {
		return nil, winmanage.ErrIdentity
	}
	l := &serviceUpdateLink{conn: conn, welcome: welcome, intent: intent, valid: valid}
	if !valid() || writeUpdateFrame(conn, l.request(1)) != nil {
		return nil, winmanage.ErrIdentity
	}
	success = true
	return l, nil
}

var errServiceAborted = errors.New("系统服务已中止更新，未提交安装")

func (l *serviceUpdateLink) receive(ctx context.Context, seq uint64, phase string, limit time.Duration) error {
	stop := context.AfterFunc(ctx, func() { l.conn.Close() })
	defer stop()
	var reply manageipc.Reply
	if l.conn.SetDeadline(time.Now().Add(limit)) != nil || readUpdateFrame(l.conn, &reply) != nil {
		return manageipc.ErrInvalidFrame
	}
	want, _ := json.Marshal(l.response(seq, phase))
	got, _ := json.Marshal(reply)
	if seq == 2 && reply.Phase == "aborted" {
		aborted, _ := json.Marshal(l.response(seq, "aborted"))
		if bytes.Equal(aborted, got) {
			return errServiceAborted
		}
	}
	if !bytes.Equal(want, got) {
		return manageipc.ErrInvalidFrame
	}
	return nil
}

func (l *serviceUpdateLink) WaitElevationReady(ctx context.Context) error {
	if l.ready || l.receive(ctx, 1, "prepared", 15*time.Minute) != nil || !l.valid() {
		return winmanage.ErrIdentity
	}
	l.ready = true
	return nil
}

func (l *serviceUpdateLink) Abort(context.Context) error { return l.conn.Close() }

func (l *serviceUpdateLink) Commit(ctx context.Context, watch []uint32) error {
	defer l.conn.Close()
	if !l.ready || len(watch) != 0 || ctx.Err() != nil || !l.valid() {
		return winmanage.ErrIdentity
	}
	l.ready = false
	if writeUpdateFrame(l.conn, l.request(2)) != nil {
		return winupdate.ErrCommitUnknown
	}
	if err := l.receive(ctx, 2, "committed", time.Minute); err != nil {
		if errors.Is(err, errServiceAborted) {
			return err
		}
		return winupdate.ErrCommitUnknown
	}
	return nil
}
