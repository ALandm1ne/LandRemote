package main

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	probeTTL           = 60 * time.Second
	sourceProbeTimeout = 5 * time.Second
)

type sourceProbeSnapshot struct {
	State     string `json:"state"`
	LatencyMs int64  `json:"latencyMs"`
	Quality   string `json:"quality"`
	CheckedAt string `json:"checkedAt"`
}

func probeState(state string) sourceProbeSnapshot {
	s := sourceProbeSnapshot{State: state, LatencyMs: -1, Quality: "unknown"}
	if state == "failed" || state == "unsupported" {
		s.Quality = "unavailable"
	}
	return s
}

func probeQuality(ms int64) string {
	switch {
	case ms < 0:
		return "unknown"
	case ms <= 300:
		return "fast"
	case ms <= 800:
		return "normal"
	default:
		return "slow"
	}
}

// Cache the pair as one unit. No result can be compared to another
// version, network, HTTP method or a previous round.
type probeTargets struct {
	sourceRev, netEpoch        uint64
	mirror, github, version    string
	mirrorMethod, githubMethod string
}

type updateProbes struct {
	watching, publicDisabled bool
	netEpoch                 uint64
	cancel                   context.CancelFunc
	targets                  probeTargets
	expires                  time.Time
	mirror, github           sourceProbeSnapshot
}

func (u *appUpdater) invalidateProbes() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.invalidateProbesLocked()
}

func (u *appUpdater) invalidateProbesLocked() {
	p := &u.probes
	if p.cancel != nil {
		p.cancel()
	}
	*p = updateProbes{watching: p.watching, netEpoch: p.netEpoch + 1, publicDisabled: p.publicDisabled}
}

func (u *appUpdater) probeTargetsLocked() probeTargets {
	targets := probeTargets{sourceRev: u.sourceRev, netEpoch: u.probes.netEpoch, mirrorMethod: http.MethodGet, githubMethod: http.MethodHead}
	p, err := policyFor(u.config)
	if err != nil || (p.Authority != "official-mirror" && p.Authority != "official-github") {
		return targets
	}
	if mirror := strings.TrimSpace(defaultUpdateMirror); officialMirror(mirror) && !mirrorValueContainsToken(mirror, u.config.Token) {
		targets.mirror = mirror
	}
	r := u.stable.Release
	if r == nil {
		targets.version = strings.TrimPrefix(currentAppVersion(), "v")
		if defaultUpdateRepoPublic && !u.probes.publicDisabled {
			targets.github = publicAssetURL("v"+targets.version, updateInstallerName(targets.version))
		}
	} else {
		targets.version = r.Version
		if !u.probes.publicDisabled && r.PublicAllowed && r.ReleaseID != "" {
			targets.github = publicAssetURL(r.Tag, r.Installer.Name)
		}
	}
	return targets
}

func (u *appUpdater) probesCurrentLocked() bool {
	p := &u.probes
	return (p.cancel != nil || time.Now().Before(p.expires)) && p.targets == u.probeTargetsLocked()
}

func (u *appUpdater) probeSnapshotLocked(s *DesktopUpdateStatus) {
	s.MirrorProbe, s.GitHubProbe = probeState("unknown"), probeState("unknown")
	if u.probesCurrentLocked() {
		s.MirrorProbe, s.GitHubProbe = u.probes.mirror, u.probes.github
	}
}

func (u *appUpdater) preferGitHubLocked(r *verifiedRelease) bool {
	if r == nil || !r.PublicAllowed || !u.probesCurrentLocked() {
		return false
	}
	p := &u.probes
	if p.targets.version != r.Version || p.targets.github == "" || p.targets.github != publicAssetURL(r.Tag, r.Installer.Name) || p.github.State != "ok" {
		return false
	}
	return p.mirror.State == "failed" || p.mirror.State == "ok" && p.mirror.LatencyMs-p.github.LatencyMs >= 100
}

func (u *appUpdater) startProbe(manual bool) (DesktopUpdateStatus, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.configValid || u.closed || u.ctx.Err() != nil {
		return DesktopUpdateStatus{}, errUpdateConfig
	}
	if !manual && u.probesCurrentLocked() {
		return u.snapshotLocked(), nil
	}
	u.invalidateProbesLocked()
	p := &u.probes
	targets := u.probeTargetsLocked()
	p.targets = targets
	p.mirror, p.github = probeState("unknown"), probeState("unknown")
	if targets.mirror == "" && targets.github == "" {
		return u.snapshotLocked(), nil
	}
	if !p.watching {
		// The OS watch is detached on updater context cancellation.
		stop, err := watchOSIPChanges(u.ctx, u.invalidateProbes)
		u.stopNetworkWatch = stop
		p.watching = err == nil
	}
	cfg := updateConfig{Source: "auto", Token: u.config.Token}
	if targets.mirror != "" {
		p.mirror = probeState("probing")
	}
	if targets.github != "" {
		p.github = probeState("probing")
	}
	ctx, cancel := context.WithCancel(u.ctx)
	p.cancel = cancel
	started := time.Now()
	u.workers.Go(func() {
		defer cancel()
		mirror, github := probeState("unknown"), probeState("unknown")
		var mirrorErr, githubErr error
		var denyPublic bool
		var wg sync.WaitGroup
		if targets.mirror != "" {
			wg.Go(func() {
				req := mirrorRequest(cfg, targets.mirror, "application/json", false)
				req.method = targets.mirrorMethod
				mirror, denyPublic, mirrorErr = u.probeSource(ctx, req)
			})
		}
		if targets.github != "" {
			wg.Go(func() {
				req := publicAssetRequest(targets.github)
				req.method = targets.githubMethod
				github, _, githubErr = u.probeSource(ctx, req)
			})
		}
		wg.Wait()
		u.mu.Lock()
		defer u.mu.Unlock()
		if u.closed || ctx.Err() != nil || p.targets != targets {
			return
		}
		p.cancel = nil
		if targets != u.probeTargetsLocked() {
			return
		}
		// A negative capability can close the public route. A probe can
		// never authorize it or replace any verified release evidence.
		if denyPublic {
			p.publicDisabled = true
			p.targets.github = ""
			github = probeState("unknown")
		}
		p.expires = time.Now().Add(probeTTL)
		p.mirror, p.github = mirror, github
		log := &updateOperation{Kind: "probe", Origin: originManual, started: started}
		if targets.mirror != "" {
			u.logUpdate(log, "mirror", "probe", mirrorErr)
		}
		if targets.github != "" {
			u.logUpdate(log, "github", "probe", githubErr)
		}
	})
	return u.snapshotLocked(), nil
}

// Never share an established socket or cookie jar with an updater transfer.
// An injected non-Transport RoundTripper already owns its connection policy.
func prepareProbeClient(client *http.Client) func() {
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		return nil
	}
	t := transport.Clone()
	t.DisableKeepAlives = true
	t.DialContext = guardUpdateDial(t.DialContext)
	t.ProxyConnectHeader, t.GetProxyConnectHeader = nil, nil
	if t.TLSClientConfig != nil {
		t.TLSClientConfig.Certificates = nil
		t.TLSClientConfig.GetClientCertificate = nil
		t.TLSClientConfig.ClientSessionCache = nil
	}
	if proxy := t.Proxy; proxy != nil {
		t.Proxy = func(req *http.Request) (*url.URL, error) {
			v, err := proxy(req)
			if v != nil && v.User != nil {
				copy := *v
				copy.User = nil
				v = &copy
			}
			return v, err
		}
	}
	client.Transport = t
	return t.CloseIdleConnections
}

func (u *appUpdater) probeSource(parent context.Context, req updateRequest) (s sourceProbeSnapshot, denyPublic bool, err error) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(parent, sourceProbeTimeout)
	defer cancel()
	defer func() { s.CheckedAt = time.Now().UTC().Format(time.RFC3339) }()
	req.probe, req.stage = true, "probe"
	res, _, err := u.requestOnce(ctx, req)
	if err != nil {
		return probeState("failed"), false, err
	}
	defer res.Body.Close()
	if !req.mirror() && (res.StatusCode == http.StatusMethodNotAllowed || res.StatusCode == http.StatusNotImplemented) {
		return probeState("unsupported"), false, res.failure
	}
	if res.StatusCode != http.StatusOK {
		return probeState("failed"), false, res.failure
	}
	if req.mirror() {
		data, err := readUpdateData(res.Body, maxLatestBytes)
		if err != nil {
			return probeState("failed"), false, err
		}
		r, err := decodeLatest(data)
		if err != nil || !validUpdateTag(r.Tag) {
			return probeState("failed"), false, errUpdateConfig
		}
		denyPublic = r.RepoPublic != nil && !*r.RepoPublic
	}
	if ctx.Err() != nil {
		return probeState("failed"), false, updateNetworkError(ctx.Err())
	}
	ms := min(time.Since(start).Milliseconds(), sourceProbeTimeout.Milliseconds())
	return sourceProbeSnapshot{State: "ok", LatencyMs: ms, Quality: probeQuality(ms)}, denyPublic, nil
}
