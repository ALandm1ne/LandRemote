package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"
)

const maxInstallerSize = 2 << 30

var (
	errUpdateWrite     = errors.New("无法保存更新安装包")
	errUpdateSignature = errors.New("发布签名校验失败，已中止更新")
)

type downloadOptions struct {
	minParallelBytes, segmentSize int64
	workers                       int
	readTimeout                   time.Duration
}

func (u *appUpdater) StartDownload() error {
	_, err := u.startDownload("", false)
	return err
}

func (u *appUpdater) startDownload(releaseID string, bound bool) (DesktopUpdateStatus, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	r := u.stable.Release
	if !u.configValid || u.status.State != "available" || u.busyLocked() || r == nil || u.stable.frozen {
		return DesktopUpdateStatus{}, errors.New("请先检查可用更新")
	}

	if u.cache == nil {
		return DesktopUpdateStatus{}, errCacheUnavailable
	}
	cfg := u.config
	p, err := policyFor(cfg)
	if err != nil {
		return DesktopUpdateStatus{}, err
	}
	// Unsigned custom feeds defer checksum retrieval (and thus the ID)
	// until this explicit manual action. Never weaken signed bindings.
	deferredID := !p.RequireSignature && !p.AutomaticAllowed && r.Authority == p.Authority &&
		!u.status.SignatureVerified && r.ReleaseID == "" && u.status.ReleaseID == ""
	if (bound || releaseID != "") && (releaseID != r.ReleaseID || releaseID == "" && !deferredID) {
		return DesktopUpdateStatus{}, errors.New("更新版本已变化，请重新确认")
	}
	if u.probes.publicDisabled && r.PublicAllowed {
		copy := *r
		copy.PublicAllowed = false
		r = &copy
	}
	preferGitHub := cfg.Source == "auto" && r.PublicAllowed && u.preferGitHubLocked(r)
	op := u.beginLocked("download", originManual, 15*time.Minute)
	u.startTransferLocked(p.DiscoverySource)
	if preferGitHub {
		u.status.DownloadSource = "github"
	}
	u.workers.Go(func() {
		defer u.finish(op)
		ready, err := u.download(op, cfg, p, r, preferGitHub)
		u.mu.Lock()
		defer u.mu.Unlock()
		if !u.currentLocked(op) {
			ready.clear()
			return
		}
		if op.ctx.Err() != nil {
			err = updateNetworkError(op.ctx.Err())
		}
		u.detachLocked()
		u.status.ActiveWorkers, u.status.BytesPerSecond = 0, 0
		u.logUpdate(op, u.status.DownloadSource, "download", err)
		if err != nil {
			ready.clear()
			if errors.Is(err, errUpdateConflict) {
				u.stable.frozen = true
			}
			u.failLocked(err.Error())
			return
		}
		u.stable = ready
		if ready.transient != nil {
			u.verifiedPath = filepath.Join(ready.transient.Dir, ready.Release.Installer.Name)
			u.expected = ready.Release.Expected
			u.status.AssetSize = u.status.DownloadedBytes
		}
		u.readyLocked(ready.Cache)
	})
	return u.snapshotLocked(), nil
}

func (u *appUpdater) startTransferLocked(source string) {
	u.status.State, u.status.Message = "downloading", "正在下载安装包…"
	u.status.DownloadSource, u.status.DownloadMode = source, ""
	u.status.ActiveWorkers, u.status.BytesPerSecond = 0, 0
	u.status.DownloadedBytes, u.status.Progress = 0, 0
}

func (u *appUpdater) CancelDownload() DesktopUpdateStatus {
	s, _ := u.cancelDownload("")
	return s
}

func (u *appUpdater) cancelDownload(id string) (DesktopUpdateStatus, error) {
	u.mu.Lock()
	op := u.activeDownload
	if id != "" && (op == nil || op.DownloadID != id) {
		u.mu.Unlock()
		return DesktopUpdateStatus{}, errors.New("下载任务已变化")
	}
	if op == nil {
		s := u.snapshotLocked()
		u.mu.Unlock()
		return s, nil
	}
	// Invalidate first. No callback in the old generation owns public state
	// from here on, even if a new transfer starts before Done is closed.
	u.generation++
	u.detachLocked()
	u.startTransferLocked("")
	u.status.DownloadID = ""
	u.status.State, u.status.Message = "available", "已取消下载"
	u.status.AssetSize = u.stable.Release.Installer.Size
	s := u.snapshotLocked()
	u.mu.Unlock()
	<-op.Done
	return s, nil
}

// Workers only update counters. Each transfer has one publisher, which is
// stopped and joined before a fallback can reuse the file or change modes.
type downloadProgress struct {
	written atomic.Int64
	active  atomic.Int32
}

func (p *downloadProgress) track(u *appUpdater, op *updateOperation, mode string, size int64, workers int) func() {
	p.active.Store(int32(workers))
	last, lastBytes := time.Now(), int64(0)
	publish := func() {
		now := time.Now()
		n := p.written.Load()
		var rate int64
		if elapsed := now.Sub(last); elapsed > 0 {
			rate = int64(float64(n-lastBytes) / elapsed.Seconds())
		}
		last, lastBytes = now, n
		u.mu.Lock()
		defer u.mu.Unlock()
		if !u.currentLocked(op) || op.Kind != "download" {
			return
		}
		u.status.DownloadMode, u.status.ActiveWorkers = mode, int(p.active.Load())
		if u.status.ActiveWorkers == 0 {
			rate = 0
		}
		u.status.AssetSize, u.status.DownloadedBytes, u.status.BytesPerSecond = size, n, rate
		u.status.Progress = 0
		if size > 0 {
			u.status.Progress = min(99, int(n*100/size))
		}
	}
	publish()
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(150 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				publish()
			case <-stop:
				p.active.Store(0)
				publish()
				return
			}
		}
	}()
	return func() { close(stop); <-done }
}

type installerCandidate struct {
	source  string
	request updateRequest
}

func (u *appUpdater) download(op *updateOperation, cfg updateConfig, p sourcePolicy, r *verifiedRelease, preferGitHub bool) (stableUpdate, error) {
	ctx := op.ctx
	// A signed check binds both transfers to immutable evidence, even if the
	// server changes latest.json before the user presses Download.
	if p.RequireSignature {
		verified, err := verifyReleaseBundle(p, r.Tag, r.Installer, r.Sums, r.Signature, r.Descriptor)
		if err != nil || verified.ReleaseID != r.ReleaseID || verified.Expected != r.Expected {
			return stableUpdate{}, errUpdateSignature
		}
	} else {
		var err error
		r, err = u.fetchReleaseEvidence(ctx, cfg, p, r.Tag, r.Installer, r.SumsAsset, r.SigAsset, releaseAsset{})
		if err != nil {
			return stableUpdate{}, err
		}
	}
	first := installerCandidate{p.DiscoverySource, u.assetRequest(cfg, r.Installer)}
	var second installerCandidate
	if p.FallbackAllowed {
		switch p.Authority {
		case "official-mirror":
			if raw := publicAssetURL(r.Tag, r.Installer.Name); r.PublicAllowed && raw != "" {
				second = installerCandidate{"github", publicAssetRequest(raw)}
				if preferGitHub {
					first, second = second, first
				}
			}
		case "official-github":
			// Validate the mirror lazily, only if a second transfer is needed.
			second.source = "mirror"
		}
	}
	attempt := ctx
	if second.source != "" {
		deadline, _ := ctx.Deadline()
		var cancel context.CancelFunc
		attempt, cancel = context.WithDeadline(ctx, deadline.Add(-3*time.Minute))
		defer cancel()
	}
	ready, err := u.downloadCandidate(attempt, op, p, r, first, op.ID)
	if err == nil || second.source == "" || ctx.Err() != nil || !shouldFallback(err) && attempt.Err() == nil {
		return ready, err
	}
	// The previous transfer has joined all Range workers and the progress
	// publisher and released its unpublished directory. Start from byte zero.
	u.mu.Lock()
	if !u.currentLocked(op) {
		u.mu.Unlock()
		return stableUpdate{}, context.Canceled
	}
	if second.source == "github" && u.probes.publicDisabled {
		u.mu.Unlock()
		return stableUpdate{}, err
	}
	u.logUpdate(op, first.source, "transfer", err)
	u.startTransferLocked(second.source)
	u.mu.Unlock()
	if second.request.raw == "" {
		mirror := updateConfig{Source: "mirror", Token: cfg.Token}
		s := initialUpdateStatus(mirror)
		candidate, mirrorErr := u.discover(ctx, mirror, &s)
		if mirrorErr != nil || candidate == nil || candidate.Authority != "official-mirror" ||
			candidate.Tag != r.Tag || candidate.ContentID != r.ContentID || candidate.SignatureSHA256 != r.SignatureSHA256 ||
			candidate.Installer.Size != r.Installer.Size || candidate.ManifestFormat != r.ManifestFormat {
			return stableUpdate{}, err
		}
		second.request = u.assetRequest(mirror, candidate.Installer)
	}
	return u.downloadCandidate(ctx, op, p, r, second, operationID())
}

func (u *appUpdater) downloadCandidate(ctx context.Context, op *updateOperation, p sourcePolicy, r *verifiedRelease, candidate installerCandidate, id string) (result stableUpdate, err error) {
	size := r.Installer.Size
	reserve := size
	if reserve == 0 {
		reserve = maxInstallerSize
	}
	stage, err := u.cache.stage(ctx, id, reserve)
	if errors.Is(err, errCacheBudget) {
		return result, errCacheBudget
	}
	if err != nil {
		return result, errUpdateWrite
	}
	defer func() {
		if result.transient == nil {
			stage.Close()
		}
	}()
	f, err := stage.createInstaller(r.Installer.Name)
	if err != nil {
		return result, errUpdateWrite
	}
	err = u.transferInstaller(ctx, candidate.request, size, f, op)
	if err != nil {
		err = installerFailure(err, candidate.source)
	}
	if err == nil && f.Sync() != nil {
		err = errUpdateWrite
	}
	if closeErr := f.Close(); err == nil && closeErr != nil {
		err = errUpdateWrite
	}
	if err != nil {
		return result, err
	}
	if ctx.Err() != nil {
		return result, updateNetworkError(ctx.Err())
	}
	u.mu.Lock()
	if !u.currentLocked(op) {
		u.mu.Unlock()
		return result, context.Canceled
	}
	u.status.Progress, u.status.BytesPerSecond = 99, 0
	u.status.Message = "正在校验安装包 SHA-256…"
	u.mu.Unlock()
	if err := stage.verifyInstaller(ctx, r); err != nil {
		if errors.Is(err, errInstallerHash) {
			return result, installerFailure(err, candidate.source)
		}
		return result, errUpdateWrite
	}
	if !persistentAuthority(p) {
		return stableUpdate{Release: r, transient: stage}, nil
	}
	lease, err := u.cache.publish(ctx, stage, r)
	if errors.Is(err, errCacheBudget) || errors.Is(err, errCacheBusy) {
		return result, err
	}
	if err != nil {
		if errors.Is(err, errUpdateConflict) || errors.Is(err, errUpdateRollback) {
			return result, err
		}
		return result, errUpdateWrite
	}
	return stableUpdate{Release: r, Cache: lease}, nil
}

func (u *appUpdater) transferInstaller(ctx context.Context, source updateRequest, size int64, f *os.File, op *updateOperation) error {
	probe, err := u.probeInstaller(ctx, source, size)
	if err != nil {
		return err
	}
	if probe.target.raw != "" && probe.size >= u.downloadOptions.minParallelBytes {
		return u.downloadRanges(ctx, source, probe, f, op)
	}
	return u.downloadStream(ctx, source, probe, f, op)
}

func (u *appUpdater) downloadStream(ctx context.Context, source updateRequest, probe installerProbe, f *os.File, op *updateOperation) error {
	res, size := probe.stream, probe.size
	if res == nil {
		var err error
		res, err = u.fetch(ctx, source)
		if err != nil {
			return err
		}
	}
	defer res.Body.Close()
	if !identityResponse(res) || res.ContentLength > maxInstallerSize ||
		(size > 0 && res.ContentLength > 0 && size != res.ContentLength) {
		return errInstallerHash
	}
	if size == 0 && res.ContentLength > 0 {
		size = res.ContentLength
	}
	var p downloadProgress
	stop := p.track(u, op, "single", size, 1)
	defer stop()
	buf := make([]byte, 64<<10)
	var total int64
	for ctx.Err() == nil {
		n, err := res.Body.Read(buf)
		if n > 0 {
			total += int64(n)
			if total > maxInstallerSize || (size > 0 && total > size) {
				return errInstallerHash
			}
			if _, writeErr := f.Write(buf[:n]); writeErr != nil {
				return errUpdateWrite
			}
			p.written.Store(total)
		}
		if err == io.EOF {
			if total == 0 || (size > 0 && total != size) {
				return errInstallerHash
			}
			return nil
		}
		if err != nil {
			return updateNetworkError(err)
		}
	}
	return updateNetworkError(ctx.Err())
}
