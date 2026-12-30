package main

import (
	"context"
	"errors"
	"os"
	"sort"
	"time"

	"landremote/internal/devicegroup"
	"landremote/internal/rendezvous"
)

type desktopController struct {
	DeviceID      string `json:"deviceId"`
	Name          string `json:"name"`
	Source        string `json:"source"`
	Role          string `json:"role"`
	CanHost       bool   `json:"canHost"`
	CanController bool   `json:"canController"`
	Active        bool   `json:"active"`
	Denied        bool   `json:"denied"`
	PairedAt      int64  `json:"pairedAt"`
}

type desktopActiveInbound struct {
	DeviceID      string `json:"deviceId"`
	Name          string `json:"name"`
	Source        string `json:"source"`
	ControlPolicy string `json:"controlPolicy"`
	ConnectedAt   int64  `json:"connectedAt"`
}

func (b *desktopBridge) projectControllers(reply *desktopReply) {
	reply.Controllers = []desktopController{}
	var pins []rendezvous.PeerRecord
	var snapshot *workbenchSnapshot
	var group *devicegroup.Store
	var policyErr error
	if b.managed != nil {
		snapshot = b.managed.observation()
		if snapshot == nil {
			return
		}
		pins = snapshot.Controllers
	} else {
		if b.model == nil || b.dir == "" || !standaloneDomain() {
			return
		}
		b.model.mu.Lock()
		r := b.model.r
		b.model.mu.Unlock()
		if b.worker != nil {
			snapshot = b.worker.latest
		} else if r != nil && r.host != nil {
			reply.ActiveInbound = r.host.ActiveInbound()
		}
		s := openPeerStore(b.dir)
		pins, _ = s.List()
		group, policyErr = s.groupStore()
	}
	if snapshot != nil && snapshot.Busy && snapshot.ActivePeerID != "" {
		reply.ActiveInbound = &desktopActiveInbound{DeviceID: snapshot.ActivePeerID, Name: snapshot.ActivePeerName,
			Source: snapshot.ActivePeerSource, ControlPolicy: snapshot.ActiveControlPolicy, ConnectedAt: snapshot.ActiveSince}
	}
	var denied devicegroup.LocalDenylist
	if group != nil {
		denied, policyErr = group.Denylist()
	}
	add := func(id, label, source, role string, pairedAt int64, blocked bool) {
		name := statusDeviceName(PeerStatus{ID: id, Label: label})
		a := reply.ActiveInbound
		active := a != nil && a.DeviceID == id && (a.Source == "" || a.Source == source)
		if active {
			if a.Name == "" {
				a.Name = name
			}
			if a.Source == "" {
				a.Source = source
			}
			if a.ControlPolicy == "" {
				a.ControlPolicy = reply.ControlPolicy
			}
		}
		reply.Controllers = append(reply.Controllers, desktopController{DeviceID: id, Name: name, Source: source, Role: role,
			CanHost: rendezvous.CanControlHost(role), CanController: true, Active: active, Denied: policyErr != nil || blocked || denied.Denied(id), PairedAt: pairedAt})
	}
	blockedPins := make(map[string]bool)
	for _, p := range pins {
		if !p.CanBeControlledBy() {
			continue
		}
		blockedPins[p.DeviceID] = p.IsRevoked()
		if p.Revoked == nil {
			continue
		}
		if _, err := p.PublicKey(); err != nil {
			continue
		}
		add(p.DeviceID, p.Label, "pairwise", p.Role, p.PairedAt, p.IsRevoked())
	}
	if group != nil {
		snap, err := group.Load()
		local, ok := snap.Group.Member(snap.LocalID)
		if err == nil && ok && local.Capabilities.CanHost {
			now := time.Now().Unix()
			for _, m := range snap.Group.Roster.Members {
				if m.DeviceID == snap.LocalID || !m.Capabilities.CanController || m.AddedAt > now ||
					m.ExpiresAt != 0 && m.ExpiresAt <= now || local.AddedAt > now || local.ExpiresAt != 0 && local.ExpiresAt <= now {
					continue
				}
				role := rendezvous.RoleController
				if m.Capabilities.CanHost {
					role = rendezvous.RoleBoth
				}
				add(m.DeviceID, m.Name, "group", role, m.AddedAt, snap.Conflict || blockedPins[m.DeviceID])
			}
		}
	}
	sort.SliceStable(reply.Controllers, func(i, j int) bool {
		a, b := reply.Controllers[i], reply.Controllers[j]
		if a.Active != b.Active {
			return a.Active
		}
		return a.DeviceID < b.DeviceID
	})
}

// A local veto is independent of roster signatures and can always be
// applied offline. A pairwise-only controller retains a revocable pin.
func (b *desktopBridge) setControllerBlocked(ctx context.Context, id string, block bool) desktopReply {
	s := openPeerStore(b.dir)
	g, err := s.groupStore()
	applied := false
	if err == nil && g != nil {
		var release func()
		release, err = lockGroup(b.dir)
		if err == nil {
			snap, loadErr := g.Load()
			deny, denyErr := g.Denylist()
			_, member := snap.Group.Member(id)
			switch {
			case denyErr != nil:
				err = denyErr
			case (member && id != snap.LocalID) || deny.Denied(id):
				err = g.SetDenied(id, block)
				applied = true
			case loadErr != nil && !errors.Is(loadErr, os.ErrNotExist):
				err = loadErr
			}
			release()
		}
	}
	// A pin may have been blocked before this device joined the roster.
	// Explicitly restoring the controller must clear that veto as well.
	if err == nil && (!applied || !block) {
		rec, e := s.Get(id)
		switch {
		case e != nil && !errors.Is(e, rendezvous.ErrPeerUnknown):
			err = e
		case e != nil || !rec.CanBeControlledBy() || rec.Revoked == nil:
			if !applied {
				return b.modelReply(false, nil, "unknown-peer", "未找到控制端。")
			}
		case rec.IsRevoked() != block:
			_, err = s.SetRevoked(id, block, rec.RevokedEpoch)
		}
	}
	if block {
		b.disconnectMatchingInbound(ctx, id, rendezvous.RoleController)
	}
	if err != nil {
		return b.modelReply(false, nil, "store-error", "未能保存本机访问策略。")
	}
	b.refreshAfterPeerChange(ctx)
	return b.modelReply(false, nil, "ok", "已更新本机访问权限。")
}
