package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"landremote/internal/releasesig"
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

type downloadOperation struct {
	generation uint64
	cancel     context.CancelFunc
	done       chan struct{}
	result     DesktopUpdateStatus
}

func (u *appUpdater) StartDownload() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.status.State != "available" || u.busyLocked() {
		return errors.New("请先检查可用更新")
	}
	u.generation++
	ctx, cancel := context.WithTimeout(u.ctx, 15*time.Minute)
	op := &downloadOperation{generation: u.generation, cancel: cancel, done: make(chan struct{})}
	u.activeDownload = op
	cfg, sums, sig, installer := u.config, u.sums, u.sig, u.installer
	targetVersion := u.status.LatestVersion
	u.status.State, u.status.Message = "downloading", "正在下载安装包…"
	u.workers.Go(func() {
		defer cancel()
		path, sum, err := u.download(ctx, cfg, targetVersion, sums, sig, installer, op.generation)
		u.mu.Lock()
		ctxErr := ctx.Err()
		if path != "" && (op.generation != u.generation || ctxErr != nil) {
			// Cancellation can race the rename. Keep the operation busy until
			// even a just-published file has been removed.
			u.mu.Unlock()
			os.Remove(path)
			os.Remove(filepath.Dir(path))
			u.mu.Lock()
		}
		u.status.ActiveWorkers, u.status.BytesPerSecond = 0, 0
		switch {
		case op.generation != u.generation && u.ctx.Err() != nil:
			u.failLocked("更新操作已取消")
		case op.generation != u.generation:
			u.status.State, u.status.Message = "available", "已取消下载"
			u.status.DownloadMode, u.status.DownloadedBytes, u.status.Progress = "", 0, 0
			u.status.AssetSize = installer.Size
		case ctxErr != nil:
			u.failLocked(updateNetworkError(ctxErr).Error())
		case err != nil:
			u.failLocked(err.Error())
		default:
			u.verifiedPath, u.expected = path, sum
			u.status.AssetSize = u.status.DownloadedBytes
			u.status.State, u.status.Progress, u.status.Message = "ready", 100, "下载并校验完成，可立即安装并重启"
		}
		u.activeDownload = nil
		op.result = u.snapshotLocked()
		close(op.done)
		u.mu.Unlock()
	})
	return nil
}

// CancelDownload invalidates progress before signalling the worker. Concurrent
// callers join the same operation, even if another download starts immediately.
func (u *appUpdater) CancelDownload() DesktopUpdateStatus {
	u.mu.Lock()
	op := u.activeDownload
	if op == nil {
		s := u.snapshotLocked()
		u.mu.Unlock()
		return s
	}
	if op.generation == u.generation {
		u.generation++
	}
	u.mu.Unlock()
	op.cancel()
	<-op.done
	return op.result
}

// Workers only update counters. Each transfer has one publisher, which is
// stopped and joined before a fallback can reuse the file or change modes.
type downloadProgress struct {
	written atomic.Int64
	active  atomic.Int32
}

func (p *downloadProgress) track(u *appUpdater, gen uint64, mode string, size int64, workers int) func() {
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
		if gen != u.generation {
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

func (u *appUpdater) download(ctx context.Context, cfg updateConfig, targetVersion string, sums, sig, installer releaseAsset, gen uint64) (string, [sha256.Size]byte, error) {
	var sum [sha256.Size]byte
	checks, err := u.asset(ctx, cfg, sums)
	if err != nil {
		return "", sum, err
	}
	data, err := readUpdateData(checks.Body, 256<<10)
	checks.Body.Close()
	if err != nil {
		return "", sum, err
	}
	if cfg.requiresReleaseSignature() {
		pubs, err := releasesig.ParsePublicKeys(defaultUpdatePublicKey)
		if err != nil {
			return "", sum, errUpdatePublicKey
		}
		if sig.Name == "" {
			return "", sum, errUpdateMissingSignature
		}
		res, err := u.asset(ctx, cfg, sig)
		if err != nil {
			return "", sum, errUpdateSignature
		}
		sigData, err := readUpdateData(res.Body, releasesig.MaxSignatureFileSize)
		res.Body.Close()
		if err == nil {
			_, err = releasesig.VerifySums(pubs, targetVersion, data, sigData)
		}
		if err != nil {
			return "", sum, errUpdateSignature
		}
	}
	sum, err = parseUpdateChecksum(data, installer.Name)
	if err != nil {
		return "", sum, err
	}

	root := filepath.Join(u.tempDir, "landremote-update")
	if os.MkdirAll(root, 0700) != nil {
		return "", sum, errUpdateWrite
	}
	dir := filepath.Join(root, "download-"+rand.Text())
	if createPrivateUpdateDir(dir) != nil {
		return "", sum, errUpdateWrite
	}
	path := filepath.Join(dir, installer.Name)
	f, err := os.CreateTemp(dir, installer.Name+".part-*")
	if err != nil {
		os.Remove(dir)
		return "", sum, errUpdateWrite
	}
	part := f.Name()
	published := false
	defer func() {
		if f != nil {
			f.Close()
		}
		if !published {
			os.Remove(part)
			os.Remove(dir)
		}
	}()

	if err := u.transferInstaller(ctx, u.assetRequest(cfg, installer), installer.Size, f, gen); err != nil {
		return "", sum, err
	}
	if ctx.Err() != nil {
		return "", sum, updateNetworkError(ctx.Err())
	}
	u.mu.Lock()
	if gen == u.generation {
		u.status.Progress, u.status.BytesPerSecond = 99, 0
		u.status.Message = "正在校验安装包 SHA-256…"
	}
	u.mu.Unlock()
	if f.Sync() != nil || f.Close() != nil {
		return "", sum, errUpdateWrite
	}
	f = nil
	staged, err := openUpdateInstaller(part)
	if err != nil {
		return "", sum, errUpdateWrite
	}
	err = verifyInstaller(ctx, staged, sum)
	closeErr := staged.Close()
	if ctx.Err() != nil {
		return "", sum, updateNetworkError(ctx.Err())
	}
	if err != nil {
		return "", sum, err
	}
	if closeErr != nil || os.Rename(part, path) != nil {
		return "", sum, errUpdateWrite
	}
	published = true
	return path, sum, nil
}

func (u *appUpdater) transferInstaller(ctx context.Context, source updateRequest, size int64, f *os.File, gen uint64) error {
	probe, err := u.probeInstaller(ctx, source, size)
	if err != nil {
		return err
	}
	if probe.target.raw != "" && probe.size >= u.downloadOptions.minParallelBytes {
		return u.downloadRanges(ctx, source, probe, f, gen)
	}
	return u.downloadStream(ctx, source, probe, f, gen)
}

func (u *appUpdater) downloadStream(ctx context.Context, source updateRequest, probe installerProbe, f *os.File, gen uint64) error {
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
		return errors.New(hashFailure)
	}
	if size == 0 && res.ContentLength > 0 {
		size = res.ContentLength
	}
	var p downloadProgress
	stop := p.track(u, gen, "single", size, 1)
	defer stop()
	buf := make([]byte, 64<<10)
	var total int64
	for ctx.Err() == nil {
		n, err := res.Body.Read(buf)
		if n > 0 {
			total += int64(n)
			if total > maxInstallerSize || (size > 0 && total > size) {
				return errors.New(hashFailure)
			}
			if _, writeErr := f.Write(buf[:n]); writeErr != nil {
				return errUpdateWrite
			}
			p.written.Store(total)
		}
		if err == io.EOF {
			if total == 0 || (size > 0 && total != size) {
				return errors.New(hashFailure)
			}
			return nil
		}
		if err != nil {
			return updateNetworkError(err)
		}
	}
	return updateNetworkError(ctx.Err())
}
