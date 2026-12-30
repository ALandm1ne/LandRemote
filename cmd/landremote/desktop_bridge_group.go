package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"landremote/internal/devicegroup"
	"landremote/internal/rendezvous"
)

const groupVaultFile = "group-vault.json"

type desktopGroupRequest struct {
	Version        int    `json:"v"`
	Op             string `json:"op"`
	GroupID        string `json:"groupId"`
	DeviceID       string `json:"deviceId"`
	TargetDeviceID string `json:"targetDeviceId"`
	Name           string `json:"name"`
	PublicKey      string `json:"publicKey"`
	CanHost        bool   `json:"canHost"`
	CanController  bool   `json:"canController"`
	Passphrase     string `json:"passphrase"`
	OldPassphrase  string `json:"oldPassphrase"`
	NewPassphrase  string `json:"newPassphrase"`
	SecretKey      string `json:"secretKey"`
}

type desktopGroupMember struct {
	DeviceID      string                `json:"deviceId"`
	Name          string                `json:"name"`
	CanHost       bool                  `json:"canHost"`
	CanController bool                  `json:"canController"`
	IsAdmin       bool                  `json:"isAdmin"`
	IsLocal       bool                  `json:"isLocal"`
	SyncStatus    devicegroup.SyncState `json:"syncStatus"`
}

type desktopGroupView struct {
	Initialized    bool                 `json:"initialized"`
	ManagedBlocked bool                 `json:"managedBlocked"`
	GroupID        string               `json:"groupId"`
	GroupName      string               `json:"groupName"`
	LocalDeviceID  string               `json:"localDeviceId,omitempty"`
	LocalPublicKey string               `json:"localPublicKey,omitempty"`
	RosterRevision uint64               `json:"rosterRevision"`
	AdminRevision  uint64               `json:"adminRevision"`
	IsAdmin        bool                 `json:"isAdmin"`
	HasVault       bool                 `json:"hasVault"`
	HasConflict    bool                 `json:"hasConflict"`
	SyncedCount    int                  `json:"syncedCount"`
	PendingCount   int                  `json:"pendingCount"`
	Members        []desktopGroupMember `json:"members"`
}

func parseDesktopGroup(line []byte, op string) (desktopRequest, bool) {
	var msg desktopGroupRequest
	var q desktopRequest
	var required, optional []string
	switch op {
	case "group-create":
		required = []string{"name", "passphrase"}
	case "group-join":
		required = []string{"groupId"}
	case "group-add-member":
		required = []string{"name", "canHost", "canController"}
		optional = []string{"deviceId", "publicKey"}
	case "group-change-member":
		required = []string{"deviceId", "name", "canHost", "canController"}
	case "group-remove-member":
		required = []string{"deviceId"}
	case "group-change-passphrase":
		required = []string{"oldPassphrase", "secretKey", "newPassphrase"}
	case "group-revoke-admin":
		required = []string{"targetDeviceId", "passphrase", "secretKey"}
	case "group-export-vault", "group-sync-now":
	default:
		return q, false
	}
	allowed := append([]string{"v", "op"}, required...)
	fields, err := qtFields(line, append(allowed, optional...)...)
	if err != nil || decodeQtJSON(line, &msg) != nil || msg.Version != 1 || msg.Op != op {
		return q, false
	}
	for _, key := range required {
		if fields[key] == nil {
			return q, false
		}
	}
	for _, id := range []string{msg.GroupID, msg.DeviceID, msg.TargetDeviceID} {
		if id != "" && !cacheHex(id, 64) {
			return q, false
		}
	}
	msg.Name = strings.TrimSpace(msg.Name)
	if fields["name"] != nil && (msg.Name == "" || len(msg.Name) > 256 || strings.IndexFunc(msg.Name, unicode.IsControl) >= 0) ||
		op == "group-add-member" && msg.DeviceID == "" && msg.PublicKey == "" ||
		op == "group-join" && msg.GroupID == "" ||
		(op == "group-change-member" || op == "group-remove-member") && msg.DeviceID == "" ||
		op == "group-revoke-admin" && msg.TargetDeviceID == "" {
		return q, false
	}
	return desktopRequest{Version: 1, Op: op, DeviceID: msg.DeviceID, Group: &msg}, true
}

func (b *desktopBridge) groupContext() (*rendezvous.Identity, *groupSync) {
	if b.model == nil || b.managed != nil {
		return nil, nil
	}
	b.model.mu.Lock()
	defer b.model.mu.Unlock()
	var g *groupSync
	if r := b.model.r; r != nil && r.router != nil {
		g = r.router.group
	}
	return b.model.id, g
}

func (b *desktopBridge) projectGroup(reply *desktopReply) {
	v := &desktopGroupView{Members: []desktopGroupMember{}, ManagedBlocked: b.managed != nil}
	reply.Group = v
	id, _ := b.groupContext()
	if id == nil || b.dir == "" || !standaloneDomain() {
		return
	}
	store, err := devicegroup.NewStore(b.dir, id)
	if err != nil {
		return
	}
	v.LocalDeviceID, v.LocalPublicKey = id.DeviceID, base64.StdEncoding.EncodeToString(id.Public)
	snap, err := store.Load()
	if err != nil {
		return
	}
	s := snap.Group
	v.Initialized, v.GroupID, v.HasConflict = true, s.GroupID, snap.Conflict
	v.RosterRevision, v.AdminRevision = s.RosterRevision, s.AdminRevision
	_, v.IsAdmin = s.Admin(id.DeviceID)
	// The signed roster uses the creator's label. Preserve the original
	// local group name if the creator later renames their membership.
	v.GroupName = rendezvous.ShortID(s.GroupID)
	for _, admin := range s.Admins {
		if founder, ok := s.Member(admin.DeviceID); ok && admin.AdminRevision == 1 {
			v.GroupName = founder.Name
		}
	}
	if local, err := loadGroupVault(b.dir, s.GroupID); err == nil {
		v.GroupName, v.HasVault = local.Name, true
	}
	for _, m := range s.Roster.Members {
		_, admin := s.Admin(m.DeviceID)
		local := m.DeviceID == id.DeviceID
		status := devicegroup.Synced
		if !local {
			p := snap.Peers[m.DeviceID]
			status = p.State
			if !snap.Conflict && status != devicegroup.Conflict && p.AppliedRevision == s.RosterRevision {
				v.SyncedCount++
			} else {
				v.PendingCount++
			}
		}
		if snap.Conflict {
			status = devicegroup.Conflict
		}
		v.Members = append(v.Members, desktopGroupMember{
			DeviceID: m.DeviceID, Name: m.Name, CanHost: m.Capabilities.CanHost, CanController: m.Capabilities.CanController,
			IsAdmin: admin, IsLocal: local, SyncStatus: status,
		})
	}
}

type groupBackup struct {
	Name  string                `json:"name"`
	Vault devicegroup.VaultBlob `json:"vault"`
}

func loadGroupVault(dir, groupID string) (groupBackup, error) {
	var backup groupBackup
	path := filepath.Join(dir, groupVaultFile)
	if fi, err := os.Lstat(path); err != nil || !fi.Mode().IsRegular() || fi.Size() > 4096 {
		return backup, devicegroup.ErrInvalidVault
	}
	data, err := os.ReadFile(path)
	if err != nil || jsonv2.Unmarshal(data, &backup, jsonv2.RejectUnknownMembers(true)) != nil || backup.Vault.GroupID != groupID {
		return backup, devicegroup.ErrInvalidVault
	}
	return backup, nil
}

func (p *desktopGroupRequest) memberKey(dir string) (ed25519.PublicKey, error) {
	if p.PublicKey == "" {
		_, pub, err := openPeerStore(dir).CheckAllowed(p.DeviceID)
		if err != nil {
			return nil, devicegroup.ErrInvalidMember
		}
		return pub, nil
	}
	pub, err := base64.StdEncoding.DecodeString(p.PublicKey)
	if len(p.PublicKey) == ed25519.PublicKeySize*2 {
		pub, err = hex.DecodeString(p.PublicKey)
	}
	if err != nil || len(pub) != ed25519.PublicKeySize || p.DeviceID != "" && p.DeviceID != rendezvous.DeviceIDFromPublic(pub) {
		return nil, devicegroup.ErrInvalidMember
	}
	return pub, nil
}

func (p *desktopGroupRequest) edit(dir string, store *devicegroup.Store, s *devicegroup.GroupState) error {
	admin, err := store.LoadAdminKey()
	if err != nil {
		return devicegroup.ErrUnauthorized
	}
	defer admin.Destroy()
	caps := devicegroup.Capabilities{CanHost: p.CanHost, CanController: p.CanController}
	switch p.Op {
	case "group-add-member":
		pub, err := p.memberKey(dir)
		if err != nil {
			return err
		}
		return s.AddMember(admin, pub, p.Name, caps, 0, time.Now())
	case "group-change-member":
		before, ok := s.Member(p.DeviceID)
		if !ok {
			return devicegroup.ErrInvalidMember
		}
		return s.ChangeMember(admin, p.DeviceID, p.Name, caps, before.ExpiresAt)
	case "group-remove-member":
		return s.RemoveMember(admin, p.DeviceID)
	}
	return devicegroup.ErrInvalidMember
}

type groupResult struct {
	secret, vault string
	sync          bool
}

func (p *desktopGroupRequest) create(dir string, id *rendezvous.Identity, store *devicegroup.Store) (groupResult, error) {
	phrase := []byte(p.Passphrase)
	defer clear(phrase)
	c, err := devicegroup.CreateGroup(id, p.Name, devicegroup.Capabilities{CanHost: true, CanController: true}, phrase, time.Now())
	if err != nil {
		return groupResult{}, err
	}
	defer c.AdminKey.Destroy()
	defer clear(c.SecretKey[:])
	if err := store.Initialize(c.State.GroupID, c.State); err != nil {
		return groupResult{}, err
	}
	err = store.SaveAdminKey(c.AdminKey)
	if err == nil {
		err = writePreferenceJSON(filepath.Join(dir, groupVaultFile), ".vault-*", groupBackup{Name: p.Name, Vault: c.Vault})
		if err != nil {
			_ = os.Remove(filepath.Join(dir, "group-admin-key.json"))
		}
	}
	if err != nil {
		// This call created the initial state while holding the writer lease.
		// Preserve the host-local veto file across rollback.
		_ = os.Remove(filepath.Join(dir, "group-state.json"))
		return groupResult{}, err
	}
	data, err := json.Marshal(c.Vault)
	return groupResult{secret: hex.EncodeToString(c.SecretKey[:]), vault: string(data)}, err
}

func (p *desktopGroupRequest) recover(dir string, s *devicegroup.GroupState) (groupResult, error) {
	backup, err := loadGroupVault(dir, s.GroupID)
	if err != nil {
		return groupResult{}, err
	}
	if p.Op != "group-export-vault" {
		var secret devicegroup.SecretKey
		defer clear(secret[:])
		if len(p.SecretKey) != hex.EncodedLen(len(secret)) {
			return groupResult{}, devicegroup.ErrInvalidVault
		}
		if _, err = hex.Decode(secret[:], []byte(p.SecretKey)); err != nil {
			return groupResult{}, devicegroup.ErrInvalidVault
		}
		if p.Op == "group-revoke-admin" {
			r := devicegroup.Recovery{Vault: backup.Vault, Passphrase: []byte(p.Passphrase), SecretKey: secret}
			defer clear(r.Passphrase)
			defer clear(r.SecretKey[:])
			// RevokeAdmin scopes root unwrapping and zeroization to this call.
			return groupResult{sync: true}, s.RevokeAdmin(r, p.TargetDeviceID)
		}
		old, next := []byte(p.OldPassphrase), []byte(p.NewPassphrase)
		defer clear(old)
		defer clear(next)
		backup.Vault, err = backup.Vault.ChangePassphrase(old, next, secret)
		if err != nil {
			return groupResult{}, err
		}
		if err = writePreferenceJSON(filepath.Join(dir, groupVaultFile), ".vault-*", backup); err != nil {
			return groupResult{}, err
		}
	}
	data, err := json.Marshal(backup.Vault)
	return groupResult{vault: string(data)}, err
}

func (p *desktopGroupRequest) apply(dir string, id *rendezvous.Identity) (groupResult, error) {
	store, err := devicegroup.NewStore(dir, id)
	if err != nil {
		return groupResult{}, err
	}
	unlock, err := lockGroup(dir)
	if err != nil {
		return groupResult{}, err
	}
	defer unlock()
	if err = checkGroupIdentity(dir, id); err != nil {
		return groupResult{}, err
	}
	if p.Op == "group-create" {
		return p.create(dir, id, store)
	}
	snap, err := store.Load()
	if err != nil {
		return groupResult{}, err
	}
	s := snap.Group
	if p.Op == "group-export-vault" || p.Op == "group-change-passphrase" {
		return p.recover(dir, &s)
	}
	if snap.Conflict {
		return groupResult{}, devicegroup.ErrEquivocationConflict
	}
	switch p.Op {
	case "group-sync-now":
	case "group-revoke-admin":
		_, err = p.recover(dir, &s)
	default:
		err = p.edit(dir, store, &s)
	}
	if err != nil {
		return groupResult{}, err
	}
	// Test the entire relayed frame before committing an edit that would
	// strand the group at an unsendable revision.
	payload, err := s.SyncPayload(rendezvous.GroupSyncState)
	if err != nil {
		return groupResult{}, err
	}
	if _, err = groupEnvelope(id, id.DeviceID, payload); err != nil {
		return groupResult{}, err
	}
	if p.Op != "group-sync-now" {
		err = store.Apply(s)
	}
	return groupResult{sync: true}, err
}

func (b *desktopBridge) groupSignal(ctx context.Context, g *groupSync, op, peer string) error {
	if b.worker != nil {
		if b.worker.dial == nil {
			return errWorkbench
		}
		snapshot, code := workerSnapshot(ctx, b.worker.dial, workbenchRequest{Op: op, Peer: peer})
		if snapshot != nil {
			b.worker.latest = snapshot
			code = b.checkWorkerSnapshot(code)
		}
		if code != "ok" {
			return errWorkbench
		}
		return nil
	}
	if g == nil {
		return errWorkbench
	}
	if op == "group-join" {
		return g.join(peer)
	}
	return g.push(peer)
}

// Authorization is local even when the signaling worker is unavailable.
// The normal sync path revalidates before queueing a broadcast. If the
// command failed, fall back to the local host or the emergency IPC command.
func (b *desktopBridge) revalidateOfflineGroup(ctx context.Context, id *rendezvous.Identity) {
	if b.worker == nil {
		b.model.mu.Lock()
		r := b.model.r
		b.model.mu.Unlock()
		if r != nil && r.host != nil {
			r.host.revalidateInbound(ctx)
		}
		return
	}
	s := b.worker.latest
	if s == nil || s.ActivePeerID == "" || s.ActivePeerSource != "group" || b.worker.dial == nil {
		return
	}
	store, _ := devicegroup.NewStore(b.dir, id)
	resolver := devicegroup.AccessResolver{Group: store}
	if _, err := resolver.Resolve(devicegroup.AccessRequest{
		Source: devicegroup.Group, DeviceID: s.ActivePeerID, PeerRole: rendezvous.RoleController,
	}); err != nil {
		b.disconnectMatchingInbound(ctx, s.ActivePeerID, rendezvous.RoleController)
	}
}

func (b *desktopBridge) handleGroup(ctx context.Context, q desktopRequest) desktopReply {
	if b.managed != nil || !standaloneDomain() {
		return idleDesktopReply("managed-mode-unsupported", "托管模式下设备组授权将在 Phase 3 接入 UAC 审批策略，本机已配对控制端查看与撤销可正常使用。")
	}
	id, g := b.groupContext()
	if id == nil || b.dir == "" || q.Group == nil || q.Group.Op != q.Op {
		return idleDesktopReply("resident-in-use", "请在正在管理本机的 LandRemote 实例中执行此操作。")
	}
	if b.peerManageBusy() {
		return b.modelReply(false, nil, "busy", "请等待配对或更新完成。")
	}
	if q.Op == "group-join" {
		if err := b.groupSignal(ctx, g, q.Op, q.Group.GroupID); err != nil {
			return b.modelReply(false, nil, "group-join-failed", "未收到匹配的邀请。请核对设备组 ID，并让管理员重新同步。")
		}
		return b.groupSuccess("已加入设备组。", groupResult{})
	}
	result, err := q.Group.apply(b.dir, id)
	if err != nil {
		code, msg := "group-store-error", "无法读取或保存设备组，请检查本机状态目录。"
		switch {
		case errors.Is(err, os.ErrExist):
			code, msg = "group-already-exists", "本机已有设备组。"
		case errors.Is(err, devicegroup.ErrInvalidMember):
			code, msg = "group-invalid-member", "请核对设备 ID、公钥和成员信息。仅凭设备 ID 添加时需先配对。"
		case errors.Is(err, devicegroup.ErrUnauthorized):
			code, msg = "group-unauthorized", "当前操作需要相应的管理员权限。移出管理员前需先撤销其权限。"
		case errors.Is(err, devicegroup.ErrInvalidVault):
			code, msg = "group-invalid-vault", "请检查本机恢复包、恢复口令和 SecretKey。"
		case errors.Is(err, devicegroup.ErrEquivocationConflict):
			code, msg = "group-conflict", "名单存在冲突，已暂停自动同步。"
		case errors.Is(err, errGroupFrame):
			code, msg = "group-frame-limit", "同步数据超过 64 KiB，未保存更改。"
		}
		return b.modelReply(false, nil, code, msg)
	}
	msg := "设备组操作已完成。"
	if result.sync {
		removed := ""
		if q.Op == "group-remove-member" {
			removed = q.DeviceID
		}
		if err := b.groupSignal(ctx, g, "group-sync-now", removed); err != nil {
			if q.Op == "group-sync-now" {
				return b.modelReply(false, nil, "group-sync-failed", "当前无法连接信令服务，请稍后重试。")
			}
			b.revalidateOfflineGroup(ctx, id)
			msg = "已在本机保存，连接信令服务后请再次同步。"
		}
	}
	return b.groupSuccess(msg, result)
}

// A broken display preference cannot roll back a committed group change.
// In particular the creation receipt is the only copy of the SecretKey.
func (b *desktopBridge) groupSuccess(msg string, result groupResult) desktopReply {
	reply := b.modelReply(false, nil, "ok", msg)
	reply.OK, reply.Code, reply.Message = true, "ok", msg
	reply.SecretKey, reply.VaultJSON = result.secret, result.vault
	return reply
}
