package main

import (
	"context"
	"errors"
	"math"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"landremote/internal/rendezvous"
)

const pairLifetime = 2 * time.Minute
const servicePairNotice = "可直接配对。使用服务器配对前，请在设置中配置默认信令服务器。"
const servicePairConnecting = "后台信令正在连接中，稍后可使用信令服务器配对，或先使用局域网 / 直连配对。"

func serverPairFailure(err error) string {
	if errors.Is(err, rendezvous.ErrPairRateLimited) {
		return "配对请求过于频繁，请稍后再试。"
	}
	return "服务器配对失败，请检查信令连接和配对码。"
}

type desktopPairRequest struct {
	Role       string `json:"role"`
	Transport  string `json:"transport"`
	Code       string `json:"code"`
	DirectAddr string `json:"directAddr"`
	ListenPort int    `json:"listenPort"`
	Label      string `json:"label"`
}

func (p desktopPairRequest) opensSlot() bool {
	return p.Role == rendezvous.RoleHost || p.Role == rendezvous.RoleBoth && p.Code == ""
}

type desktopPairState struct {
	Active          bool     `json:"active"`
	Phase           string   `json:"phase"`
	Role            string   `json:"role"`
	Transport       string   `json:"transport"`
	Code            string   `json:"code"`
	DirectEndpoints []string `json:"directEndpoints"`
	ExpiresInSec    int      `json:"expiresInSec"`
	SAS             string   `json:"sas"`
	PeerID          string   `json:"peerId"`
	PeerName        string   `json:"peerName"`
	Error           string   `json:"error"`
	CanPairServer   bool     `json:"canPairServer"`
	CanPairDirect   bool     `json:"canPairDirect"`
	ServiceManaged  bool     `json:"serviceManaged"`
	Notice          string   `json:"notice"`
}

func parseDesktopPair(line []byte, op string) (desktopRequest, bool) {
	var wire struct {
		Version int    `json:"v"`
		Op      string `json:"op"`
		desktopPairRequest
	}
	fields, err := qtFields(line, "v", "op", "role", "transport", "code", "directAddr", "listenPort", "label")
	if err != nil || decodeQtJSON(line, &wire) != nil || wire.Version != 1 {
		return desktopRequest{}, false
	}
	p := wire.desktopPairRequest
	q := desktopRequest{Version: 1, Op: op, Pair: &p}
	if op != "start-pair" {
		return q, len(fields) == 2
	}
	if p.Transport != "direct" && p.Transport != rendezvous.ModeSignalServer || utf8.RuneCountInString(p.Label) > 64 || strings.IndexFunc(p.Label, unicode.IsControl) >= 0 {
		return q, false
	}
	p.Label = strings.TrimSpace(p.Label)
	switch {
	case p.opensSlot():
		return q, fields["directAddr"] == nil && fields["code"] == nil && (fields["listenPort"] == nil || p.Transport == "direct" && p.ListenPort > 0 && p.ListenPort <= 65535)
	case p.Role == rendezvous.RoleController || p.Role == rendezvous.RoleBoth:
		if _, err := rendezvous.NormalizePairCode(p.Code); err != nil || len(p.Code) > 64 || fields["listenPort"] != nil {
			return q, false
		}
		if p.Transport == "direct" {
			return q, p.DirectAddr == "" || rendezvous.ValidDirectPairAddr(p.DirectAddr)
		}
		return q, fields["directAddr"] == nil
	}
	return q, false
}

// Poll public configuration only. Resolve credentials at start, never on a timer.
func (b *desktopBridge) pairSnapshotLocked() *desktopPairState {
	m := b.model
	if b.managed != nil {
		return b.managed.pairProjection()
	}
	s := m.pairState
	if s.Active {
		s.ExpiresInSec = max(0, int(math.Ceil(time.Until(m.expires).Seconds())))
	}
	s.CanPairDirect = m.id != nil
	if s.Phase == "" {
		s.Phase = "idle"
	}
	if s.DirectEndpoints == nil {
		s.DirectEndpoints = []string{}
	}
	s.ServiceManaged = b.worker != nil
	if s.ServiceManaged {
		w := b.worker.latest
		s.CanPairServer = w != nil && w.CanPairServer
		if s.Phase == "idle" && !s.CanPairServer {
			s.Notice = workerPairNotice(w, b.dir)
		}
		if !s.CanPairDirect {
			// A worker with no signaling profile can exit before creating its pipe.
			// It owns key provisioning. Do not create a replacement identity.
			if b.offlinePairIdentity() != nil {
				s.CanPairDirect = true
			}
		}
		return &s
	}
	settings, err := loadSignalSettings(b.dir)
	p := findSignal(settings.cfg, settings.cfg.DefaultProfileID)
	raw := strings.TrimSpace(m.o.signal)
	if raw == "" && settings.source == "none" {
		raw = strings.TrimSpace(os.Getenv("LANDREMOTE_SIGNAL_URL"))
	}
	_, hasBuiltin := builtinTokenFor(p)
	if raw == "" && p.Mode == rendezvous.ModeSignalServer && (!p.TokenRequired || p.TokenRef != "" || settings.legacyFile != "" || m.o.tokenFile != "" || (settings.source == "builtin" && settings.builtinToken != "") || hasBuiltin) {
		raw = p.URL
	}
	u, e := url.Parse(raw)
	s.CanPairServer = s.CanPairDirect && err == nil && e == nil && u.Scheme == "wss" && u.Host != ""
	if !s.CanPairServer && s.Phase == "idle" {
		s.Notice = servicePairNotice
	} else if s.Phase == "idle" {
		for _, server := range p.ICEServers {
			if server.CredentialRequired && server.CredentialRef == "" {
				s.Notice = "当前配置缺少 TURN 凭据，可先配对。需要中继时请在设置中补充凭据。"
				break
			}
		}
	}
	return &s
}

func workerPairNotice(w *workbenchSnapshot, dir string) string {
	if w != nil {
		if w.ServerConfigured || w.SessionBusy {
			return servicePairConnecting
		}
		return servicePairNotice
	}
	// A missing worker may still be starting. This fallback only chooses
	// guidance, never authority or credentials.
	settings, err := loadSignalSettings(dir)
	if err != nil || settings.v2 != nil || findSignal(settings.cfg, settings.cfg.DefaultProfileID).Mode == rendezvous.ModeSignalServer || os.Getenv("LANDREMOTE_SIGNAL_URL") != "" {
		return servicePairConnecting
	}
	return servicePairNotice
}

func (b *desktopBridge) offlinePairIdentity() *rendezvous.Identity {
	if b.worker == nil || b.worker.latest != nil || b.model.o.signal != "" || os.Getenv("LANDREMOTE_SIGNAL_URL") != "" {
		return nil
	}
	s, err := loadSignalSettings(b.dir)
	if err != nil || s.source != "none" {
		return nil
	}
	return b.worker.standaloneIdentity(b.dir)
}

func (b *desktopBridge) handlePair(q desktopRequest) desktopReply {
	if b.managed != nil {
		return b.managed.pairIntent(b.managed.ctx, q)
	}
	if q.Op == "confirm-pair" {
		return idleDesktopReply("access-denied", "仅托管配对可请求管理员确认")
	}
	m := b.model
	var msg string
	if q.Op == "start-pair" {
		msg = m.startPair(*q.Pair, b.offlinePairIdentity())
	} else {
		m.mu.Lock()
		if q.Op == "cancel-pair" && m.pairing {
			m.pairCancel()
			m.pairState.Code = ""
			m.pairState.DirectEndpoints = nil
			m.pairState.Phase = "connecting"
		} else if q.Op == "reset-pair" && !m.pairing {
			m.pairState = desktopPairState{}
		}
		m.mu.Unlock()
	}
	code := "ok"
	if msg != "" {
		code = "pair-unavailable"
	}
	return b.modelReply(false, nil, code, msg)
}

// All inbound epochs and outbound viewers hold a shared lifetime lease.
// The exclusive lease excludes both across processes. Holding shared
// admission also excludes installer handoff, without draining the service.
func (m *trayModel) startPair(p desktopPairRequest, offline *rendezvous.Identity) string {
	if _, managed := m.external.(*managedBackend); managed || !standaloneDomain() {
		return "配对需要系统服务授权"
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pairing {
		return "已有配对正在进行"
	}
	state := desktopPairState{Role: p.Role, Transport: p.Transport, Phase: "connecting", Active: true}
	refuse := func(msg string) string {
		state.Phase, state.Active, state.Error = "failed", false, msg
		m.pairState = state
		return msg
	}
	const busy = "远程会话或更新正在进行，请结束后再配对。"
	if m.maintenance || m.viewer != nil || m.ctx.Err() != nil {
		return refuse(busy)
	}
	id := m.id
	if m.external != nil {
		if p.Transport == rendezvous.ModeSignalServer {
			w, ok := m.external.(*workbenchBackend)
			if !ok {
				return refuse(servicePairNotice)
			}
			if s := w.latest; s != nil && (s.Busy || s.SessionBusy || s.ActiveSessions > 0) {
				return refuse(busy)
			}
			if id == nil || w.latest == nil || !w.latest.CanPairServer {
				return refuse(workerPairNotice(w.latest, m.o.dir))
			}
			// The worker owns admission and the only store commit for this path.
			ctx, cancel := context.WithTimeout(m.ctx, pairLifetime+workbenchTimeout)
			m.expires = time.Now().Add(pairLifetime)
			m.pairing, m.pairCancel, m.pairState = true, cancel, state
			dial := w.dial
			m.action(func() {
				defer cancel()
				final := streamWorkbenchPair(ctx, dial, p, func(frame workbenchPairFrame) {
					m.mu.Lock()
					defer m.mu.Unlock()
					if ctx.Err() == nil {
						m.pairState.Phase, m.pairState.Code = "waiting", frame.Code
						m.expires = time.Now().Add(time.Duration(frame.ExpiresInSec) * time.Second)
					}
				})
				m.mu.Lock()
				defer m.mu.Unlock()
				state.Active = false
				state.Phase, state.Error = final.Phase, final.Error
				if final.Phase == "paired" {
					state.SAS, state.PeerID, state.PeerName = final.SAS, final.PeerID, final.PeerName
				} else if errors.Is(ctx.Err(), context.Canceled) {
					state.Phase, state.Error = "cancelled", ""
				}
				m.pairing, m.pairCancel, m.pairState = false, nil, state
			})
			return ""
		}
		if id == nil {
			id = offline
		}
	}
	if id == nil {
		return refuse("无法确认本机身份，请稍后重试。")
	}
	admit, err := acquireSessionAdmission(m.o.dir)
	if err != nil {
		return refuse(busy)
	}
	release, err := acquireExclusiveSessionGuard(m.o.dir)
	if err != nil {
		admit()
		return refuse(busy)
	}
	if backend := m.backendLocked(); backend != nil {
		if s := backend.observation(); s != nil && (s.Busy || s.SessionBusy || s.ActiveSessions > 0) {
			release()
			admit()
			return refuse(busy)
		}
	}
	ctx, cancel := context.WithTimeout(m.ctx, pairLifetime)
	m.expires, _ = ctx.Deadline()
	m.pairing, m.pairCancel, m.pairState = true, cancel, state
	r := m.r
	m.action(func() {
		defer cancel()
		result, err := m.runPair(ctx, p, id, r)
		m.mu.Lock()
		defer m.mu.Unlock()
		// Cancellation and the persistence commit have a single linearization point.
		state.Active = false
		switch {
		case errors.Is(ctx.Err(), context.Canceled):
			state.Phase = "cancelled"
		case ctx.Err() != nil:
			state.Phase, state.Error = "failed", "配对已超时，请重新生成配对码。"
		case err != nil:
			state.Phase, state.Error = "failed", err.Error()
		case result.Peer.DeviceID == id.DeviceID:
			state.Phase, state.Error = "failed", "不能与本机配对。"
		case !m.samePairIdentity(id):
			state.Phase, state.Error = "failed", "本机身份已更改，请重试。"
		case saveStandalonePair(m.o.dir, result.Peer) != nil:
			state.Phase, state.Error = "failed", "无法保存配对设备，请检查本机存储。"
		default:
			state.Phase, state.SAS = "paired", result.SAS
			state.PeerID = rendezvous.ShortID(result.Peer.DeviceID)
			state.PeerName = statusDeviceName(PeerStatus{ID: result.Peer.DeviceID, Label: result.Peer.Label})
			if m.r != nil {
				m.r.tracker.Refresh()
			}
		}
		if m.r == nil && m.external == nil && m.ctx.Err() == nil && (r != nil || state.Phase == "paired" && lanDiscoveryEnabled) {
			m.msg = ""
			m.start()
		}
		release()
		admit()
		m.pairing, m.pairCancel, m.pairState = false, nil, state
		if w, ok := m.external.(*workbenchBackend); ok && state.Phase == "paired" && offline == nil {
			// Only the JSONL thread owns w.latest. Do not hold m.mu over IPC.
			m.action(func() { _, _ = workerSnapshot(m.ctx, w.dial, workbenchRequest{Op: "refresh"}) })
		}
		if !m.qtViewers {
			m.msg = state.Error
			if state.Phase == "paired" {
				m.msg = "已配对，请在两端核对 SAS：" + state.SAS
			}
		}
	})
	return ""
}

func (m *trayModel) samePairIdentity(id *rendezvous.Identity) bool {
	if m.external == nil {
		return true
	}
	w, ok := m.external.(*workbenchBackend)
	if !ok {
		return false
	}
	current := w.standaloneIdentity(m.o.dir)
	return current != nil && current.DeviceID == id.DeviceID && (m.id == nil || m.id.DeviceID == id.DeviceID)
}

func directPairError(err error, fallback string) error {
	switch {
	case errors.Is(err, ErrEgressDenied):
		return errors.New("当前网络策略不允许此直连地址，请检查网卡和允许的网段。")
	case errors.Is(err, ErrEgressUnverified):
		return errors.New("无法确认安全网络路由，请检查网卡和路由设置后重试。")
	}
	return errors.New(fallback)
}

func desktopPairController(ctx context.Context, profile rendezvous.SignalProfile, id *rendezvous.Identity, p desktopPairRequest) (rendezvous.DirectPairControllerConfig, error) {
	cfg := pairControllerConfig(profile, id, p.DirectAddr, p.Code, p.Label)
	cfg.Role = p.Role
	if strings.TrimSpace(p.DirectAddr) != "" {
		return cfg, nil
	}
	cfg.DialPolicy = lanPeerPolicy(profile)
	addr, err := discoverPair(ctx, profile, p.Code)
	cfg.Addr = addr
	return cfg, err
}

func (m *trayModel) runPair(ctx context.Context, p desktopPairRequest, id *rendezvous.Identity, r *residentRun) (rendezvous.PairResult, error) {
	var result rendezvous.PairResult
	var err error
	waiting := func(code string, addr net.Addr) {
		var eps []string
		var notice string
		if addr != nil {
			eps = pairEndpoints(addr)
			if len(eps) == 0 {
				_, port, _ := net.SplitHostPort(addr.String())
				notice = "未发现可推荐的网络地址。请使用本机可达地址和端口 " + port + "。"
			}
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if ctx.Err() == nil {
			m.pairState.Phase, m.pairState.Code, m.pairState.DirectEndpoints = "waiting", code, eps
			m.pairState.Notice = notice
		}
	}
	if p.Transport == "direct" {
		profile, e := directPairProfile(m.o.dir)
		if e != nil {
			return result, e
		}
		if p.opensSlot() {
			host, e := pairHostConfig(profile, id, lanListenAddr(p.ListenPort))
			if e != nil {
				return result, directPairError(e, "无法监听配对端口，请检查可用网卡或更换端口后重试。")
			}
			beaconCtx, stop := context.WithCancel(ctx)
			var advertiser sync.WaitGroup
			host.Label, host.Role = p.Label, p.Role
			host.OnListening = func(addr net.Addr, code string) {
				if lanDiscoveryEnabled {
					advertiser.Go(func() { advertisePair(beaconCtx, profile, addr, code) })
				}
				waiting(code, addr)
			}
			result, err = rendezvous.RunDirectPairHost(ctx, host)
			stop()
			advertiser.Wait()
			if errors.Is(err, rendezvous.ErrDirectPairAttempts) {
				return result, errors.New("尝试次数过多，请重新生成配对码。")
			}
			if err != nil {
				return result, directPairError(err, "无法监听配对端口，请更换端口后重试。")
			}
		} else {
			controller, e := desktopPairController(ctx, profile, id, p)
			if e != nil {
				return result, e
			}
			result, err = rendezvous.RunDirectPairController(ctx, controller)
			if err != nil {
				return result, directPairError(err, "直连配对失败，请核对地址、端口和配对码。")
			}
		}
		return result, nil
	}
	cfg, err := pairServerConfig(m.o.dir, m.o.signal, m.o.pin, m.o.tokenFile)
	cfg.Identity = id
	if err != nil || cfg.URL == "" {
		return result, errors.New("请在设置中检查默认信令服务器和凭据。")
	}
	if r != nil {
		// WSS permits only one socket per identity. Reserve via the host loop
		// before stopping the standalone runtime. The service never takes this path.
		if err := r.host.command(m.ctx, hostReserveIdle, false); err != nil {
			return result, errors.New("主机正在使用中，无法开始配对。")
		}
		m.mu.Lock()
		m.r = nil
		m.mu.Unlock()
		r.close()
	}
	if p.opensSlot() {
		code, e := rendezvous.GeneratePairCode()
		if e != nil {
			return result, errors.New("无法生成配对码。")
		}
		result, err = rendezvous.Pair(ctx, cfg, rendezvous.PairOptions{Open: true, Role: p.Role, Code: code, Label: p.Label, TTL: pairLifetime, OnWait: func() { waiting(code, nil) }})
	} else {
		result, err = rendezvous.Pair(ctx, cfg, rendezvous.PairOptions{Role: p.Role, Code: p.Code, Label: p.Label})
	}
	if err != nil {
		return result, errors.New(serverPairFailure(err))
	}
	return result, nil
}

func streamWorkbenchPair(ctx context.Context, dial workbenchDialer, p desktopPairRequest, waiting func(workbenchPairFrame)) workbenchPairFrame {
	failure := workbenchPairFrame{Phase: "failed", Error: "无法连接后台配对服务，请稍后重试。"}
	handshake, stop := context.WithTimeout(ctx, workbenchTimeout)
	defer stop()
	c, err := dial(handshake)
	if err != nil {
		return failure
	}
	defer c.Close()
	closeOnCancel := context.AfterFunc(ctx, func() { c.Close() })
	defer closeOnCancel()
	deadline, _ := handshake.Deadline()
	req := workbenchRequest{Version: 1, Op: "server-pair", Role: p.Role, Code: p.Code, Label: p.Label}
	var ack workbenchPairFrame
	if c.SetDeadline(deadline) != nil || writeWorkbench(c, req) != nil || readWorkbench(c, &ack, 1024, "Phase", "Code") != nil ||
		handshake.Err() != nil || ack.Phase != "admission" {
		return failure
	}
	switch ack.Code {
	case "ok":
	case "busy":
		failure.Error = "远程会话或更新正在进行，请结束后再配对。"
		return failure
	case "access-denied":
		failure.Error = "配对需要当前登录用户授权。"
		return failure
	case "pair-unavailable":
		failure.Error = servicePairConnecting
		return failure
	default:
		return failure
	}
	if c.SetReadDeadline(time.Now().Add(pairLifetime+workbenchTimeout)) != nil {
		return failure
	}
	expectWait := p.opensSlot()
	for {
		var frame workbenchPairFrame
		if readWorkbench(c, &frame, 4096, "Phase") != nil {
			return failure
		}
		switch frame.Phase {
		case "waiting":
			if _, err := rendezvous.NormalizePairCode(frame.Code); err != nil || !expectWait || frame.ExpiresInSec < 0 || frame.ExpiresInSec > int(pairLifetime.Seconds()) {
				return failure
			}
			expectWait = false
			waiting(frame)
		case "paired":
			if expectWait || len(frame.SAS) != 6 || frame.PeerID == "" {
				return failure
			}
			return frame
		case "failed", "cancelled":
			return frame
		default:
			return failure
		}
	}
}
