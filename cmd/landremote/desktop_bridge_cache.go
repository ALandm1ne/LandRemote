package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
)

type cacheInfo struct {
	TotalBytes     int64  `json:"totalBytes"`
	CleanableBytes int64  `json:"cleanableBytes"`
	FileCount      int    `json:"fileCount"`
	ProtectedCount int    `json:"protectedCount"`
	FreedBytes     int64  `json:"freedBytes"`
	SkippedCount   int    `json:"skippedCount"`
	Message        string `json:"message"`
}

// Only the Windows implementation supports handle-relative tree operations.
// The updater's private cache uses its own lock and identity checks.
var visitCacheTree func(string, bool, *cacheInfo) (bool, error)
var legacyTempDir = os.TempDir

func legacyCachePath() string {
	dir := legacyTempDir()
	if !filepath.IsAbs(dir) {
		return ""
	}
	return filepath.Join(dir, "landremote-update")
}

func collectLegacyCache() {
	if path := legacyCachePath(); visitCacheTree != nil && path != "" {
		_, _ = visitCacheTree(path, true, &cacheInfo{})
	}
}

func cacheSize(bytes int64) string {
	size := float64(bytes)
	unit := 0
	units := []string{"B", "KB", "MB", "GB", "TB"}
	for size >= 1024 && unit < len(units)-1 {
		size /= 1024
		unit++
	}
	if unit == 0 {
		return fmt.Sprintf("%d B", bytes)
	}
	return fmt.Sprintf("%.1f %s", size, units[unit])
}

func (u *appUpdater) scanCache(ctx context.Context, clear bool) cacheInfo {
	var info cacheInfo
	u.mu.Lock()
	cache, ready := u.cache, ""
	if u.status.State == "ready" {
		ready = u.status.ReleaseID
	}
	u.mu.Unlock()
	root, err := defaultCacheRoot()
	if cache != nil {
		root = cache.root
		cache.scanEntries(ctx, ready, clear, &info)
	} else if err == nil {
		info.SkippedCount++
	}
	if visitCacheTree != nil {
		paths := []string{legacyCachePath()}
		if root != "" {
			paths = append(paths, filepath.Join(filepath.Dir(root), "cache"))
		}
		for _, path := range paths {
			if path == "" || ctx.Err() != nil {
				info.SkippedCount++
				continue
			}
			if partial, err := visitCacheTree(path, clear, &info); err != nil || partial {
				info.SkippedCount++
			}
		}
	}
	return info
}

func (b *desktopBridge) handleCache(ctx context.Context, clear bool) desktopReply {
	if b.updater == nil {
		b.updater = newAppUpdater(ctx, b.dir)
	}
	if clear && b.updater.Active() {
		return idleDesktopReply("busy", "更新正在进行，请稍后再清理缓存。")
	}
	info := b.updater.scanCache(ctx, clear)
	if clear {
		before := info
		info = b.updater.scanCache(ctx, false)
		info.FreedBytes = before.FreedBytes
		info.SkippedCount = max(before.SkippedCount, info.SkippedCount)
		info.Message = "暂无可清理缓存"
		if info.FreedBytes > 0 {
			info.Message = "已清理 " + cacheSize(info.FreedBytes) + " 缓存"
		}
		if info.ProtectedCount > 0 {
			info.Message += fmt.Sprintf("，保留 %d 个受保护的更新包", info.ProtectedCount)
		}
	}
	if info.SkippedCount > 0 {
		if info.Message != "" {
			info.Message += "，"
		}
		info.Message += fmt.Sprintf("跳过 %d 个无法安全访问的项目", info.SkippedCount)
	}
	reply := idleDesktopReply("ok", info.Message)
	reply.CacheInfo = &info
	return reply
}
