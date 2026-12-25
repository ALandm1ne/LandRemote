package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type updateProxyFunc func(*http.Request) (*url.URL, error)

func updateProxyWithFallback(environment, system updateProxyFunc) updateProxyFunc {
	return func(req *http.Request) (*url.URL, error) {
		if proxy, err := environment(req); proxy != nil || err != nil {
			return proxy, err
		}
		return system(req)
	}
}

func newUpdateHTTPClient() *http.Client {
	return newUpdateClient(updateProxyWithFallback(http.ProxyFromEnvironment, systemUpdateProxy))
}

func newMirrorUpdateHTTPClient() *http.Client {
	return newUpdateClient(nil)
}

func newUpdateClient(proxy updateProxyFunc) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSHandshakeTimeout = 15 * time.Second
	transport.ResponseHeaderTimeout = 20 * time.Second
	transport.Proxy = proxy
	return &http.Client{Transport: transport}
}

func secureUpdateURL(v *url.URL) bool {
	return v != nil && v.Scheme == "https" && v.Hostname() != "" && v.User == nil
}

func approvedUpdateURL(v, base *url.URL) bool {
	if !secureUpdateURL(v) {
		return false
	}
	if strings.EqualFold(v.Host, base.Host) {
		return true
	}
	switch strings.ToLower(v.Host) {
	case "api.github.com", "github.com", "objects.githubusercontent.com", "release-assets.githubusercontent.com", "codeload.github.com":
		return true
	}
	return false
}

var errUpdateRedirect = errors.New("更新重定向无效")

func updateNetworkError(err error) error {
	safe, _ := classifyUpdateNetworkError(err)
	return safe
}

func classifyUpdateNetworkError(err error) (safe error, transient bool) {
	var ne net.Error
	switch {
	case errors.Is(err, errUpdateRedirect):
		return errUpdateRedirect, false
	case errors.Is(err, context.Canceled):
		return errors.New("更新操作已取消"), false
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) || errors.As(err, &ne) && ne.Timeout():
		return errors.New("更新请求超时，请重试"), true
	case errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.Errno(10054)) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF):
		return errors.New("更新连接被重置，请重试"), true
	default:
		return errors.New("无法连接更新服务器"), false
	}
}

func updateRetryAfter(value string) time.Duration {
	if seconds, err := strconv.ParseUint(value, 10, 32); err == nil {
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		return max(0, time.Until(at))
	}
	return 0
}

func updateHTTPError(res *http.Response) error {
	return updateSourceHTTPError(res, false)
}

func updateSourceHTTPError(res *http.Response, mirror bool) error {
	code := res.StatusCode
	retry := res.Header.Get("Retry-After")
	if mirror {
		switch {
		case code == 429:
			if delay := updateRetryAfter(retry); delay > 0 {
				seconds := (delay-1)/time.Second + 1
				return fmt.Errorf("镜像更新源请求受限（HTTP %d），请在 %d 秒后重试", code, seconds)
			}
			return fmt.Errorf("镜像更新源请求受限（HTTP %d），请稍后重试", code)
		case code >= 500 && code < 600:
			return fmt.Errorf("镜像更新源暂不可用（HTTP %d），请稍后重试", code)
		default:
			return fmt.Errorf("镜像更新源请求失败（HTTP %d）", code)
		}
	}
	switch {
	case code == 401:
		return errors.New("GitHub 访问令牌无效或已过期（HTTP 401）")
	case code == 429 || code == 403 && (res.Header.Get("X-RateLimit-Remaining") == "0" || retry != ""):
		if delay := updateRetryAfter(retry); delay > 0 {
			seconds := (delay-1)/time.Second + 1
			return fmt.Errorf("GitHub 请求受限（HTTP %d），请在 %d 秒后重试", code, seconds)
		}
		return fmt.Errorf("GitHub 请求受限（HTTP %d），请稍后重试", code)
	case code == 403:
		return errors.New("GitHub 访问权限不足（HTTP 403）")
	case code == 404:
		return errors.New("未找到仓库、发布版本或资源，请检查访问权限（HTTP 404）")
	case code >= 500 && code < 600:
		return fmt.Errorf("GitHub 服务暂不可用（HTTP %d），请稍后重试", code)
	default:
		return fmt.Errorf("更新请求失败（HTTP %d）", code)
	}
}

type updateRequest struct {
	raw, accept, token  string
	byteRange, ifRange  string
	mirrorHost          string
	mirrorAsset         bool
	containsMirrorToken func(string) bool
}

func mirrorRequest(cfg updateConfig, raw, accept string, asset bool) updateRequest {
	target := updateRequest{raw: raw, accept: accept, mirrorAsset: asset}
	if base, err := url.Parse(cfg.effectiveMirrorURL()); err == nil && secureUpdateURL(base) {
		target.mirrorHost = base.Host
	}
	if token := cfg.Token; token != "" {
		// The secret is only used to reject accidental reflection by the mirror.
		target.containsMirrorToken = func(value string) bool { return mirrorValueContainsToken(value, token) }
	}
	return target
}

func mirrorValueContainsToken(value, token string) bool {
	if token == "" {
		return false
	}
	decoded, err := url.PathUnescape(value)
	return strings.Contains(value, token) || err == nil && strings.Contains(decoded, token)
}

func (target updateRequest) approvedMirrorURL(u *url.URL) bool {
	return target.mirrorHost != "" && secureUpdateURL(u) && strings.EqualFold(u.Host, target.mirrorHost) &&
		(!target.mirrorAsset || strings.HasPrefix(u.EscapedPath(), "/releases/") &&
			strings.HasPrefix(u.Path, "/releases/") && cleanUpdatePath(u.Path)) &&
		(target.containsMirrorToken == nil || !target.containsMirrorToken(u.String()))
}

// target is the last approved URL. Only a direct, unredirected API request
// may carry its token into a new request for another part of the installer.
type updateResponse struct {
	*http.Response
	target updateRequest
	atAPI  bool
}

func (u *appUpdater) assetRequest(cfg updateConfig, a releaseAsset) updateRequest {
	raw := a.URL
	if cfg.effectiveSource() == "mirror" {
		if a.BrowserURL != "" {
			raw = a.BrowserURL
		}
		return mirrorRequest(cfg, raw, "application/octet-stream", true)
	}
	if a.ID > 0 {
		raw = fmt.Sprintf("%s/repos/%s/releases/assets/%d", u.apiBase, cfg.effectiveRepo(), a.ID)
	} else if cfg.Token == "" && a.BrowserURL != "" {
		raw = a.BrowserURL
	}
	return updateRequest{raw: raw, accept: "application/octet-stream", token: cfg.Token}
}

func (u *appUpdater) asset(ctx context.Context, cfg updateConfig, a releaseAsset) (*http.Response, error) {
	return u.fetch(ctx, u.assetRequest(cfg, a))
}

func (u *appUpdater) get(ctx context.Context, raw, accept, token string) (*http.Response, error) {
	return u.fetch(ctx, updateRequest{raw: raw, accept: accept, token: token})
}

// Ordinary GETs (including the checksum and a full installer fallback)
// must never accept a partial representation.
func (u *appUpdater) fetch(ctx context.Context, request updateRequest) (*http.Response, error) {
	res, err := u.fetchWithRetry(ctx, request)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		mirror := request.mirrorHost != "" || request.mirrorAsset
		return nil, updateSourceHTTPError(res.Response, mirror)
	}
	return res.Response, nil
}

// Metadata and the initial probe retry only before handing off the body.
// Workers use requestOnce so a failed body and failed headers share a budget.
func (u *appUpdater) fetchWithRetry(ctx context.Context, request updateRequest) (*updateResponse, error) {
	mirror := request.mirrorHost != "" || request.mirrorAsset
	for attempt := 0; ; attempt++ {
		res, transient, err := u.requestOnce(ctx, request)
		backoff := 250 * time.Millisecond
		if err == nil {
			if res.StatusCode < 500 || res.StatusCode >= 600 {
				return res, nil
			}
			res.Body.Close()
			err, transient = updateSourceHTTPError(res.Response, mirror), true
			backoff = 100 * time.Millisecond
		}
		if !transient || attempt >= 2 {
			return nil, err
		}
		if err := waitUpdateRetry(ctx, backoff<<attempt); err != nil {
			return nil, err
		}
	}
}

func waitUpdateRetry(ctx context.Context, delay time.Duration) error {
	select {
	case <-ctx.Done():
		return updateNetworkError(ctx.Err())
	case <-time.After(delay):
		return nil
	}
}

// Cancel just this attempt if headers or a body read stalls. Stop the
// timer between reads so time spent writing to disk is not a network timeout.
type updateBody struct {
	io.ReadCloser
	cancel  context.CancelFunc
	timer   *time.Timer
	timeout time.Duration
}

func (b *updateBody) Read(p []byte) (int, error) {
	b.timer.Reset(b.timeout)
	n, err := b.ReadCloser.Read(p)
	if !b.timer.Stop() {
		return n, context.DeadlineExceeded
	}
	return n, err
}

func (b *updateBody) Close() error {
	b.cancel()
	return b.ReadCloser.Close()
}

// Never expose raw transport errors, signed URLs or response bodies to the GUI.
func (u *appUpdater) requestOnce(ctx context.Context, target updateRequest) (*updateResponse, bool, error) {
	if ctx.Err() != nil {
		return nil, false, updateNetworkError(ctx.Err())
	}
	mirror := target.mirrorHost != "" || target.mirrorAsset
	if mirror && target.token != "" {
		return nil, false, errors.New("镜像更新源不接受访问令牌")
	}
	var base *url.URL
	approved := target.approvedMirrorURL
	client := *u.client
	if mirror {
		client = *u.mirrorClient
		client.Jar = nil
	} else {
		var err error
		base, err = url.Parse(u.apiBase)
		if err != nil || !secureUpdateURL(base) {
			return nil, false, errors.New("更新服务地址无效")
		}
		approved = func(u *url.URL) bool { return approvedUpdateURL(u, base) }
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.raw, nil)
	if err != nil || !approved(req.URL) {
		return nil, false, errors.New("更新资源地址无效")
	}
	atAPI := !mirror && strings.EqualFold(req.URL.Host, base.Host)
	req.Header.Set("Accept", target.accept)
	req.Header.Set("User-Agent", "LandRemote/"+currentAppVersion())
	if !mirror {
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	}
	if target.accept == "application/octet-stream" {
		req.Header.Set("Accept-Encoding", "identity")
	}
	if target.byteRange != "" {
		req.Header.Set("Range", target.byteRange)
		// If-Range normally reflects the server's ETag back verbatim.
		if target.ifRange != "" && (target.containsMirrorToken == nil || !target.containsMirrorToken(target.ifRange)) {
			req.Header.Set("If-Range", target.ifRange)
		}
	}
	if target.token != "" {
		if !atAPI {
			return nil, false, errors.New("更新资源地址无效")
		}
		req.Header.Set("Authorization", "Bearer "+target.token)
	}
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if !approved(next.URL) || len(via) >= 10 {
			return errUpdateRedirect
		}
		next.Header.Del("Referer")
		atAPI = !mirror && strings.EqualFold(next.URL.Host, base.Host)
		if mirror {
			next.Header.Del("X-GitHub-Api-Version")
		}
		if !atAPI || via[len(via)-1].Header.Get("Authorization") == "" {
			next.Header.Del("Authorization")
		}
		target.raw, target.token = next.URL.String(), ""
		return nil
	}
	attempt, cancel := context.WithCancel(ctx)
	timeout := u.downloadOptions.readTimeout
	timer := time.AfterFunc(timeout, cancel)
	res, err := client.Do(req.WithContext(attempt))
	if !timer.Stop() {
		if err == nil {
			res.Body.Close()
		}
		err = context.DeadlineExceeded
	}
	if err != nil {
		cancel()
		if ctx.Err() != nil {
			return nil, false, updateNetworkError(ctx.Err())
		}
		safe, transient := classifyUpdateNetworkError(err)
		return nil, transient, safe
	}
	// Only usable mirror responses reach the shared Range code. In particular,
	// 401/403 are mirror errors and do not trigger GitHub asset route refresh.
	if mirror && res.StatusCode != http.StatusOK &&
		(res.StatusCode != http.StatusPartialContent || target.byteRange == "") &&
		(res.StatusCode != http.StatusRequestedRangeNotSatisfiable || target.byteRange != "bytes=0-0") {
		res.Body.Close()
		cancel()
		return nil, res.StatusCode >= 500 && res.StatusCode < 600, updateSourceHTTPError(res, true)
	}
	res.Body = &updateBody{ReadCloser: res.Body, cancel: cancel, timer: timer, timeout: timeout}
	return &updateResponse{Response: res, target: target, atAPI: atAPI}, false, nil
}
