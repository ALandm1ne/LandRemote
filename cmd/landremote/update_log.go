package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

const maxUpdateLog = 256 << 10

// No free-form error text, request IDs, URLs, paths or release metadata.
type updateLogEntry struct {
	UTC               string       `json:"utc"`
	Operation         string       `json:"operation"`
	Origin            updateOrigin `json:"origin"`
	Source            string       `json:"source"`
	Stage             string       `json:"stage"`
	FailureKind       string       `json:"failureKind,omitempty"`
	HTTPStatus        int          `json:"httpStatus,omitempty"`
	RetryDelaySeconds int64        `json:"retryDelaySeconds,omitempty"`
	DurationMs        int64        `json:"durationMs"`
}

// Called with u.mu held. A bounded queue drops events if the disk is slow.
// The writer never holds the operation mutex during filesystem calls.
func (u *appUpdater) logUpdate(op *updateOperation, source, stage string, err error) {
	if u.cache == nil || u.closed || len(u.logQueue) >= 16 {
		return
	}
	switch op.Kind {
	case "check", "download", "restore", "install", "verify-install", "probe":
	default:
		return
	}
	switch op.Origin {
	case originManual, originRecovery, originAutomatic:
	default:
		return
	}
	if source != "mirror" && source != "github" {
		source = "unknown"
	}
	var failure *updateFailure
	event := updateLogEntry{UTC: time.Now().UTC().Format(time.RFC3339), Operation: op.Kind, Origin: op.Origin,
		Source: source, DurationMs: time.Since(op.started).Milliseconds()}
	switch {
	case errors.As(err, &failure):
		switch failure.Kind {
		case "auth", "not-found", "http", "rate-limit", "server", "cancelled", "timeout", "redirect", "network", "invalid", "integrity", "cache":
			event.FailureKind = failure.Kind
		default:
			event.FailureKind = "unknown"
		}
		if failure.Stage != "" {
			stage = failure.Stage
		}
		event.HTTPStatus = failure.HTTPStatus
		if delay := time.Until(failure.RetryAt); delay > 0 {
			event.RetryDelaySeconds = int64((delay-1)/time.Second + 1)
		}
	case errors.Is(err, errInstallerHash), errors.Is(err, errUpdateSignature), errors.Is(err, errUpdateConflict):
		event.FailureKind = "integrity"
	case errors.Is(err, errUpdateWrite), errors.Is(err, errCacheBudget), errors.Is(err, errCacheUnavailable):
		event.FailureKind = "cache"
	case err != nil:
		event.FailureKind = "invalid"
	}
	switch stage {
	case "check", "restore", "transfer", "download", "metadata", "checksums", "manifest", "range", "signature", "installer", "probe", "install", "verify-install":
		event.Stage = stage
	default:
		event.Stage = "unknown"
	}
	u.logQueue = append(u.logQueue, event)
	if len(u.logQueue) != 1 {
		return
	}
	u.workers.Go(func() {
		for {
			u.mu.Lock()
			item := u.logQueue[0]
			u.mu.Unlock()
			u.cache.writeLog(item)
			u.mu.Lock()
			u.logQueue = u.logQueue[1:]
			empty := len(u.logQueue) == 0
			u.mu.Unlock()
			if empty {
				return
			}
		}
	})
}

func (c *updateCache) writeLog(entry updateLogEntry) {
	data, err := json.Marshal(entry)
	if err != nil || len(data) >= maxUpdateLog {
		return
	}
	data = append(data, '\n')
	release, err := c.tryLock(1, true)
	if err != nil {
		return
	}
	defer release()
	path := filepath.Join(c.root, "update.log")
	const flags = os.O_APPEND | os.O_CREATE | os.O_WRONLY
	f, err := cacheFile(path, flags)
	if err != nil {
		return
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return
	}
	if info.Size()+int64(len(data)) > maxUpdateLog {
		id, err := cacheObjectID(f, false)
		f.Close()
		if err != nil {
			return
		}
		prev := path + ".1"
		if old, err := cacheFile(prev, os.O_RDONLY); err == nil {
			previous, err := cacheObjectID(old, false)
			old.Close()
			if err != nil || removeCacheObject(prev, previous, false) != nil {
				return
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return
		}
		if cacheRenameExclusive(path, prev, id, false) != nil {
			return
		}
		f, err = cacheFile(path, flags|os.O_EXCL)
		if err != nil {
			return
		}
	}
	defer f.Close()
	_, _ = f.Write(data)
}
