package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"landremote/internal/managedstate"
	"landremote/internal/rendezvous"
)

// A fresh installation has no stored profile. Only the binary's built-in
// profile may supply that default. Never fall back after a decode failure.
func managedProfiles(raw []byte) (rendezvous.ProfileConfig, error) {
	if raw == nil {
		if p, _, ok := builtinDefaultSignalProfile(); ok {
			return rendezvous.ProfileConfig{Version: 1, DefaultProfileID: p.ID, Profiles: []rendezvous.SignalProfile{p}}, nil
		}
		return rendezvous.ProfileConfig{}, managedstate.ErrCredential
	}
	cfg, missing, err := rendezvous.DecodeBundle(raw)
	if err != nil || len(missing) != 0 {
		return rendezvous.ProfileConfig{}, managedstate.ErrCredential
	}
	return reconcileBuiltinProfile(cfg), nil
}

// Called only by the protected owner of a live pairing lease. Never read
// credentials from a path, the environment or a desktop-supplied endpoint.
func managedPairConfig(snapshot managedstate.Snapshot) (rendezvous.ClientConfig, error) {
	profiles, err := managedProfiles(snapshot.Signal)
	if err != nil {
		return rendezvous.ClientConfig{}, err
	}
	for _, p := range profiles.Profiles {
		if p.ID != profiles.DefaultProfileID {
			continue
		}
		token, builtin := builtinTokenFor(p)
		if p.Mode != rendezvous.ModeSignalServer || !strings.HasPrefix(p.URL, "wss://") || p.TokenRequired && !builtin || p.TokenRef != "" {
			break
		}
		id, err := rendezvous.DecodeStoredIdentity(snapshot.Identity)
		if err != nil {
			return rendezvous.ClientConfig{}, managedstate.ErrRecovery
		}
		if id.DeviceID != snapshot.DeviceID {
			clear(id.Private)
			return rendezvous.ClientConfig{}, managedstate.ErrRecovery
		}
		return rendezvous.ClientConfig{Identity: id, Token: token, URL: p.URL, CertPin: p.CertPinSHA256}, nil
	}
	return rendezvous.ClientConfig{}, managedstate.ErrCredential
}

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
	Version                  int
	Op                       string
	Peer                     string  `json:",omitempty"`
	Allowed                  *bool   `json:",omitempty"`
	MaintenanceID            string  `json:",omitempty"`
	ExpectedWorkerID         string  `json:",omitempty"`
	ExpectedActivityRevision *uint64 `json:",omitempty"`
}

type workbenchSnapshot struct {
	Peers                []PeerStatus
	Host                 string
	Busy, ControlAllowed bool
	ActiveSessions       int
	SessionBusy          bool
	DeviceID             string
	ActivePeerID         string `json:"activePeerId,omitempty"`
	// A successful operator-scoped query is the only positive observation.
	// Never transmit this inferred capability on the legacy worker wire.
	managedOperator bool
	// Only used by the native resident UI.
	local      rendezvous.HostStatusPayload
	connected  bool
	diagnostic string
}

type workbenchReply struct {
	Firewall *firewallHealth `json:",omitempty"`
	Version  int
	Code     string
	workbenchSnapshot
	Connected, Online bool
	Maintenance       *MaintenanceStatus `json:",omitempty"`
	InboundState      string             `json:",omitempty"`
	OutboundState     string             `json:",omitempty"`
	SuperScreenActive bool               `json:",omitempty"`
	WorkerID          string             `json:",omitempty"`
	ActivityRevision  uint64             `json:",omitempty"`
	AdmissionRevision uint64             `json:",omitempty"`
	MaintenanceID     string             `json:",omitempty"`
}

// Use a dedicated wire projection: v2 always sends zero values and cannot
// serialize the workbench's peer list, addresses, or local device identity.
type maintenanceReplyV2 struct {
	Version                     int
	Code                        string
	WorkerID                    string
	ActivityRevision            uint64
	AdmissionRevision           uint64
	MaintenanceID               string
	Maintenance                 MaintenanceStatus
	Busy, SessionBusy           bool
	ActiveSessions              int
	InboundState, OutboundState string
	SuperScreenActive           bool
}

var errWorkbench = errors.New("workbench unavailable")

func maintenanceOperation(op string) bool {
	return op == "begin-maintenance" || op == "maintenance-status" || op == "abort-maintenance"
}

func maintenanceOperationV2(op string) bool {
	return op == "begin-maintenance-v2" || op == "maintenance-status-v2" || op == "abort-maintenance-v2"
}

func validMaintenanceID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, ch := range id {
		if !(ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f') {
			return false
		}
	}
	return true
}

func (q workbenchRequest) validMaintenanceFields() bool {
	switch q.Op {
	case "begin-maintenance-v2":
		return validMaintenanceID(q.MaintenanceID) && validMaintenanceID(q.ExpectedWorkerID) && q.ExpectedActivityRevision != nil
	case "abort-maintenance-v2":
		return validMaintenanceID(q.MaintenanceID) && q.ExpectedWorkerID == "" && q.ExpectedActivityRevision == nil
	default:
		return q.MaintenanceID == "" && q.ExpectedWorkerID == "" && q.ExpectedActivityRevision == nil
	}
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
	if err := decodeSettings(data, v, required...); err != nil {
		return err
	}
	if q, ok := v.(*workbenchRequest); ok && workerOperation(q.Op) {
		_, err := qtFields(data, "Version", "Op")
		return err
	}
	return nil
}

func workerOperation(op string) bool {
	return op == "reload-worker" || op == "reset-identity" || op == "repair-firewall"
}

func serveWorkbenchConn(ctx context.Context, c workbenchConn, r *residentRun, verifyClient func() bool) {
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	var q workbenchRequest
	if c.SetDeadline(time.Now().Add(workbenchTimeout)) != nil || readWorkbench(c, &q, 1024) != nil || q.Version != 1 || r.stopped() || !q.validMaintenanceFields() || (q.Op == "set-control") != (q.Allowed != nil) || (q.Op == "open-viewer") != (q.Peer != "") {
		return
	}
	reply := workbenchReply{Version: 1, Code: "ok"}
	if workerOperation(q.Op) {
		if ctx.Err() != nil || !verifyClient() {
			return
		}
		if q.Op == "repair-firewall" {
			if r.repairFirewall == nil {
				return
			}
			result := r.repairFirewall(ctx)
			reply.Code, reply.Firewall = result.Code, result.Firewall
			_ = writeWorkbench(c, reply)
		} else {
			serveWorkerReload(c, r, q.Op == "reset-identity")
		}
		return
	}
	switch q.Op {
	case "begin-maintenance-v2", "maintenance-status-v2", "abort-maintenance-v2":
		if ctx.Err() != nil || !verifyClient() {
			return
		}
		serveMaintenanceV2(ctx, c, r, q)
		return
	case "begin-maintenance", "maintenance-status", "abort-maintenance":
		// A console switch during the handshake must not transfer authority.
		if ctx.Err() != nil || !verifyClient() {
			return
		}
		var s MaintenanceStatus
		var err error
		switch q.Op {
		case "begin-maintenance":
			s, err = r.beginRound(ctx, "", nil, true)
		case "abort-maintenance":
			s = r.abortRound(ctx, "", true)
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
		s.ID = ""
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

func serveWorkerReload(c workbenchConn, r *residentRun, reset bool) {
	reply := workbenchReply{Version: 1, Code: "busy"}
	s, a, err := r.maintenanceStatus()
	if err != nil || s.Active || a.SessionBusy || r.reloadCh == nil {
		_ = writeWorkbench(c, reply)
		return
	}
	// Close the admission race between the idle snapshot and replacement.
	admit, err := acquireSessionAdmission(r.dir)
	if err != nil {
		_ = writeWorkbench(c, reply)
		return
	}
	defer admit()
	release, err := acquireExclusiveSessionGuard(r.dir)
	if err != nil {
		_ = writeWorkbench(c, reply)
		return
	}
	defer release()
	s, a, err = r.maintenanceStatus()
	if err != nil || s.Active || a.SessionBusy {
		_ = writeWorkbench(c, reply)
		return
	}
	reply.Code = "ok"
	if reset {
		if _, err := rendezvous.ReplaceIdentity(r.dir); err != nil {
			reply.Code = "identity-error"
			_ = writeWorkbench(c, reply)
			return
		}
		if cleanupReplacedIdentity(r.dir) != nil {
			reply.Code = "store-error"
		}
	}
	_ = writeWorkbench(c, reply)
	r.requestReload()
}

func serveMaintenanceV2(ctx context.Context, c workbenchConn, r *residentRun, q workbenchRequest) {
	code := "ok"
	switch q.Op {
	case "begin-maintenance-v2":
		_, err := r.beginMaintenanceV2(ctx, q.MaintenanceID, SessionActivitySnapshot{
			WorkerID: q.ExpectedWorkerID, ActivityRevision: *q.ExpectedActivityRevision,
		})
		switch {
		case errors.Is(err, errActivityChanged):
			code = "activity-changed"
		case errors.Is(err, errMaintenanceBusy):
			code = "maintenance-busy"
		case err != nil:
			return
		}
	case "abort-maintenance-v2":
		if r.abortMaintenanceV2(ctx, q.MaintenanceID).State != "idle" {
			code = "maintenance-busy"
		}
	}
	s, a, err := r.roundStatus(ctx, q.Op != "abort-maintenance-v2" || code != "ok")
	if err != nil || r.stopped() {
		return
	}
	_ = writeWorkbench(c, maintenanceReplyV2{
		Version: 1, Code: code, WorkerID: a.WorkerID, ActivityRevision: a.ActivityRevision, AdmissionRevision: a.AdmissionRevision,
		MaintenanceID: s.ID, Maintenance: s, Busy: a.Busy, SessionBusy: a.SessionBusy,
		ActiveSessions: a.ActiveSessions, InboundState: a.InboundState, OutboundState: a.OutboundState,
		SuperScreenActive: a.SuperScreenActive,
	})
}

// On success the caller owns the pipe. The handshake is bounded even when
// a client connects to a stalled or restarting worker.
func requestWorkbench(parent context.Context, dial workbenchDialer, q workbenchRequest) (workbenchReply, workbenchConn, error) {
	timeout := workbenchTimeout
	if q.Op == "repair-firewall" || q.Op == "reset-identity" {
		// COM rule enumeration and large peer stores may outlive a status poll.
		timeout = 15 * time.Second
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	var reply workbenchReply
	c, err := dial(ctx)
	if err != nil {
		return reply, nil, err
	}
	deadline, _ := ctx.Deadline()
	q.Version = 1
	var fields []string
	if maintenanceOperationV2(q.Op) {
		fields = []string{"Maintenance", "Busy", "ActiveSessions", "SessionBusy", "MaintenanceID", "WorkerID", "ActivityRevision", "AdmissionRevision", "InboundState", "OutboundState", "SuperScreenActive"}
	} else if maintenanceOperation(q.Op) {
		fields = []string{"Maintenance", "Busy", "ActiveSessions", "SessionBusy"}
	} else if q.Op != "open-viewer" && !workerOperation(q.Op) {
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

func (w *workbenchBackend) maintenanceRequestV2(ctx context.Context, q workbenchRequest) (MaintenanceStatus, SessionActivitySnapshot, error) {
	fail := func(err error) (MaintenanceStatus, SessionActivitySnapshot, error) {
		return maintenanceUnavailable(err), SessionActivitySnapshot{}, err
	}
	if ctx.Err() != nil || w.dial == nil || !maintenanceOperationV2(q.Op) || !q.validMaintenanceFields() {
		return fail(errMaintenanceOwner)
	}
	reply, c, err := requestWorkbench(ctx, w.dial, q)
	if err != nil {
		return fail(errMaintenanceOwner)
	}
	defer c.Close()
	if reply.Maintenance == nil || !validMaintenanceID(reply.WorkerID) {
		return fail(errMaintenanceOwner)
	}
	s := *reply.Maintenance
	if !validMaintenanceStatus(s) || s.ID != reply.MaintenanceID ||
		s.Active && !validMaintenanceID(s.ID) || !s.Active && s.ID != "" ||
		reply.ActiveSessions < 0 || reply.Busy != (reply.InboundState != "") ||
		reply.SessionBusy != (reply.Busy || reply.ActiveSessions > 0 || reply.OutboundState != "") {
		return fail(errMaintenanceOwner)
	}
	switch reply.Code {
	case "activity-changed":
		return fail(errActivityChanged)
	case "maintenance-busy":
		return fail(errMaintenanceBusy)
	case "ok":
		if q.Op == "begin-maintenance-v2" && (!s.Active || s.ID != q.MaintenanceID || reply.WorkerID != q.ExpectedWorkerID) ||
			q.Op == "abort-maintenance-v2" && s.State != "idle" {
			return fail(errMaintenanceOwner)
		}
	default:
		return fail(errMaintenanceOwner)
	}
	return s, SessionActivitySnapshot{
		WorkerID: reply.WorkerID, ActivityRevision: reply.ActivityRevision, AdmissionRevision: reply.AdmissionRevision,
		Busy: reply.Busy, ActiveSessions: reply.ActiveSessions, SessionBusy: reply.SessionBusy,
		InboundState: reply.InboundState, OutboundState: reply.OutboundState,
		SuperScreenActive: reply.SuperScreenActive, CanDisconnectInbound: reply.Busy,
	}, nil
}

func (w *workbenchBackend) maintenanceStatusV2(ctx context.Context) (MaintenanceStatus, SessionActivitySnapshot, error) {
	return w.maintenanceRequestV2(ctx, workbenchRequest{Op: "maintenance-status-v2"})
}

func (w *workbenchBackend) beginMaintenanceV2(ctx context.Context, id string, expected SessionActivitySnapshot) (MaintenanceStatus, error) {
	s, _, err := w.maintenanceRequestV2(ctx, workbenchRequest{
		Op: "begin-maintenance-v2", MaintenanceID: id, ExpectedWorkerID: expected.WorkerID, ExpectedActivityRevision: &expected.ActivityRevision,
	})
	return s, err
}

func (w *workbenchBackend) abortMaintenanceV2(ctx context.Context, id string) MaintenanceStatus {
	s, _, _ := w.maintenanceRequestV2(ctx, workbenchRequest{Op: "abort-maintenance-v2", MaintenanceID: id})
	return s
}

func (w *workbenchBackend) operate(ctx context.Context, op string) workbenchReply {
	if w != nil && w.dial != nil && workerOperation(op) {
		reply, c, err := requestWorkbench(ctx, w.dial, workbenchRequest{Op: op})
		if err == nil {
			c.Close()
			return reply
		}
	}
	return workbenchReply{Code: "service-unavailable"}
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
