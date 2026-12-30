package main

import (
	"context"
	"errors"
	"strings"

	"landremote/internal/manageipc"
	"landremote/internal/releasesig"
	"landremote/internal/winupdate"
)

// The B2 maintenance reply already binds the active logon, installation,
// manager epoch and admission revision. A missing extension is the legacy
// case. A broken binding or an unrecognised response must never trigger UAC.
const serviceOfferPrefix = "official-update-v1/"
const serviceIncompatible = "当前系统服务不支持免 UAC 更新，将请求管理员授权"
const serviceUntrusted = "无法验证系统服务的更新资格，已停止安装"
const updateVersionRejected = "只能安装比当前版本更高的正式版本"

type serviceUpdateRoute struct {
	ticket, digest, target string
	scope                  managedInstallScope
	reason                 string
	blocked                bool
}

func (r serviceUpdateRoute) eligible() bool {
	return !r.blocked && r.reason == "" && manageipc.ValidNonce(r.ticket) && manageipc.ValidNonce(r.digest)
}

// This is the only application payload for starting a local service update.
// In particular it cannot encode filesystem paths, process IDs or a URL.
type serviceInstallIntent struct {
	Version   uint16 `json:"v"`
	Operation string `json:"op"`
	ID        string `json:"operation_id"`
	Candidate string `json:"candidate_id"`
	Target    string `json:"target_version"`
}

func (r serviceUpdateRoute) accepts(q serviceInstallIntent) bool {
	return r.eligible() && q.Version == 1 && q.Operation == "update.begin_local" &&
		manageipc.ValidID(q.ID) && q.Candidate == r.digest && q.Target == r.target &&
		winupdate.CheckServiceUpgrade(currentAppVersion(), q.Target) == nil
}

func serviceBundleID(target, sums, signature string) string {
	return updateDigest("b2-service", target, sums, signature)
}

func (b *desktopBridge) serviceInstallRoute(ctx context.Context, s desktopUpdateStatus) serviceUpdateRoute {
	fallback := func(reason string) serviceUpdateRoute { return serviceUpdateRoute{reason: reason} }
	block := func(reason string) serviceUpdateRoute { return serviceUpdateRoute{reason: reason, blocked: true} }
	if s.State != "ready" || b.updater == nil {
		return serviceUpdateRoute{}
	}
	u := b.updater
	u.mu.Lock()
	r, cfg := u.stable.Release, u.config
	verified := u.stable.Cache != nil && r != nil && r.ReleaseID == s.ReleaseID && r.Tag == s.LatestVersion &&
		r.ManifestFormat == releasesig.FormatV2 && len(r.Descriptor) > 0 && s.SignatureVerified &&
		r.TrustID != "" && cacheHex(r.SumsSHA256, 64) && cacheHex(r.SignatureSHA256, 64)
	ready := u.installAllowedLocked()
	u.mu.Unlock()
	if r != nil && r.Tag != "" {
		if order, err := compareSemver(r.Tag, currentAppVersion()); err != nil || order <= 0 {
			return block(updateVersionRejected)
		}
	}
	p, err := policyFor(cfg)
	if err != nil || !persistentAuthority(p) || r != nil && r.Authority != p.Authority {
		return fallback("自定义更新源需要管理员授权")
	}
	if !b2TrustAvailable() || !b.updateNegotiated || !verified || r.TrustID != p.TrustID {
		return fallback("当前版本或更新包不支持免 UAC 安装")
	}
	if !ready || b.b2RecoveryRequired() {
		return block(serviceUntrusted)
	}
	if b.managed == nil {
		return fallback("未连接受信任的系统服务，将请求管理员授权")
	}
	if winupdate.CheckServiceUpgrade(currentAppVersion(), r.Version) != nil {
		return block(updateVersionRejected)
	}
	keys, err := releasesig.ParsePublicKeys(defaultUpdatePublicKey)
	if err != nil || revisionOf(r.Sums) != r.SumsSHA256 || revisionOf(r.Signature) != r.SignatureSHA256 {
		return block(serviceUntrusted)
	}
	if _, err := winupdate.VerifyServiceBundle(keys, r.Tag, r.Sums, r.Signature, r.Descriptor); err != nil {
		if _, legacy := releasesig.VerifyB2Release(keys, r.Tag, r.Sums, r.Signature, r.Descriptor); legacy == nil {
			return fallback("此官方发行未提供签名安装清单，将请求管理员授权")
		}
		return block(serviceUntrusted)
	}
	ctx, cancel := context.WithTimeout(ctx, workbenchTimeout)
	defer cancel()
	reply, err := b.managed.managedMaintenance(ctx)
	if err != nil {
		return block(serviceUntrusted)
	}
	scope, err := managedInstallProjection(b.managed.installationID, reply)
	if err != nil {
		return block(updateMaintenanceBusy)
	}
	if reply.Body.Next == "" && reply.Body.Digest == "" {
		return fallback(serviceIncompatible)
	}
	if reply.Body.Next == serviceOfferPrefix+"disabled" && reply.Body.Digest == "" {
		return fallback("本机策略未启用免 UAC 更新，将请求管理员授权")
	}
	if reply.Body.Next == serviceOfferPrefix+"display" {
		return block("请先解锁宿主并确认超级屏和物理显示已恢复")
	}
	if reply.Body.Next == serviceOfferPrefix+"checking" {
		return block("系统服务正在核对官方发行，请稍后重试")
	}
	ticket, ok := strings.CutPrefix(reply.Body.Next, serviceOfferPrefix)
	if !ok || !manageipc.ValidNonce(ticket) || b.managed.openUpdate == nil ||
		reply.Body.Digest != serviceBundleID(r.Version, r.SumsSHA256, r.SignatureSHA256) {
		return block(serviceUntrusted)
	}
	if m := b.model; m != nil {
		m.mu.Lock()
		busy := m.viewer != nil || m.maintenance || m.pairing || m.external != b.managed
		m.mu.Unlock()
		if busy {
			return block(updateForeignSession)
		}
	}
	return serviceUpdateRoute{scope: scope, ticket: ticket, digest: reply.Body.Digest, target: r.Version}
}

type serviceInstallSupervisor struct {
	backend *managedBackend
	route   serviceUpdateRoute
}

func (s serviceInstallSupervisor) Begin(ctx context.Context, req winupdate.TransactionRequest) (updateTransaction, error) {
	r := s.route
	m := req.Managed
	if s.backend == nil || s.backend.openUpdate == nil || m == nil || m.InstallationID != r.scope.InstallationID ||
		req.B2Evidence == nil || !manageipc.ValidID(req.TransactionID) || m.OperationID != req.TransactionID ||
		releasesig.CanonicalVersion(req.TargetVersion) != r.target || m.TargetVersion != req.TargetVersion ||
		revisionOf(req.B2Evidence.Sums) != m.ReleaseBundleID ||
		serviceBundleID(r.target, m.ReleaseBundleID, revisionOf(req.B2Evidence.Signature)) != r.digest {
		return nil, errInstallPermit
	}
	release, err := releasesig.ParsePublicKeys(defaultUpdatePublicKey)
	if err != nil {
		return nil, errInstallPermit
	}
	desc, err := winupdate.VerifyServiceBundle(release, r.target, req.B2Evidence.Sums, req.B2Evidence.Signature, req.B2Evidence.Descriptor)
	if err != nil || desc.SHA256 != req.ExpectedSHA256 {
		return nil, errInstallPermit
	}
	q := serviceInstallIntent{1, "update.begin_local", req.TransactionID, r.digest, r.target}
	if !r.accepts(q) {
		return nil, errInstallPermit
	}
	tx, err := s.backend.openUpdate(ctx, r, q)
	if err != nil || tx == nil {
		return tx, err
	}
	return &watchedServiceUpdate{updateTransaction: tx, req: req}, nil
}

// The watcher runs in the original logon. Only the local watcher needs
// desktop PIDs; the SYSTEM side never receives them.
type watchedServiceUpdate struct {
	updateTransaction
	req   winupdate.TransactionRequest
	watch *winupdate.ServiceWatch
}

func (t *watchedServiceUpdate) WaitElevationReady(ctx context.Context) error {
	if err := t.updateTransaction.WaitElevationReady(ctx); err != nil {
		return err
	}
	w, err := winupdate.BeginServiceWatch(ctx, t.req)
	t.watch = w
	return err
}

func (t *watchedServiceUpdate) Abort(ctx context.Context) error {
	if t.watch != nil {
		_ = t.watch.Abort()
	}
	return t.updateTransaction.Abort(ctx)
}

func (t *watchedServiceUpdate) Commit(ctx context.Context, pids []uint32) error {
	if t.watch == nil || len(pids) != 0 {
		return errInstallPermit
	}
	err := t.updateTransaction.Commit(ctx, nil)
	if err != nil {
		if errors.Is(err, winupdate.ErrCommitUnknown) {
			_ = t.watch.ObserveUnknown()
		} else {
			_ = t.watch.Abort()
		}
		return err
	}
	// Commit is irreversible even if the local observer disappears.
	_ = t.watch.Commit()
	return nil
}
