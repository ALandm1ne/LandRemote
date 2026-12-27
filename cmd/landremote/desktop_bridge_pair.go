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
const servicePairNotice = "后台服务正在使用信令连接。请选择局域网或直连配对，同一局域网内只需输入配对码。"

type desktopPairRequest struct {
	Role       string `json:"role"`
	Transport  string `json:"transport"`
	Code       string `json:"code"`
	DirectAddr string `json:"directAddr"`
	ListenPort int    `json:"listenPort"`
	Label      string `json:"label"`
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
	switch p.Role {
	case rendezvous.RoleHost:
		return q, fields["directAddr"] == nil && fields["code"] == nil && (fields["listenPort"] == nil || p.Transport == "direct" && p.ListenPort > 0 && p.ListenPort <= 65535)
	case rendezvous.RoleController:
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
		if s.Phase == "idle" {
			s.Notice = servicePairNotice
		}
		if !s.CanPairDirect {
			// A worker with no signaling profile can exit before creating its pipe.
			// It owns key provisioning. Do not create a replacement identity.
			if b.offlinePairIdentity() != nil {
				s.CanPairDirect = true
			} else {
				s.Notice = "尚未确认系统服务的设备身份，请等待服务启动后重试。"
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
		s.Notice = "可直接配对。使用服务器配对前，请在设置中配置默认信令服务器。"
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
		if p.Transport != "direct" {
			return refuse(servicePairNotice)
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

func (m *trayModel) runPair(ctx context.Context, p desktopPairRequest, id *rendezvous.Identity, r *residentRun) (rendezvous.PairResult, error) {
	var result rendezvous.PairResult
	var err error
	waiting := func(code string, addr net.Addr) {
		var eps []string
		var notice string
		if addr != nil {
			eps = pairEndpoints(m.o.dir, addr)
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
		if p.Role == rendezvous.RoleHost {
			beaconCtx, stop := context.WithCancel(ctx)
			var advertiser sync.WaitGroup
			result, err = rendezvous.RunDirectPairHost(ctx, rendezvous.DirectPairHostConfig{Identity: id, Label: p.Label, ListenAddr: lanListenAddr(p.ListenPort),
				OnListening: func(addr net.Addr, code string) {
					if lanDiscoveryEnabled {
						advertiser.Go(func() { advertisePair(beaconCtx, m.o.dir, addr, code) })
					}
					waiting(code, addr)
				}})
			stop()
			advertiser.Wait()
			if errors.Is(err, rendezvous.ErrDirectPairAttempts) {
				return result, errors.New("尝试次数过多，请重新生成配对码。")
			}
			if err != nil {
				return result, errors.New("无法监听配对端口，请更换端口后重试。")
			}
		} else {
			if strings.TrimSpace(p.DirectAddr) == "" {
				p.DirectAddr, err = discoverPair(ctx, m.o.dir, p.Code)
				if err != nil {
					return result, err
				}
			}
			result, err = rendezvous.RunDirectPairController(ctx, rendezvous.DirectPairControllerConfig{Identity: id, Label: p.Label, Addr: p.DirectAddr, Code: p.Code})
			if err != nil {
				return result, errors.New("直连配对失败，请核对地址、端口和配对码。")
			}
		}
		return result, nil
	}
	cfg, err := m.o.config(id)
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
	if p.Role == rendezvous.RoleHost {
		code, e := rendezvous.GeneratePairCode()
		if e != nil {
			return result, errors.New("无法生成配对码。")
		}
		waiting(code, nil)
		result, err = rendezvous.RunPairHost(ctx, cfg.ClientConfig, code, p.Label, pairLifetime)
	} else {
		result, err = rendezvous.RunPairController(ctx, cfg.ClientConfig, p.Code, p.Label)
	}
	if err != nil {
		return result, errors.New("服务器配对失败，请检查信令连接和配对码。")
	}
	return result, nil
}

func pairEndpoints(dir string, addr net.Addr) []string {
	_, port, _ := net.SplitHostPort(addr.String())
	cfg, err := rendezvous.NewProfileStore(dir).Load()
	if err != nil {
		return nil
	}
	filter, err := profileFilter(findSignal(cfg, cfg.DefaultProfileID))
	if err != nil {
		return nil
	}
	rows, _ := adapterCandidates()
	var eps []string
	for _, row := range rows {
		if filter.Evaluate(row.Candidate).Allow {
			eps = append(eps, net.JoinHostPort(row.IP.String(), port))
			if len(eps) == 16 {
				break
			}
		}
	}
	return eps
}
