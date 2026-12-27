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
	"sync"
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

func newMirrorUpdateHTTPClient() *http.Client { return newUpdateClient(nil) }

func newUpdateClient(proxy updateProxyFunc) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSHandshakeTimeout = 15 * time.Second
	transport.ResponseHeaderTimeout = 20 * time.Second
	transport.Proxy = proxy
	transport.DialContext = guardUpdateDial(transport.DialContext)
	return &http.Client{Transport: transport}
}

// Transport can detach a queued dial with context.WithoutCancel. Values
// survive that operation. Carry both the original attempt and the updater
// lifetime to the last boundary before opening a socket.
type updateDialKey struct{}
type updateDialLifetime struct{ attempt, updater context.Context }
type updateDialFunc func(context.Context, string, string) (net.Conn, error)

func guardUpdateDial(dial updateDialFunc) updateDialFunc {
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		life, ok := ctx.Value(updateDialKey{}).(updateDialLifetime)
		if !ok {
			return dial(ctx, network, address)
		}
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		stopAttempt := context.AfterFunc(life.attempt, cancel)
		stopUpdater := context.AfterFunc(life.updater, cancel)
		defer stopAttempt()
		defer stopUpdater()
		if ctx.Err() != nil || life.attempt.Err() != nil || life.updater.Err() != nil {
			return nil, context.Canceled
		}
		return dial(ctx, network, address)
	}
}

type updateRouteKind int

const (
	routeMirrorMetadata updateRouteKind = iota + 1
	routeMirrorAsset
	routeGitHubAPI
	routeGitHubPublicAsset
)

type updateRequest struct {
	route               updateRouteKind
	method, stage       string
	raw, accept, token  string
	byteRange, ifRange  string
	mirrorHost          string
	officialMirror      bool
	redirected, probe   bool
	containsMirrorToken func(string) bool
}

func (r updateRequest) mirror() bool {
	return r.route == routeMirrorAsset || r.route == routeMirrorMetadata
}

func (r updateRequest) source() string {
	switch r.route {
	case routeMirrorAsset, routeMirrorMetadata:
		return "mirror"
	case routeGitHubAPI, routeGitHubPublicAsset:
		return "github"
	}
	return ""
}

func mirrorRequest(cfg updateConfig, raw, accept string, asset bool) updateRequest {
	target := updateRequest{route: routeMirrorMetadata, method: http.MethodGet, stage: "metadata", raw: raw, accept: accept}
	if asset {
		target.route, target.stage = routeMirrorAsset, "asset"
	}
	if base, err := url.Parse(cfg.effectiveMirrorURL()); err == nil && secureUpdateURL(base) {
		target.mirrorHost = base.Host
		target.officialMirror = officialMirror(cfg.effectiveMirrorURL())
	}
	if token := cfg.Token; token != "" {
		// Only reject accidental reflection. This credential is never a header.
		target.containsMirrorToken = func(value string) bool { return mirrorValueContainsToken(value, token) }
	}
	return target
}

func publicAssetRequest(raw string) updateRequest {
	return updateRequest{route: routeGitHubPublicAsset, method: http.MethodGet, stage: "installer", raw: raw, accept: "application/octet-stream"}
}

func mirrorValueContainsToken(value, token string) bool {
	if token == "" {
		return false
	}
	decoded, err := url.PathUnescape(value)
	return strings.Contains(value, token) || err == nil && strings.Contains(decoded, token)
}

func secureUpdateURL(v *url.URL) bool {
	return v != nil && v.Scheme == "https" && v.Hostname() != "" && v.User == nil && v.Opaque == "" && v.Fragment == "" && safeUpdatePath(v)
}

func safeUpdatePath(v *url.URL) bool {
	if strings.ContainsAny(v.Path, "\\%") || strings.Contains(strings.ToLower(v.EscapedPath()), "%2f") || strings.Contains(v.RawQuery, "\\") ||
		v.Path == "." || v.Path == ".." || strings.HasPrefix(v.Path, "../") {
		return false
	}
	return v.Path == "" || cleanUpdatePath(v.Path)
}

func validUpdateLocation(location string) bool {
	// Inspect the original path before net/http normalizes dot segments.
	v, err := url.Parse(location)
	return err == nil && !strings.ContainsAny(location, "#\\") && v.User == nil && safeUpdatePath(v)
}

func (r updateRequest) approved(v, base *url.URL) bool {
	if !secureUpdateURL(v) {
		return false
	}
	host := strings.ToLower(v.Host)
	switch r.route {
	case routeMirrorMetadata, routeMirrorAsset:
		sameHost := strings.EqualFold(v.Host, r.mirrorHost)
		if r.officialMirror {
			sameHost = endpointKey(v) == endpointKey(&url.URL{Host: r.mirrorHost})
		}
		return r.mirrorHost != "" && sameHost &&
			(r.route != routeMirrorAsset || strings.HasPrefix(v.EscapedPath(), "/releases/") && strings.HasPrefix(v.Path, "/releases/")) &&
			(r.containsMirrorToken == nil || !r.containsMirrorToken(v.String()))
	case routeGitHubPublicAsset:
		if r.redirected {
			return host == "release-assets.githubusercontent.com" || host == "objects.githubusercontent.com"
		}
		parts := strings.Split(v.Path, "/")
		return host == "github.com" && len(parts) == 7 && v.String() == publicAssetURL(parts[5], parts[6])
	case routeGitHubAPI:
		if base == nil || !secureUpdateURL(base) {
			return false
		}
		if strings.EqualFold(v.Host, base.Host) {
			return true
		}
		if r.redirected {
			switch host {
			case "api.github.com", "github.com", "objects.githubusercontent.com", "release-assets.githubusercontent.com", "codeload.github.com":
				return true
			}
		}
	}
	return false
}

func (u *appUpdater) assetRequest(cfg updateConfig, a releaseAsset) updateRequest {
	raw := a.URL
	var target updateRequest
	switch cfg.effectiveSource() {
	case "mirror":
		if a.BrowserURL != "" {
			raw = a.BrowserURL
		}
		target = mirrorRequest(cfg, raw, "application/octet-stream", true)
	case "github":
		if a.ID > 0 {
			raw = fmt.Sprintf("%s/repos/%s/releases/assets/%d", u.apiBase, cfg.effectiveRepo(), a.ID)
		} else if cfg.Token == "" && a.BrowserURL != "" {
			// Only a URL at our configured API origin passes initial validation.
			raw = a.BrowserURL
		}
		target = updateRequest{route: routeGitHubAPI, method: http.MethodGet, raw: raw, accept: "application/octet-stream", token: cfg.Token}
	default:
		return updateRequest{}
	}
	switch a.Name {
	case "SHA256SUMS.txt":
		target.stage = "manifest"
	case "SHA256SUMS.txt.sig":
		target.stage = "signature"
	default:
		target.stage = "installer"
	}
	return target
}

func (u *appUpdater) asset(ctx context.Context, cfg updateConfig, a releaseAsset) (*http.Response, error) {
	return u.fetch(ctx, u.assetRequest(cfg, a))
}

func (u *appUpdater) get(ctx context.Context, raw, accept, token string) (*http.Response, error) {
	return u.fetch(ctx, updateRequest{route: routeGitHubAPI, method: http.MethodGet, stage: "metadata", raw: raw, accept: accept, token: token})
}

var errUpdateRedirect = errors.New("更新重定向无效")

type updateFailure struct {
	Kind, Source, Stage string
	HTTPStatus          int
	Retryable, Fallback bool
	RetryAt             time.Time
	cause               error // local, sanitized error only
}

func (f *updateFailure) Error() string { return f.cause.Error() }
func (f *updateFailure) Unwrap() error { return f.cause }

func failureAt(err error, source, stage string) error {
	if err == nil {
		return nil
	}
	var f *updateFailure
	if errors.As(err, &f) {
		copy := *f
		copy.Source, copy.Stage = source, stage
		return &copy
	}
	return &updateFailure{Source: source, Stage: stage, Kind: "invalid", cause: err}
}

func shouldFallback(err error) bool {
	var f *updateFailure
	return errors.As(err, &f) && f.Fallback
}

func installerFailure(err error, source string) error {
	var f *updateFailure
	if errors.As(err, &f) {
		if f.Source != "" && f.Stage != "" {
			return f
		}
		return failureAt(err, source, "installer")
	}
	switch {
	case errors.Is(err, errRangeInvalid):
		return &updateFailure{Kind: "invalid", Stage: "range", Source: source, Fallback: true, cause: err}
	case errors.Is(err, errInstallerHash):
		return &updateFailure{Kind: "integrity", Stage: "installer", Source: source, Fallback: true, cause: err}
	case errors.Is(err, errUpdateWrite):
		return &updateFailure{Kind: "cache", Stage: "installer", Source: source, cause: err}
	default:
		return failureAt(updateNetworkError(err), source, "installer")
	}
}

func updateNetworkError(err error) error {
	safe, _ := classifyUpdateNetworkError(err)
	return safe
}

func classifyUpdateNetworkError(err error) (error, bool) {
	var ne net.Error
	f := &updateFailure{Kind: "network", Fallback: true}
	switch {
	case errors.Is(err, errUpdateRedirect):
		f.Kind, f.cause, f.Fallback = "redirect", errUpdateRedirect, false
	case errors.Is(err, context.Canceled):
		f.Kind, f.cause, f.Fallback = "cancelled", errors.New("更新操作已取消"), false
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) || errors.As(err, &ne) && ne.Timeout():
		f.Kind, f.cause, f.Retryable = "timeout", errors.New("更新请求超时，请重试"), true
	case errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.Errno(10054)) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF):
		f.cause, f.Retryable = errors.New("更新连接被重置，请重试"), true
	default:
		f.cause = errors.New("无法连接更新服务器")
	}
	return f, f.Retryable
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

// Every worker, retry and redirect consults the same endpoint clock. Keep
// independent clocks for the API, a mirror and signed CDN destinations.
type updateCooldown struct {
	until, secondaryUntil time.Time
	secondary             int
}
type updateCooldowns struct {
	mu        sync.Mutex
	endpoints map[string]updateCooldown
}

func endpointKey(v *url.URL) string {
	return strings.TrimSuffix(strings.ToLower(v.Host), ":443")
}

func (c *updateCooldowns) wait(ctx context.Context, v *url.URL) error {
	key := endpointKey(v)
	for {
		c.mu.Lock()
		delay := time.Until(c.endpoints[key].until)
		c.mu.Unlock()
		if delay <= 0 {
			return nil
		}
		if err := waitUpdateRetry(ctx, delay); err != nil {
			return err
		}
	}
}

func (c *updateCooldowns) limit(v *url.URL, delay time.Duration, secondary bool) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.endpoints == nil {
		c.endpoints = make(map[string]updateCooldown)
	}
	key := endpointKey(v)
	state := c.endpoints[key]
	now := time.Now()
	if secondary {
		// Simultaneous 429 responses count as one round, not one per segment.
		if !now.Before(state.secondaryUntil) {
			state.secondary = min(7, state.secondary+1)
		}
		delay = max(delay, time.Minute<<max(0, state.secondary-1))
		state.secondaryUntil = now.Add(delay)
	}
	if until := now.Add(delay); until.After(state.until) {
		state.until = until
	}
	c.endpoints[key] = state
	return state.until
}

func rateResetDelay(h http.Header) time.Duration {
	if h.Get("X-RateLimit-Remaining") == "0" {
		if epoch, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			return max(0, time.Until(time.Unix(epoch, 0)))
		}
	}
	return 0
}

func (c *updateCooldowns) success(v *url.URL, h http.Header) {
	// The last successful API request can also signal exhaustion.
	if delay := rateResetDelay(h); delay > 0 {
		c.limit(v, delay, false)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	key := endpointKey(v)
	if !time.Now().Before(c.endpoints[key].until) {
		delete(c.endpoints, key)
	}
}

func (c *updateCooldowns) httpFailure(target updateRequest, v *url.URL, res *http.Response) *updateFailure {
	code := res.StatusCode
	f := &updateFailure{Kind: "http", Source: target.source(), Stage: target.stage, HTTPStatus: code, Fallback: true}
	retry := res.Header.Get("Retry-After")
	exhausted := res.Header.Get("X-RateLimit-Remaining") == "0"
	delay := max(updateRetryAfter(retry), rateResetDelay(res.Header))
	// Publish header-based limits before touching a potentially slow error
	// body. Other segments may already be waiting to start their next job.
	if code == 429 || code == 403 && (exhausted || retry != "") {
		f.RetryAt = c.limit(v, max(time.Second, delay), !target.mirror() && delay <= 0)
	}
	// GitHub can report secondary limits as a plain 403 with a JSON message.
	// Only inspect a bounded prefix. Never retain it or include it in an error.
	secondary := false
	if target.route == routeGitHubAPI && !target.redirected && !target.probe && (code == 403 || code == 429) &&
		(f.RetryAt.IsZero() || delay > 0) && res.Body != nil {
		data, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		body := strings.ToLower(string(data))
		secondary = strings.Contains(body, "secondary rate limit") || strings.Contains(body, "abuse detection")
	}
	label := "GitHub"
	if target.mirror() {
		label = "镜像更新源"
	}
	switch {
	case !f.RetryAt.IsZero() || secondary:
		f.Kind, f.Retryable = "rate-limit", true
		if secondary {
			f.RetryAt = c.limit(v, delay, true)
		}
		seconds := max(0, (time.Until(f.RetryAt)-1)/time.Second+1)
		f.cause = fmt.Errorf("%s请求受限（HTTP %d），请在 %d 秒后重试", label, code, seconds)
	case code >= 500 && code < 600:
		f.Kind, f.Retryable = "server", true
		if delay := updateRetryAfter(retry); delay > 0 {
			f.RetryAt = c.limit(v, delay, false)
		}
		if !target.mirror() {
			label += " 服务"
		}
		f.cause = fmt.Errorf("%s暂不可用（HTTP %d），请稍后重试", label, code)
	case target.mirror():
		f.cause = fmt.Errorf("镜像更新源请求失败（HTTP %d）", code)
	case code == 401 && target.route == routeGitHubAPI && !target.redirected:
		f.Kind, f.cause = "auth", errors.New("GitHub 访问令牌无效或已过期（HTTP 401）")
	case code == 401 || code == 403:
		f.Kind, f.cause = "auth", fmt.Errorf("GitHub 访问权限不足（HTTP %d）", code)
	case code == 404:
		f.Kind, f.cause = "not-found", errors.New("未找到仓库、发布版本或资源，请检查访问权限（HTTP 404）")
	default:
		f.cause = fmt.Errorf("更新请求失败（HTTP %d）", code)
	}
	return f
}

// target is the last approved URL. A redirect permanently drops API
// credentials, including for all later segments using the same route.
type updateResponse struct {
	*http.Response
	target  updateRequest
	atAPI   bool
	failure *updateFailure
}

// Full representations must never accept a partial response.
func (u *appUpdater) fetch(ctx context.Context, request updateRequest) (*http.Response, error) {
	res, err := u.fetchWithRetry(ctx, request)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, res.failure
	}
	return res.Response, nil
}

// Workers use requestOnce so terminal header and body failures share a
// single retry budget. Probes bypass this loop altogether.
func (u *appUpdater) fetchWithRetry(ctx context.Context, request updateRequest) (*updateResponse, error) {
	for attempt := 0; ; attempt++ {
		res, transient, err := u.requestOnce(ctx, request)
		backoff := 250 * time.Millisecond
		if err == nil {
			if res.StatusCode < 500 || res.StatusCode >= 600 {
				return res, nil
			}
			res.Body.Close()
			err, transient = res.failure, true
			backoff = 100 * time.Millisecond
		}
		if !transient || attempt >= 2 {
			return nil, err
		}
		if err := waitUpdateRetry(ctx, backoff<<attempt); err != nil {
			return nil, failureAt(err, request.source(), request.stage)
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

// Stop the network deadline between reads. Writing to disk is not a
// network timeout.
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

func (u *appUpdater) requestOnce(ctx context.Context, target updateRequest) (*updateResponse, bool, error) {
	invalid := func() (*updateResponse, bool, error) {
		return nil, false, failureAt(errors.New("更新资源地址无效"), target.source(), target.stage)
	}
	if ctx.Err() != nil {
		return nil, false, failureAt(updateNetworkError(ctx.Err()), target.source(), target.stage)
	}
	if u.ctx.Err() != nil {
		return nil, false, failureAt(updateNetworkError(u.ctx.Err()), target.source(), target.stage)
	}
	if target.method != http.MethodGet && target.method != http.MethodHead ||
		target.token != "" && (target.route != routeGitHubAPI || target.redirected || target.probe) ||
		strings.ContainsAny(target.raw, "#\\") {
		return invalid()
	}
	base, _ := url.Parse(u.apiBase)
	req, err := http.NewRequestWithContext(ctx, target.method, target.raw, nil)
	if err != nil || !target.approved(req.URL, base) {
		return invalid()
	}
	client := *u.client
	if target.mirror() {
		client = *u.mirrorClient
	}
	client.Jar = nil
	var teardown func()
	if target.probe {
		teardown = prepareProbeClient(&client)
	}
	if err := u.cooldowns.wait(ctx, req.URL); err != nil {
		if teardown != nil {
			teardown()
		}
		return nil, false, failureAt(err, target.source(), target.stage)
	}
	atAPI := target.route == routeGitHubAPI && strings.EqualFold(req.URL.Host, base.Host)
	req.Header.Set("Accept", target.accept)
	req.Header.Set("User-Agent", "LandRemote/"+currentAppVersion())
	if atAPI {
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	}
	if target.accept == "application/octet-stream" {
		req.Header.Set("Accept-Encoding", "identity")
	}
	if target.byteRange != "" {
		req.Header.Set("Range", target.byteRange)
		if target.ifRange != "" && (target.containsMirrorToken == nil || !target.containsMirrorToken(target.ifRange)) {
			req.Header.Set("If-Range", target.ifRange)
		}
	}
	if target.token != "" {
		req.Header.Set("Authorization", "Bearer "+target.token)
	}

	endpoint := req.URL
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		target.redirected = true
		if len(via) > 10 || next.Response == nil || !validUpdateLocation(next.Response.Header.Get("Location")) || !target.approved(next.URL, base) {
			return errUpdateRedirect
		}
		for _, prior := range via {
			if endpointKey(prior.URL) == endpointKey(next.URL) && prior.URL.RequestURI() == next.URL.RequestURI() {
				return errUpdateRedirect
			}
		}
		for _, h := range []string{"Authorization", "Referer", "Cookie", "Proxy-Authorization", "X-GitHub-Api-Version"} {
			next.Header.Del(h)
		}
		u.cooldowns.success(endpoint, next.Response.Header)
		atAPI = target.route == routeGitHubAPI && strings.EqualFold(next.URL.Host, base.Host)
		target.raw, target.token = next.URL.String(), ""
		endpoint = next.URL
		return u.cooldowns.wait(next.Context(), endpoint)
	}
	attempt, cancel := context.WithCancel(ctx)
	dialCtx := context.WithValue(attempt, updateDialKey{}, updateDialLifetime{attempt, u.ctx})
	timeout := u.downloadOptions.readTimeout
	timer := time.AfterFunc(timeout, cancel)
	res, err := client.Do(req.WithContext(dialCtx))
	if !timer.Stop() {
		if err == nil {
			res.Body.Close()
		}
		err = context.DeadlineExceeded
	}
	closeAttempt := func() {
		cancel()
		if teardown != nil {
			teardown()
		}
	}
	if err != nil {
		closeAttempt()
		if ctx.Err() != nil {
			return nil, false, failureAt(updateNetworkError(ctx.Err()), target.source(), target.stage)
		}
		safe, transient := classifyUpdateNetworkError(err)
		return nil, transient, failureAt(safe, target.source(), target.stage)
	}
	res.Body = &updateBody{ReadCloser: res.Body, cancel: closeAttempt, timer: timer, timeout: timeout}
	response := &updateResponse{Response: res, target: target, atAPI: atAPI}
	if res.StatusCode == http.StatusOK || res.StatusCode == http.StatusPartialContent && target.byteRange != "" {
		u.cooldowns.success(endpoint, res.Header)
	} else {
		response.failure = u.cooldowns.httpFailure(target, endpoint, res)
	}
	return response, false, nil
}
