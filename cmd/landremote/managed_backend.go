package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"sync/atomic"
	"time"

	"landremote/internal/manageipc"
	"landremote/internal/rendezvous"
)

var startupArgs = append([]string(nil), os.Args[1:]...)

type managedDispatch func(context.Context, ManagedMode, []string, io.Writer) error

// Windows installs the authenticated probe. Other platforms have no SCM.
var probeInvocation = func([]string) (ModeProbe, managedDispatch) {
	return ModeProbe{Anchor: absent, Service: absent, Role: clientRole}, nil
}

func standaloneDomain() bool {
	if managedServiceEntry != nil {
		return false
	}
	p, _ := probeInvocation(nil)
	return DetectManagedMode(p) == Standalone
}

// Only this adapter can reach the old private workbench. Never construct it
// in response to a failed management connection.
func standaloneWorkbench(dir string, dial workbenchDialer) *workbenchBackend {
	w := &workbenchBackend{dial: dial}
	if standaloneDomain() {
		w.store = openPeerStore(dir)
	}
	return w
}

func (w *workbenchBackend) standaloneIdentity(dir string) *rendezvous.Identity {
	if w == nil || w.store == nil || !standaloneDomain() {
		return nil
	}
	id, _ := rendezvous.LoadExistingIdentity(dir)
	return id
}

type managedExchange func(context.Context, manageipc.Channel, manageipc.Request) (manageipc.Reply, error)

type emergencyBinding struct {
	service, worker, session string
}

// A workbench owns no machine directory, peer store or private key. It may
// hold only the projections returned by an authenticated service instance.
type managedBackend struct {
	ctx            context.Context
	installationID string
	mode           ManagedMode
	recovery       atomic.Bool
	serviceFault   atomic.Uint32
	snapshot       atomic.Pointer[workbenchSnapshot]
	emergency      atomic.Pointer[emergencyBinding]
	viewer         managedViewerSlot
	dialViewer     func(context.Context, manageipc.Reply) (managedViewConnection, error)
	exchange       managedExchange
	openUpdate     func(context.Context, serviceUpdateRoute, serviceInstallIntent) (updateTransaction, error)
	elevate        func(string) error
	approvalID     string
	approvalStatus string
	approvalExpiry time.Time
	pairID         string
}

func (m *managedBackend) requireRecovery() { m.recovery.Store(true) }

func (m *managedBackend) serviceMode() ManagedMode {
	if fault := ManagedMode(m.serviceFault.Load()); fault != Unknown {
		return fault
	}
	return m.mode
}

func (m *managedBackend) invoke(ctx context.Context, channel manageipc.Channel, op string, body any) (manageipc.Reply, error) {
	var none manageipc.Reply
	if m == nil || m.mode != ManagedClient || !manageipc.ValidID(m.installationID) || m.exchange == nil || (channel != manageipc.Control && channel != manageipc.Emergency) {
		return none, errManagedUnavailable
	}
	if m.serviceMode() != ManagedClient && channel != manageipc.Emergency && op != "viewer.close" && op != "pair.cancel" {
		return none, errManagedUnavailable
	}
	rule, ok := manageipc.Lookup(channel, manageipc.ToServer, op)
	if !ok || rule.Approval || rule.Mutation == manageipc.Maintenance {
		return none, manageipc.ErrAccessDenied
	}
	data, err := json.Marshal(body)
	if err != nil {
		return none, manageipc.ErrInvalidFrame
	}
	q := manageipc.Request{Operation: op, Body: data}
	if rule.Idempotent {
		q.OperationID = manageipc.NewID()
	}
	if rule.Scope == manageipc.ExactSession {
		target, ok := body.(manageipc.Reference)
		if !ok || !manageipc.ValidID(target.ID) {
			return none, manageipc.ErrAccessDenied
		}
		q.TargetSession = target.ID
	}
	reply, err := m.exchange(ctx, channel, q)
	if err != nil {
		return none, errManagedUnavailable
	}
	switch reply.Code {
	case "ok":
		return reply, nil
	case "access-denied":
		return none, manageipc.ErrAccessDenied
	case "recovery-required":
		m.serviceFault.Store(uint32(RecoveryRequired))
		m.requireRecovery()
	case "upgrade-required":
		m.serviceFault.Store(uint32(UpgradeRequired))
	}
	return none, errManagedUnavailable
}

func (m *managedBackend) publicPeers(ctx context.Context) ([]rendezvous.PeerRecord, error) {
	return m.peerList(ctx, "peers.list", nil)
}

func (s *workbenchSnapshot) removalPeer(id string, requireController bool) (rendezvous.PeerRecord, bool) {
	for _, peer := range s.Controllers {
		if peer.DeviceID == id && peer.CanBeControlledBy() {
			return peer, true
		}
	}
	if !requireController {
		for _, peer := range s.managedHosts {
			if peer.DeviceID == id {
				return peer, true
			}
		}
	}
	return rendezvous.PeerRecord{}, false
}

// Every page must describe the same authenticated service and deny floor as
// the observation that requested it. A torn result conveys no authority.
func (m *managedBackend) peerList(ctx context.Context, op string, observation *manageipc.Reply) ([]rendezvous.PeerRecord, error) {
	var peers []rendezvous.PeerRecord
	seen := make(map[string]bool)
	var cursor, epoch string
	var generation, revision uint64
	for page := 0; page < 1024; page++ {
		r, err := m.invoke(ctx, manageipc.Control, op, manageipc.Page{Cursor: cursor})
		if err != nil {
			return nil, err
		}
		if page == 0 {
			epoch, generation, revision = r.ServiceEpoch, r.Generation, r.Revision
			if observation != nil && (epoch != observation.ServiceEpoch || generation != observation.Generation || revision != observation.Revision) {
				return nil, manageipc.ErrConflict
			}
		}
		if epoch != r.ServiceEpoch || generation != r.Generation || revision != r.Revision {
			return nil, manageipc.ErrConflict
		}
		for _, row := range r.Body.Page {
			var p rendezvous.PeerRecord
			if json.Unmarshal([]byte(row.Status), &p, json.RejectUnknownMembers(true)) != nil || row.ID != p.DeviceID || seen[row.ID] ||
				p.IsRevoked() || p.PairedAt <= 0 || p.LastLANIP != "" ||
				op == "peers.list" && !p.CanControlHost() || op == "controllers.list" && !p.CanBeControlledBy() {
				return nil, manageipc.ErrInvalidFrame
			}
			if _, err := p.PublicKey(); err != nil {
				return nil, manageipc.ErrInvalidFrame
			}
			seen[row.ID] = true
			peers = append(peers, p)
		}
		if r.Body.Next == "" {
			return peers, nil
		}
		if !manageipc.ValidID(r.Body.Next) || r.Body.Next == cursor || len(r.Body.Page) == 0 {
			break
		}
		cursor = r.Body.Next
	}
	return nil, manageipc.ErrInvalidFrame
}

// Never attribute a replacement session to the controller from an earlier
// poll. Older services can provide an anonymous session for emergency stop.
func (m *managedBackend) inbound(ctx context.Context, r manageipc.Reply, s *workbenchSnapshot) {
	info, err := m.invoke(ctx, manageipc.Control, "inbound.list", manageipc.Page{})
	if err != nil || info.ServiceEpoch != r.ServiceEpoch || info.Generation != r.Generation || info.Revision != r.Revision || len(info.Body.Page) != 1 {
		return
	}
	row, target := info.Body.Page[0], r.Body.Page[2]
	var active desktopActiveInbound
	if row.ID != target.ID || row.Revision != target.Revision ||
		json.Unmarshal([]byte(row.Status), &active, json.RejectUnknownMembers(true)) != nil ||
		!cacheHex(active.DeviceID, 64) || active.DeviceID == s.DeviceID || active.Source != "pairwise" ||
		active.ControlPolicy != "allowed" && active.ControlPolicy != "read-only" || active.ConnectedAt <= 0 {
		return
	}
	s.ActivePeerID, s.ActivePeerSource = active.DeviceID, active.Source
	s.ActivePeerName = statusDeviceName(PeerStatus{ID: active.DeviceID, Label: active.Name})
	s.ActiveSince, s.ActiveControlPolicy = active.ConnectedAt, active.ControlPolicy
}

func (m *managedBackend) observe(ctx context.Context) (manageipc.Reply, error) {
	r, err := m.invoke(ctx, manageipc.Control, "state.snapshot", manageipc.Page{})
	if err != nil || len(r.Body.Page) < 1 || len(r.Body.Page) > 3 || !cacheHex(r.Body.Page[0].ID, 64) {
		m.snapshot.Store(nil)
		return r, errManagedUnavailable
	}
	row := r.Body.Page[0]
	s := &workbenchSnapshot{DeviceID: row.ID, Host: "在线", ControlAllowed: row.Status == "allowed"}
	if len(r.Body.Page) > 1 {
		w := r.Body.Page[1]
		if w.Status != "worker" || !manageipc.ValidID(w.ID) || !manageipc.ValidID(r.ServiceEpoch) || w.Revision != r.Revision {
			m.snapshot.Store(nil)
			return r, manageipc.ErrInvalidFrame
		}
		b := &emergencyBinding{service: r.ServiceEpoch, worker: w.ID}
		if len(r.Body.Page) == 3 {
			target := r.Body.Page[2]
			if target.Status != "active" || !manageipc.ValidID(target.ID) || target.Revision == 0 {
				m.snapshot.Store(nil)
				return r, manageipc.ErrInvalidFrame
			}
			b.session = target.ID
			s.Busy = true
		}
		m.emergency.Store(b)
		if s.Busy {
			m.inbound(ctx, r, s)
		}
	} else {
		m.emergency.Store(nil)
	}
	if r.Phase == "management-ready" {
		peers, e := m.peerList(ctx, "peers.list", &r)
		if e != nil && !errors.Is(e, manageipc.ErrAccessDenied) {
			m.snapshot.Store(nil)
			return r, e
		}
		s.managedOperator = e == nil
		if s.managedOperator {
			s.managedHosts = peers
			s.Controllers, e = m.peerList(ctx, "controllers.list", &r)
			if e != nil && !errors.Is(e, manageipc.ErrAccessDenied) {
				m.snapshot.Store(nil)
				return r, e
			}
		}
		for _, peer := range peers {
			s.Peers = append(s.Peers, PeerStatus{ID: peer.DeviceID, Label: peer.Label})
		}
	}
	m.snapshot.Store(s)
	return r, nil
}

func (m *managedBackend) command(ctx context.Context, req workbenchRequest) string {
	var err error
	switch req.Op {
	case "snapshot", "refresh":
		_, err = m.observe(ctx)
	case "set-control":
		if req.Allowed == nil {
			return "bad-request"
		}
		if *req.Allowed {
			return m.prepareApproval(ctx, "policy.allow", "paired-controller")
		}
		var r manageipc.Reply
		r, err = m.invoke(ctx, manageipc.Emergency, "policy.revoke", manageipc.Empty{})
		if err == nil && !r.Committed {
			return "policy-failed"
		}
	case "disconnect":
		b := m.emergency.Load()
		if b == nil || !manageipc.ValidID(b.session) {
			return "not-controlled"
		}
		var r manageipc.Reply
		r, err = m.invoke(ctx, manageipc.Emergency, "inbound.disconnect", manageipc.Reference{ID: b.session})
		if err == nil && !r.Committed {
			return "disconnect-failed"
		}
	default:
		return "bad-request"
	}
	if err != nil {
		return "service-unavailable"
	}
	return "ok"
}

func (m *managedBackend) managedMaintenance(ctx context.Context) (manageipc.Reply, error) {
	return m.invoke(ctx, manageipc.Control, "maintenance.status", manageipc.Empty{})
}
func (m *managedBackend) maintenanceStatusV2(ctx context.Context) (MaintenanceStatus, SessionActivitySnapshot, error) {
	r, err := m.managedMaintenance(ctx)
	if err != nil || !manageipc.ValidID(r.ServiceEpoch) || len(r.Body.Page) != 1 || r.Body.Page[0].ID != m.installationID || r.Body.Page[0].Revision == 0 {
		return maintenanceUnavailable(errManagedUnavailable), SessionActivitySnapshot{}, errManagedUnavailable
	}
	idle := r.RuntimeReady && r.Phase == "management-ready" && r.Body.Page[0].Status == "idle"
	state := "draining"
	if idle {
		state = "idle"
	}
	return MaintenanceStatus{Active: !idle, State: state, DisplayRestored: idle, LeaseReleased: idle}, SessionActivitySnapshot{WorkerID: r.ServiceEpoch, ActivityRevision: r.Body.Page[0].Revision, AdmissionRevision: r.Revision, SessionBusy: !idle}, nil
}
func (m *managedBackend) maintenanceStatus() (MaintenanceStatus, SessionActivitySnapshot, error) {
	return m.maintenanceStatusV2(m.ctx)
}

// Only the elevated maintainer may transition the protected domain.
func (m *managedBackend) beginMaintenance() (MaintenanceStatus, error) {
	return maintenanceUnavailable(manageipc.ErrAccessDenied), manageipc.ErrAccessDenied
}
func (m *managedBackend) abortMaintenance() MaintenanceStatus {
	return maintenanceUnavailable(manageipc.ErrAccessDenied)
}
func (m *managedBackend) beginMaintenanceV2(context.Context, string, SessionActivitySnapshot) (MaintenanceStatus, error) {
	return m.beginMaintenance()
}
func (m *managedBackend) abortMaintenanceV2(context.Context, string) MaintenanceStatus {
	return m.abortMaintenance()
}

func (m *managedBackend) cli(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errManagedUnavailable
	}
	switch args[0] {
	case "watch", "paired-view":
		return managedPairedView(ctx, m, args[1:], out)
	case "peers":
		if len(args) != 1 {
			return manageipc.ErrAccessDenied
		}
		peers, err := m.publicPeers(ctx)
		if err != nil {
			return err
		}
		for _, p := range peers {
			if _, err := fmt.Fprintln(out, p.DeviceID, p.Role); err != nil {
				return err
			}
		}
		return nil
	case "peer-policy":
		if len(args) != 2 {
			return manageipc.ErrAccessDenied
		}
		var code string
		switch args[1] {
		case "--allow":
			code = m.prepareApproval(ctx, "policy.allow", "paired-controller")
		case "--revoke":
			off := false
			code = m.command(ctx, workbenchRequest{Op: "set-control", Allowed: &off})
		case "--status":
			r, err := m.invoke(ctx, manageipc.Control, "policy.get", manageipc.Empty{})
			if err != nil || len(r.Body.Page) != 1 {
				return errManagedUnavailable
			}
			_, err = fmt.Fprintln(out, r.Body.Page[0].Status)
			return err
		default:
			return manageipc.ErrAccessDenied
		}
		if code != "ok" && code != "approval-pending" {
			return errManagedUnavailable
		}
		if code == "approval-pending" {
			return m.awaitApproval(ctx, out)
		}
		_, err := fmt.Fprintln(out, code)
		return err
	case "pair":
		return m.cliPair(ctx, args[1:], out)
	}
	return errManagedUnavailable
}
