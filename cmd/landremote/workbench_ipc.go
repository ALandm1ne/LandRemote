package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"time"

	"landremote/internal/rendezvous"
)

// The viewer gets one peer-bound signaling route. Host lifetime, pairing,
// credentials, and local file operations are deliberately outside this API.
type workbenchConn interface {
	io.ReadWriteCloser
	SetDeadline(time.Time) error
	SetReadDeadline(time.Time) error
	SetWriteDeadline(time.Time) error
}
type workbenchDialer func(context.Context) (workbenchConn, error)

const workbenchTimeout = 2500 * time.Millisecond

type workbenchRequest struct {
	Version int
	Op      string
	Peer    string
	Allowed *bool
}

type workbenchSnapshot struct {
	Peers                []PeerStatus
	Host                 string
	Busy, ControlAllowed bool
	ActiveSessions       int
	SessionBusy          bool
	DeviceID             string
	// Only used by the native resident UI.
	local      rendezvous.HostStatusPayload
	connected  bool
	diagnostic string
}

type workbenchReply struct {
	Version int
	Code    string
	workbenchSnapshot
	Connected, Online bool
	Maintenance       *MaintenanceStatus `json:",omitempty"`
	InboundState      string             `json:",omitempty"`
	OutboundState     string             `json:",omitempty"`
	SuperScreenActive bool               `json:",omitempty"`
}

var errWorkbench = errors.New("workbench unavailable")

func maintenanceOperation(op string) bool {
	return op == "begin-maintenance" || op == "maintenance-status" || op == "abort-maintenance"
}

func writeWorkbench(c workbenchConn, v any) error {
	data, err := json.Marshal(v)
	if err != nil || len(data) > 1<<20 {
		return errWorkbench
	}
	if err = c.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
		return err
	}
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(data)))
	if _, err = c.Write(header[:]); err != nil {
		return err
	}
	_, err = c.Write(data)
	return err
}

func readWorkbench(c workbenchConn, v any, limit uint32, required ...string) error {
	var header [4]byte
	if _, err := io.ReadFull(c, header[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint32(header[:])
	if n == 0 || n > limit {
		return errWorkbench
	}
	data := make([]byte, n)
	if _, err := io.ReadFull(c, data); err != nil {
		return err
	}
	return decodeSettings(data, v, required...)
}

func serveWorkbenchConn(ctx context.Context, c workbenchConn, r *residentRun, verifyClient func() bool) {
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	var q workbenchRequest
	if c.SetDeadline(time.Now().Add(workbenchTimeout)) != nil || readWorkbench(c, &q, 1024) != nil || q.Version != 1 || r.stopped() || (q.Op == "set-control") != (q.Allowed != nil) || (q.Op == "open-viewer") != (q.Peer != "") {
		return
	}
	reply := workbenchReply{Version: 1, Code: "ok"}
	switch q.Op {
	case "begin-maintenance", "maintenance-status", "abort-maintenance":
		// A console switch during the handshake must not transfer authority.
		if ctx.Err() != nil || !verifyClient() {
			return
		}
		var s MaintenanceStatus
		var err error
		switch q.Op {
		case "begin-maintenance":
			s, err = r.beginMaintenance()
		case "abort-maintenance":
			s = r.abortMaintenance()
		case "maintenance-status":
			var a SessionActivitySnapshot
			s, a, err = r.maintenanceStatus()
			reply.Busy, reply.ActiveSessions, reply.SessionBusy = a.Busy, a.ActiveSessions, a.SessionBusy
			reply.InboundState, reply.OutboundState = a.InboundState, a.OutboundState
			reply.SuperScreenActive = a.SuperScreenActive
		}
		if err != nil || r.stopped() {
			return
		}
		reply.Maintenance = &s
	case "open-viewer":
		serveWorkbenchViewer(ctx, c, r, q.Peer)
		return
	case "snapshot", "refresh", "set-control", "disconnect":
		wait, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		defer cancel()
		reply.Code = r.command(wait, q)
		if r.stopped() || ctx.Err() != nil {
			return
		}
		s := r.observation()
		if s == nil {
			return
		}
		// The workbench only needs presentation fields and signed readiness.
		for i := range s.Peers {
			p := &s.Peers[i]
			p.LANIP, p.Hostname, p.ActivePeer = "", "", ""
			p.Label = statusDeviceName(*p)
		}
		r.router.mu.Lock()
		s.SessionBusy = s.SessionBusy || r.router.viewer != nil
		r.router.mu.Unlock()
		reply.workbenchSnapshot = *s
	default:
		return
	}
	_ = writeWorkbench(c, reply)
}

// On success the caller owns the pipe. The handshake is bounded even when
// a client connects to a stalled or restarting worker.
func requestWorkbench(parent context.Context, dial workbenchDialer, q workbenchRequest) (workbenchReply, workbenchConn, error) {
	ctx, cancel := context.WithTimeout(parent, workbenchTimeout)
	defer cancel()
	var reply workbenchReply
	c, err := dial(ctx)
	if err != nil {
		return reply, nil, err
	}
	deadline, _ := ctx.Deadline()
	q.Version = 1
	var fields []string
	if maintenanceOperation(q.Op) {
		fields = []string{"Maintenance", "Busy", "ActiveSessions", "SessionBusy"}
	} else if q.Op != "open-viewer" {
		fields = []string{"Busy", "ActiveSessions", "SessionBusy", "ControlAllowed", "Host", "Peers", "DeviceID"}
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	if c.SetDeadline(deadline) != nil || writeWorkbench(c, q) != nil || readWorkbench(c, &reply, 1<<20, fields...) != nil || reply.Version != 1 || reply.Code == "" || ctx.Err() != nil {
		c.Close()
		return workbenchReply{}, nil, errWorkbench
	}
	return reply, c, nil
}

func workerSnapshot(ctx context.Context, dial workbenchDialer, q workbenchRequest) (*workbenchSnapshot, string) {
	reply, c, err := requestWorkbench(ctx, dial, q)
	if err != nil {
		return nil, "service-unavailable"
	}
	defer c.Close()
	s := &reply.workbenchSnapshot
	if s.ActiveSessions < 0 || s.Host == "" || s.DeviceID == "" || s.Peers == nil {
		return nil, "service-unavailable"
	}
	return s, reply.Code
}

func workerActivity(ctx context.Context, dial workbenchDialer) sessionActivity {
	s, code := workerSnapshot(ctx, dial, workbenchRequest{Op: "snapshot"})
	if code != "ok" || s == nil {
		return sessionUnknown
	}
	if s.Busy || s.SessionBusy || s.ActiveSessions > 0 {
		return sessionActive
	}
	return sessionIdle
}

// The desktop request loop serializes commands. Each request obtains a new
// observation, never carrying peer readiness over an IPC failure.
type workbenchBackend struct {
	ctx     context.Context
	dial    workbenchDialer
	store   *localPeerStore
	changes <-chan struct{}
	latest  *workbenchSnapshot
}

// A maintenance observation always uses a fresh authenticated connection.
// It never falls back to the cached UI snapshot or an older worker.
func (w *workbenchBackend) maintenanceRequest(op string) (MaintenanceStatus, SessionActivitySnapshot, error) {
	if w.ctx == nil || w.dial == nil || !maintenanceOperation(op) {
		return maintenanceUnavailable(errMaintenanceOwner), SessionActivitySnapshot{}, errMaintenanceOwner
	}
	reply, c, err := requestWorkbench(w.ctx, w.dial, workbenchRequest{Op: op})
	if err != nil {
		return maintenanceUnavailable(errMaintenanceOwner), SessionActivitySnapshot{}, errMaintenanceOwner
	}
	defer c.Close()
	if reply.Maintenance == nil {
		return maintenanceUnavailable(errMaintenanceOwner), SessionActivitySnapshot{}, errMaintenanceOwner
	}
	s := *reply.Maintenance
	if reply.Code != "ok" || !validMaintenanceStatus(s) || reply.ActiveSessions < 0 ||
		(op == "begin-maintenance" && !s.Active) || (op == "abort-maintenance" && s.State != "idle") ||
		(!reply.SessionBusy && (reply.ActiveSessions > 0 || reply.Busy || reply.OutboundState != "")) {
		return maintenanceUnavailable(errMaintenanceOwner), SessionActivitySnapshot{}, errMaintenanceOwner
	}
	return s, SessionActivitySnapshot{
		Busy: reply.Busy, ActiveSessions: reply.ActiveSessions, SessionBusy: reply.SessionBusy,
		InboundState: reply.InboundState, OutboundState: reply.OutboundState,
		SuperScreenActive: reply.SuperScreenActive, CanDisconnectInbound: reply.Busy,
	}, nil
}

func validMaintenanceStatus(s MaintenanceStatus) bool {
	switch s.State {
	case "idle":
		return !s.Active && s.Error == ""
	case "draining":
		return s.Active && s.Error == ""
	case "drained":
		return s.Active && s.DisplayRestored && s.LeaseReleased && s.Error == ""
	case "failed":
		return s.Active && s.Error != ""
	}
	return false
}

func (w *workbenchBackend) beginMaintenance() (MaintenanceStatus, error) {
	s, _, err := w.maintenanceRequest("begin-maintenance")
	return s, err
}

func (w *workbenchBackend) maintenanceStatus() (MaintenanceStatus, SessionActivitySnapshot, error) {
	return w.maintenanceRequest("maintenance-status")
}

func (w *workbenchBackend) abortMaintenance() MaintenanceStatus {
	s, _, _ := w.maintenanceRequest("abort-maintenance")
	return s
}

func (w *workbenchBackend) observation() *workbenchSnapshot { return w.latest }
func (w *workbenchBackend) command(ctx context.Context, q workbenchRequest) string {
	s, code := workerSnapshot(ctx, w.dial, q)
	w.latest = s
	return code
}
func (w *workbenchBackend) openSignal(ctx context.Context, peer string, cancel context.CancelFunc) (signalTransport, func(), error) {
	// The controller sends a signed BYE while unwinding cancellation. Close
	// on its return, with a hard limit if media shutdown stalls.
	wire, closeWire := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(500*time.Millisecond, closeWire) })
	route, release, err := openWorkbenchSignal(wire, w.dial, peer, cancel)
	if err != nil {
		stop()
		closeWire()
		return nil, nil, err
	}
	return route, func() { stop(); closeWire(); release() }, nil
}
func (w *workbenchBackend) peerStore() *localPeerStore      { return w.store }
func (w *workbenchBackend) networkChanges() <-chan struct{} { return w.changes }
func (w *workbenchBackend) viewerContext() context.Context  { return w.ctx }
