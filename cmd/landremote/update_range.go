package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	errRangeFallback  = errors.New("服务器不再支持分段下载")
	errRangeInvalid   = errors.New("安装包分段数据无效，已中止更新")
	probeRangePattern = regexp.MustCompile(`^bytes ([0-9]+)-([0-9]+)/([0-9]+)$`)
)

func identityResponse(res *http.Response) bool {
	encodings := res.Header.Values("Content-Encoding")
	if res.Uncompressed || len(encodings) > 1 || (len(encodings) == 1 && encodings[0] != "" && !strings.EqualFold(encodings[0], "identity")) {
		return false
	}
	for _, value := range res.Header.Values("Content-Type") {
		media, _, _ := strings.Cut(value, ";")
		if strings.EqualFold(strings.TrimSpace(media), "multipart/byteranges") {
			return false
		}
	}
	return true
}

func strongETag(h http.Header) string {
	tag := h.Get("ETag")
	if len(h.Values("ETag")) != 1 || len(tag) < 2 || tag[0] != '"' || tag[len(tag)-1] != '"' {
		return ""
	}
	for i := 1; i < len(tag)-1; i++ {
		if tag[i] < 0x21 || tag[i] == '"' || tag[i] == 0x7f {
			return ""
		}
	}
	return tag
}

type installerProbe struct {
	size   int64
	target updateRequest
	etag   string
	stream *http.Response // owned by the caller if the server ignored Range
}

func (u *appUpdater) probeInstaller(ctx context.Context, source updateRequest, size int64) (installerProbe, error) {
	probe := installerProbe{size: size}
	source.byteRange = "bytes=0-0"
	res, err := u.fetchWithRetry(ctx, source)
	if err != nil {
		return probe, err
	}
	if res.StatusCode == http.StatusOK {
		probe.stream = res.Response
		return probe, nil
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusRequestedRangeNotSatisfiable:
		// A 416 may still advertise the length of the selected representation.
		if value, ok := strings.CutPrefix(res.Header.Get("Content-Range"), "bytes */"); ok && size > 0 {
			if total, err := strconv.ParseInt(value, 10, 64); err == nil && total != size {
				return probe, errors.New(hashFailure)
			}
		}
		return probe, nil
	case http.StatusPartialContent:
	default:
		return probe, updateHTTPError(res.Response)
	}
	values := res.Header.Values("Content-Range")
	if len(values) != 1 {
		return probe, nil
	}
	fields := probeRangePattern.FindStringSubmatch(values[0])
	if fields == nil {
		return probe, nil
	}
	total, err := strconv.ParseInt(fields[3], 10, 64)
	if err != nil || total <= 0 || total > maxInstallerSize || (size > 0 && size != total) {
		return probe, errors.New(hashFailure)
	}
	probe.size = total
	if fields[1] != "0" || fields[2] != "0" {
		return probe, nil
	}
	if !identityResponse(res.Response) || res.ContentLength > 1 {
		return probe, errRangeInvalid
	}
	data, err := readUpdateData(res.Body, 1)
	if err != nil {
		return probe, err
	}
	if len(data) != 1 {
		return probe, errRangeInvalid
	}
	probe.target, probe.etag = res.target, strongETag(res.Header)
	return probe, nil
}

// The route and its revision are local to a single installer. Workers that
// got a 403 on an older revision reuse the refresh even if the URL is identical.
type rangeCoordinator struct {
	u       *appUpdater
	reprobe func() (installerProbe, error)
	size    int64
	etag    string

	mu          sync.Mutex
	target      updateRequest
	revision    int
	refreshErr  error
	stream      *http.Response
	pausedUntil time.Time
}

func (c *rangeCoordinator) route(ctx context.Context) (updateRequest, int, error) {
	for {
		c.mu.Lock()
		delay := time.Until(c.pausedUntil)
		target, rev, err := c.target, c.revision, c.refreshErr
		c.mu.Unlock()
		if delay <= 0 || err != nil {
			return target, rev, err
		}
		if err := waitUpdateRetry(ctx, delay); err != nil {
			return updateRequest{}, 0, err
		}
	}
}

func (c *rangeCoordinator) pause(retryAfter string) {
	delay := updateRetryAfter(retryAfter)
	if delay == 0 {
		delay = time.Second
	}
	until := time.Now().Add(delay)
	c.mu.Lock()
	if until.After(c.pausedUntil) {
		c.pausedUntil = until
	}
	c.mu.Unlock()
}

func (c *rangeCoordinator) refresh(ctx context.Context, revision int, expired error) error {
	if _, _, err := c.route(ctx); err != nil {
		return err
	}
	// Serialize only route changes. No updater lock is held during the probe.
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.refreshErr != nil || c.revision != revision {
		return c.refreshErr
	}
	if c.revision >= 2 {
		return expired
	}
	probe, err := c.reprobe()
	c.stream = probe.stream
	if err == nil && (probe.target.raw == "" || (c.etag != "" && probe.etag != c.etag)) {
		err = errRangeFallback
	}
	c.refreshErr = err
	c.revision++
	c.target = probe.target
	return err
}

type installerSegment struct {
	start, end int64 // inclusive
	written    int64 // high-water mark across attempts, owned by one worker
	complete   bool
}

func (u *appUpdater) downloadRanges(ctx context.Context, source updateRequest, probe installerProbe, f *os.File, gen uint64) error {
	if f.Truncate(probe.size) != nil {
		return errUpdateWrite
	}
	opts := u.downloadOptions
	count := int((probe.size-1)/opts.segmentSize + 1)
	segments := make([]installerSegment, count)
	jobs := make(chan *installerSegment, count)
	for i := range segments {
		start := int64(i) * opts.segmentSize
		segments[i] = installerSegment{start: start, end: min(start+opts.segmentSize, probe.size) - 1}
		jobs <- &segments[i]
	}
	close(jobs)
	work, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	// Cancel a stalled refresh with its workers. Once the probe has returned,
	// keep a full 200 response alive for the single-stream fallback.
	refreshCtx, cancelRefresh := context.WithCancel(ctx)
	defer cancelRefresh()
	c := rangeCoordinator{u: u, target: probe.target, size: probe.size, etag: probe.etag}
	c.reprobe = func() (installerProbe, error) {
		stop := context.AfterFunc(work, cancelRefresh)
		defer stop()
		return u.probeInstaller(refreshCtx, source, probe.size)
	}
	workers := min(opts.workers, count)
	var p downloadProgress
	stop := p.track(u, gen, "parallel", probe.size, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			defer p.active.Add(-1)
			buf := make([]byte, 64<<10)
			for segment := range jobs {
				if work.Err() != nil {
					return
				}
				if err := c.downloadSegment(work, segment, f, buf, &p); err != nil {
					cancel(err)
					return
				}
				segment.complete = true
			}
		})
	}
	wg.Wait()
	stop()
	if err := context.Cause(work); err != nil {
		if ctx.Err() == nil && errors.Is(err, errRangeFallback) {
			// WriteAt never moved the file offset. Discard all previous data.
			if f.Truncate(0) == nil {
				probe.stream = c.stream
				return u.downloadStream(ctx, source, probe, f, gen)
			}
			err = errUpdateWrite
		}
		if c.stream != nil {
			c.stream.Body.Close()
		}
		if ctx.Err() != nil {
			return updateNetworkError(ctx.Err())
		}
		return err
	}
	for _, s := range segments {
		if !s.complete || s.written != s.end-s.start+1 {
			return errRangeInvalid
		}
	}
	return nil
}

func (c *rangeCoordinator) downloadSegment(ctx context.Context, s *installerSegment, f *os.File, buf []byte, p *downloadProgress) error {
	retries := 0
	for {
		request, revision, err := c.route(ctx)
		if err != nil {
			return err
		}
		request.byteRange = fmt.Sprintf("bytes=%d-%d", s.start, s.end)
		request.ifRange = c.etag
		res, transient, err := c.u.requestOnce(ctx, request)
		if err == nil {
			switch res.StatusCode {
			case http.StatusPartialContent:
				transient, err = c.writeSegment(ctx, res.Response, s, f, buf, p)
			case http.StatusOK:
				err = errRangeFallback
			case http.StatusTooManyRequests:
				c.pause(res.Header.Get("Retry-After"))
				transient, err = true, updateHTTPError(res.Response)
			case http.StatusUnauthorized, http.StatusForbidden:
				err = updateHTTPError(res.Response)
				if !res.atAPI {
					res.Body.Close()
					if err := c.refresh(ctx, revision, err); err != nil {
						return err
					}
					continue
				}
			default:
				transient = res.StatusCode >= 500 && res.StatusCode < 600
				err = updateHTTPError(res.Response)
			}
			res.Body.Close()
		}
		if !transient || retries >= 3 {
			return err
		}
		if err := waitUpdateRetry(ctx, 100*time.Millisecond<<retries); err != nil {
			return err
		}
		retries++
	}
}

func (c *rangeCoordinator) writeSegment(ctx context.Context, res *http.Response, s *installerSegment, f *os.File, buf []byte, p *downloadProgress) (bool, error) {
	length := s.end - s.start + 1
	want := fmt.Sprintf("bytes %d-%d/%d", s.start, s.end, c.size)
	if len(res.Header.Values("Content-Range")) != 1 || res.Header.Get("Content-Range") != want ||
		!identityResponse(res) || res.ContentLength > length ||
		(c.etag != "" && res.Header.Get("ETag") != "" && strongETag(res.Header) != c.etag) {
		return false, errRangeInvalid
	}
	if res.ContentLength > 0 && res.ContentLength < length {
		return true, updateNetworkError(io.ErrUnexpectedEOF)
	}
	var offset int64
	for ctx.Err() == nil {
		n, err := res.Body.Read(buf)
		if n > 0 {
			if offset+int64(n) > length {
				return false, errRangeInvalid
			}
			if _, writeErr := f.WriteAt(buf[:n], s.start+offset); writeErr != nil {
				return false, errUpdateWrite
			}
			offset += int64(n)
			if offset > s.written {
				p.written.Add(offset - s.written)
				s.written = offset
			}
		}
		if err == io.EOF {
			if offset == length {
				return false, nil
			}
			err = io.ErrUnexpectedEOF
		}
		if err != nil {
			safe, transient := classifyUpdateNetworkError(err)
			return transient, safe
		}
	}
	return false, updateNetworkError(ctx.Err())
}
