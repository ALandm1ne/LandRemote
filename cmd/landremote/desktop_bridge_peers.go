package main

import (
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"landremote/internal/manageipc"
	"landremote/internal/rendezvous"
)

func parsePeerManageRequest(line []byte, op string) (desktopRequest, bool) {
	switch op {
	case "unpair-device", "host-block-controller", "host-unblock-controller":
		var msg struct {
			Direction string `json:"direction"`
			Version   int    `json:"v"`
			Op        string `json:"op"`
			DeviceID  string `json:"deviceId"`
		}
		fields, err := qtFields(line, "v", "op", "deviceId", "direction")
		if err != nil || decodeQtJSON(line, &msg) != nil || msg.Version != 1 || msg.Op != op ||
			fields["direction"] != nil && (op != "unpair-device" || msg.Direction != "all" && msg.Direction != "inbound") {
			return desktopRequest{}, false
		}
		_, e := hex.DecodeString(msg.DeviceID)
		if len(msg.DeviceID) != 64 || e != nil || strings.ToLower(msg.DeviceID) != msg.DeviceID {
			return desktopRequest{}, false
		}
		return desktopRequest{Version: 1, Op: op, DeviceID: msg.DeviceID, Direction: msg.Direction}, true
	case "clear-all-peers", "reset-local-identity":
		var msg struct {
			Version int    `json:"v"`
			Op      string `json:"op"`
		}
		fields, err := qtFields(line, "v", "op")
		if err != nil || len(fields) != 2 || decodeQtJSON(line, &msg) != nil || msg.Version != 1 {
			return desktopRequest{}, false
		}
		return desktopRequest{Version: 1, Op: op}, true
	default:
		return desktopRequest{}, false
	}
}

func (b *desktopBridge) peerManageBusy() bool {
	if b.model == nil {
		return false
	}
	b.model.mu.Lock()
	busy := b.model.maintenance || b.model.pairing
	b.model.mu.Unlock()
	return busy || (b.updater != nil && b.updater.Active())
}

func (b *desktopBridge) refreshAfterPeerChange(ctx context.Context) {
	if b.worker != nil {
		_ = b.pollWorker(ctx, "refresh")
		return
	}
	if b.model == nil {
		return
	}
	b.model.mu.Lock()
	r := b.model.r
	b.model.mu.Unlock()
	if r != nil && r.tracker != nil {
		waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_ = r.tracker.refreshNow(waitCtx)
		cancel()
	}
}

func (b *desktopBridge) handlePeerManage(ctx context.Context, q desktopRequest) desktopReply {
	if b.managed != nil || !standaloneDomain() {
		return idleDesktopReply("access-denied", "设备身份已由系统服务保护。")
	}
	if b.model == nil {
		return idleDesktopReply("resident-in-use", "请在正在管理本机的 LandRemote 实例中执行此操作。")
	}
	switch q.Op {
	case "unpair-device":
		return b.handleUnpairDevice(ctx, q.DeviceID, q.Direction)
	case "host-block-controller", "host-unblock-controller":
		block := q.Op == "host-block-controller"
		reply := b.setControllerBlocked(ctx, q.DeviceID, block)
		if !block || !reply.OK {
			return reply
		}
		wait, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if b.model.stopViewers(wait, q.DeviceID, "") != nil {
			return b.modelReply(false, nil, "busy", "已阻止控制端，仍在等待远控窗口关闭。")
		}
		return b.modelReply(false, nil, reply.Code, reply.Message)
	case "clear-all-peers":
		return b.handleClearAllPeers(ctx)
	case "reset-local-identity":
		return b.handleResetLocalIdentity(ctx)
	default:
		return idleDesktopReply("bad-request", "未知操作")
	}
}

// Managed revocation is a durable denial, never a local store deletion.
// Retain the history so an old approval cannot re-enable a removed pairing.
func (b *desktopBridge) handleManagedPeerRemoval(ctx context.Context, q desktopRequest) desktopReply {
	m := b.managed
	s := m.observation()
	if s == nil || !s.managedOperator {
		return idleDesktopReply("access-denied", "请在设置中申请操作权限。")
	}
	op := "peers.revoke-all"
	var body any = manageipc.Empty{}
	keepHost := false
	if q.Op == "unpair-device" || q.Op == "host-block-controller" {
		// Use the authenticated observation. An emergency must never queue
		// behind a control poll or wait for an in-flight approval.
		peer, ok := s.removalPeer(q.DeviceID, q.Direction == "inbound" || q.Op == "host-block-controller")
		if !ok {
			return idleDesktopReply("unknown-peer", "未找到已配对设备。")
		}
		keepHost = q.Direction == "inbound" && peer.Role == rendezvous.RoleBoth
		if keepHost {
			peer.Role = rendezvous.RoleController
		}
		op = "peers.revoke"
		body = manageipc.PeerTarget{DeviceID: peer.DeviceID, Role: peer.Role, PublicKey: peer.PubKey,
			PairedAt: strconv.FormatInt(peer.PairedAt, 10), RevokedEpoch: &peer.RevokedEpoch}
	} else if q.Op != "clear-all-peers" {
		return idleDesktopReply("bad-request", "未知操作")
	}
	r, err := m.invoke(ctx, manageipc.Emergency, op, body)
	if err != nil || !r.Committed {
		return idleDesktopReply("service-unavailable", "未能确认系统服务已撤销配对，请刷新后检查。")
	}
	m.snapshot.CompareAndSwap(s, nil)
	if keepHost {
		return idleDesktopReply("ok", "已撤销控制本机的权限，仍可连接对方。")
	}
	if op == "peers.revoke-all" {
		b.fenceViewer()
	} else {
		wait, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if b.model.stopViewers(wait, q.DeviceID, "") != nil {
			return idleDesktopReply("busy", "已撤销配对，仍在等待远控窗口关闭。")
		}
	}
	for _, peer := range s.Peers {
		if op == "peers.revoke-all" || peer.ID == q.DeviceID {
			_ = removeAllPeerPrefs(b.dir, peer.ID)
		}
	}
	return idleDesktopReply("ok", "系统服务已撤销配对。")
}

func (b *desktopBridge) handleUnpairDevice(ctx context.Context, id, direction string) desktopReply {
	if b.peerManageBusy() {
		return b.modelReply(false, nil, "busy", "正在进行配对或更新，请稍后再解除配对。")
	}
	store := openPeerStore(b.dir)
	rec, err := store.Get(id)
	if errors.Is(err, rendezvous.ErrPeerUnknown) {
		return b.modelReply(false, nil, "unknown-peer", "未找到已配对设备。")
	}
	if err != nil {
		return b.modelReply(false, nil, "store-error", "无法读取已配对设备列表。")
	}
	if direction == "inbound" {
		if !rec.CanBeControlledBy() {
			return b.modelReply(false, nil, "bad-request", "此设备没有控制本机的配对权限。")
		}
		if rec.Role == rendezvous.RoleBoth {
			if err := store.removeInbound(id); err != nil {
				return b.modelReply(false, nil, "store-error", "未能撤销控制权限。")
			}
			b.disconnectMatchingInbound(ctx, id, rec.Role)
			b.refreshAfterPeerChange(ctx)
			return b.modelReply(false, nil, "ok", "已撤销控制本机的权限，仍可连接对方。")
		}
	}
	waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	stopErr := b.model.stopViewers(waitCtx, id, "")
	cancel()
	if stopErr != nil {
		return b.modelReply(false, nil, "busy", "无法关闭当前远控窗口，请先关闭窗口后再试。")
	}
	// Revocation barrier before disconnecting or deleting the record.
	if _, revErr := store.SetRevoked(id, true, 0); revErr != nil && !errors.Is(revErr, errPeerEpochExhausted) {
		return b.modelReply(false, nil, "store-error", "无法撤销设备信任状态，请重试。")
	}
	b.disconnectMatchingInbound(ctx, id, rec.Role)
	if _, rmErr := store.Remove(id); rmErr != nil && !errors.Is(rmErr, rendezvous.ErrPeerUnknown) {
		return b.modelReply(false, nil, "store-error", "无法移除已配对设备记录，请重试。")
	}
	_ = removeAllPeerPrefs(b.dir, id)
	_ = removeSignalPeerPolicies(b.dir, id)
	b.refreshAfterPeerChange(ctx)
	return b.modelReply(false, nil, "ok", "已解除配对。")
}

func (b *desktopBridge) disconnectMatchingInbound(ctx context.Context, id, role string) {
	waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if b.worker != nil {
		s := b.worker.latest
		if rendezvous.CanBeControlledBy(role) && s != nil && s.Busy && id != "" && s.ActivePeerID == id {
			_ = b.worker.command(waitCtx, workbenchRequest{Op: "disconnect", Peer: id})
		}
		return
	}
	b.model.mu.Lock()
	r := b.model.r
	b.model.mu.Unlock()
	if r != nil && r.host != nil && r.host.ActivePeerID() == id {
		_ = r.host.disconnectPeer(waitCtx, id)
	}
}

func (b *desktopBridge) handleClearAllPeers(ctx context.Context) desktopReply {
	if b.peerManageBusy() {
		return b.modelReply(false, nil, "busy", "正在进行配对或更新，请稍后再清空设备。")
	}
	waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	stopErr := b.model.StopOutbound(waitCtx)
	cancel()
	if stopErr != nil {
		return b.modelReply(false, nil, "busy", "无法关闭当前远控窗口，请先关闭窗口后再试。")
	}
	store := openPeerStore(b.dir)
	peers, err := store.List()
	if err != nil {
		return b.modelReply(false, nil, "store-error", "无法读取已配对设备列表。")
	}
	for _, p := range peers {
		if _, revErr := store.SetRevoked(p.DeviceID, true, 0); revErr != nil && !errors.Is(revErr, errPeerEpochExhausted) {
			return b.modelReply(false, nil, "store-error", "无法撤销全部设备信任状态，请重试。")
		}
	}
	b.disconnectAnyInbound(ctx)
	for _, p := range peers {
		if _, rmErr := store.Remove(p.DeviceID); rmErr != nil && !errors.Is(rmErr, rendezvous.ErrPeerUnknown) {
			return b.modelReply(false, nil, "store-error", "无法移除已配对设备记录，请重试。")
		}
	}
	_ = clearAllPeerPrefs(b.dir)
	_ = clearAllSignalPeerPolicies(b.dir)
	b.refreshAfterPeerChange(ctx)
	return b.modelReply(false, nil, "ok", "已清空全部配对设备。")
}

func (b *desktopBridge) disconnectAnyInbound(ctx context.Context) {
	waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if b.worker != nil {
		if b.worker.latest != nil && b.worker.latest.Busy {
			_ = b.worker.command(waitCtx, workbenchRequest{Op: "disconnect"})
		}
		return
	}
	b.model.mu.Lock()
	r := b.model.r
	b.model.mu.Unlock()
	if r != nil && r.host != nil && r.host.Snapshot().Busy {
		_ = r.host.DisconnectSession(waitCtx)
	}
}

func (b *desktopBridge) handleResetLocalIdentity(ctx context.Context) desktopReply {
	b.refreshServiceStatus()
	if b.worker != nil {
		if b.peerManageBusy() {
			return b.modelReply(false, nil, "busy", "正在进行配对或更新，请稍后再重置本机设备身份。")
		}
		wait, cancel := context.WithTimeout(ctx, 3*time.Second)
		err := b.model.StopOutbound(wait)
		cancel()
		// An outbound session can still be busy in the last UI poll after
		// StopOutbound has released it. Obtain a fresh authoritative check.
		if err == nil && b.worker.latest != nil && b.worker.latest.SessionBusy && !b.worker.latest.Busy {
			_ = b.pollWorker(ctx, "snapshot")
		}
		if err != nil || b.activeSessionForServiceChange() {
			return b.modelReply(false, nil, "busy", "请先结束当前远控会话后再重置本机设备身份。")
		}
		result := b.worker.operate(ctx, "reset-identity")
		switch result.Code {
		case "ok", "store-error":
			b.worker.latest = nil
			b.model.mu.Lock()
			b.model.id = nil
			b.model.mu.Unlock()
			msg := "已重置本机设备身份，后台服务正在重新上线…"
			if result.Code == "store-error" {
				msg += "部分配对数据未能清除，请检查并清空配对设备。"
			}
			reply := b.modelReply(false, nil, result.Code, msg)
			reply.RestartBridge = true
			return reply
		case "busy":
			return b.modelReply(false, nil, "busy", "后台服务正在处理会话或更新，请稍后再重置本机设备身份。")
		case "identity-error":
			return b.modelReply(false, nil, result.Code, "无法重置本机设备身份，请检查目录写入权限。")
		}
		return b.modelReply(false, nil, "service-unavailable", "后台服务正在启动，请稍候重试。")
	}
	if b.running || desktopWorker(b.dir) != nil {
		return b.modelReply(false, nil, "service-unavailable", "后台服务正在启动，请稍候重试。")
	}
	if b.activeSessionForServiceChange() || (b.updater != nil && b.updater.Active()) {
		return b.modelReply(false, nil, "busy", "请先结束当前远控会话或等待更新完成后再重置本机设备身份。")
	}
	admit, err := acquireSessionAdmission(b.dir)
	if err != nil {
		return b.modelReply(false, nil, "busy", "请先结束当前远控会话或等待更新完成后再重置本机设备身份。")
	}
	defer admit()
	release, err := acquireExclusiveSessionGuard(b.dir)
	if err != nil {
		return b.modelReply(false, nil, "busy", "请先结束当前远控会话或等待更新完成后再重置本机设备身份。")
	}
	defer release()
	b.model.mu.Lock()
	r := b.model.r
	b.model.r = nil
	b.model.mu.Unlock()
	if r != nil {
		r.close()
	}
	newID, err := rendezvous.ReplaceIdentity(b.dir)
	if err != nil {
		if r != nil {
			defer func() {
				b.model.mu.Lock()
				defer b.model.mu.Unlock()
				b.model.start()
			}()
		}
		return b.modelReply(false, nil, "identity-error", "无法重置本机设备身份，请检查目录写入权限。")
	}
	b.model.mu.Lock()
	b.model.id = newID
	b.model.mu.Unlock()
	code, message := "ok", "已重置本机设备身份，正在重新上线…"
	if cleanupReplacedIdentity(b.dir) != nil {
		code, message = "store-error", "本机设备身份已重置，但配对数据未完全清除。请检查写入权限并清空配对设备。"
	}
	reply := b.modelReply(false, nil, code, message)
	reply.RestartBridge = true
	return reply
}

func cleanupReplacedIdentity(dir string) error {
	clearWorkerStartupError(dir)

	// The old identity is gone. Finish independent cleanup even on a store
	// failure, then recycle the bridge with the new identity in either case.
	store := openPeerStore(dir)
	peers, cleanupErr := store.List()
	for _, p := range peers {
		if _, revErr := store.SetRevoked(p.DeviceID, true, 0); revErr != nil && !errors.Is(revErr, errPeerEpochExhausted) {
			cleanupErr = revErr
		}
	}
	for _, p := range peers {
		if _, rmErr := store.Remove(p.DeviceID); rmErr != nil && !errors.Is(rmErr, rendezvous.ErrPeerUnknown) {
			cleanupErr = rmErr
		}
	}
	// These keys belong to the replaced identity. Never attach a new
	// identity to the old trust root or leave its admin seed accessible.
	if release, err := lockGroup(dir); err != nil {
		cleanupErr = errors.Join(cleanupErr, err)
	} else {
		for _, name := range []string{"group-admin-key.json", "group-state.json", "group-local-deny.json", groupVaultFile} {
			if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				cleanupErr = errors.Join(cleanupErr, err)
			}
		}
		release()
	}
	return errors.Join(cleanupErr, clearAllPeerPrefs(dir), clearAllSignalPeerPolicies(dir))
}
