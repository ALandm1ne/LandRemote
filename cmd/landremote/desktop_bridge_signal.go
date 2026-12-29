package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"landremote/internal/rendezvous"
)

type signalRequest struct {
	ICECredentials map[string]map[int]iceCredentialEdit `json:"iceCredentials,omitempty"`
	Version        int                                  `json:"v"`
	Op             string                               `json:"op"`
	Revision       string                               `json:"revision,omitempty"`
	Bundle         json.RawMessage                      `json:"bundle,omitempty"`
	Tokens         map[string]signalTokenEdit           `json:"tokens,omitempty"`
	Text           string                               `json:"jsonText,omitempty"`
	ProfileID      string                               `json:"profileId,omitempty"`
	Draft          json.RawMessage                      `json:"draft,omitempty"`
	Token          string                               `json:"token,omitempty"`
	Clear          bool                                 `json:"clearToken,omitempty"`
}

func parseSignalRequest(line []byte) (desktopRequest, bool) {
	var a signalRequest
	if len(line) >= 65536 || decodeQtJSON(line, &a) != nil || a.Version != 1 {
		return desktopRequest{}, false
	}
	switch a.Op {
	case "get-signal-config", "export-signal-config", "cancel-signal-probe", "signal-probe-status":
	case "set-signal-config":
		if len(a.Bundle) == 0 || a.Revision == "" {
			return desktopRequest{}, false
		}
	case "preview-signal-import":
		if len(a.Text) == 0 || len(a.Text) > 48<<10 {
			return desktopRequest{}, false
		}
	case "probe-signal":
		if (a.ProfileID == "") == (len(a.Draft) == 0) || a.Clear && a.Token != "" || len(a.Token) > 4096 {
			return desktopRequest{}, false
		}
	default:
		return desktopRequest{}, false
	}
	if a.Op != "set-signal-config" && (a.Revision != "" || a.Bundle != nil || a.Tokens != nil || a.ICECredentials != nil) ||
		a.Op != "probe-signal" && (a.ProfileID != "" || a.Draft != nil || a.Token != "" || a.Clear) ||
		a.Op != "preview-signal-import" && a.Text != "" {
		return desktopRequest{}, false
	}
	return desktopRequest{Version: 1, Op: a.Op, Signal: &a}, true
}

type desktopICEServer struct {
	rendezvous.ICEServerSpec
	HasCredential bool `json:"hasCredential"`
}
type desktopSignalProfile struct {
	ICEServers []desktopICEServer `json:"ice_servers,omitempty"`
	rendezvous.SignalProfile
	HasToken bool `json:"hasToken"`
	Legacy   bool `json:"legacy,omitempty"`
}

type signalSummary struct {
	Revision     string           `json:"revision"`
	Scope        string           `json:"scope"`
	Editable     bool             `json:"editable"`
	Source       string           `json:"source"`
	DefaultID    string           `json:"defaultProfileId"`
	EffectiveID  string           `json:"effectiveProfileId"`
	EffectiveURL string           `json:"effectiveUrl"`
	Restart      bool             `json:"restartRequired"`
	Probe        signalProbeState `json:"probe"`
}

type signalPublicConfig struct {
	signalSummary
	Notice   string                                  `json:"notice"`
	Profiles []desktopSignalProfile                  `json:"profiles"`
	Policies map[string]rendezvous.PeerConnectPolicy `json:"peerPolicies,omitempty"`
	Missing  []string                                `json:"missingTokenProfileIds"`
}

type signalProbeState struct {
	ID        uint64 `json:"probeId"`
	Running   bool   `json:"running"`
	Cancelled bool   `json:"cancelled"`
	ProfileID string `json:"profileId"`
	rendezvous.ProbeReport
}

type desktopSignal struct {
	// JSONL commands are serialized. Only the probe publishes concurrently.
	initial        *rendezvous.ProfileConfig
	pendingReload  bool
	awaitingWorker bool
	mu             sync.Mutex
	probe          signalProbeState
	cancel         context.CancelFunc
}

func (s *desktopSignal) snapshot() signalProbeState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.probe
}

func (s *desktopSignal) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
		s.probe.Running = false
		s.probe.Cancelled = true
		s.probe.Code = "canceled"
	}
}

func (b *desktopBridge) startSignalProbe(ctx context.Context, settings signalSettings, a signalRequest) (signalProbeState, error) {
	p := findSignal(settings.cfg, a.ProfileID)
	if len(a.Draft) > 0 {
		var id struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(a.Draft, &id) != nil {
			return signalProbeState{}, errSignalDraft
		}
		data, _ := json.Marshal(map[string]any{"version": 1, "default_profile_id": id.ID, "profiles": []json.RawMessage{a.Draft}})
		cfg, _, err := rendezvous.DecodeBundle(data)
		if err != nil {
			return signalProbeState{}, errSignalDraft
		}
		p = cfg.Profiles[0]
	}
	if p.Mode != rendezvous.ModeSignalServer && (!directMode(p) || a.Token != "" || a.Clear) {
		return signalProbeState{}, errSignalDraft
	}
	saved := findSignal(settings.cfg, p.ID)
	reuse := a.Token == "" && !a.Clear && sameSignalDestination(saved, p)
	s := &b.signal
	s.stop()
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	s.cancel = cancel
	initial := signalProbeState{ID: s.probe.ID + 1, Running: true, ProfileID: p.ID}
	initial.Stage = "tcp"
	s.probe = initial
	dir := b.dir
	go func() {
		defer cancel()
		publish := func(report rendezvous.ProbeReport, running bool) {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.probe.ID != initial.ID || !s.probe.Running {
				return
			}
			s.probe.ProbeReport = report
			s.probe.Running = running
			if !running {
				s.cancel = nil
			}
		}
		progress := func(r rendezvous.ProbeReport) { publish(r, true) }
		if directMode(p) {
			publish(rendezvous.ProbeDirectEndpointWithPolicy(ctx, p.Endpoints[0], progress, profileDialPolicy{profile: p, direct: true}), false)
			return
		}
		token := strings.TrimSpace(a.Token)
		if reuse {
			var err error
			token, err = settings.token(dir, saved)
			// A service account's credential may be inaccessible. Still diagnose
			// DNS, TCP, TLS and the upgrade without weakening TLS verification.
			if err != nil {
				p.TokenRequired = true
			}
		}
		report := rendezvous.ProbeSignalProfileWithPolicy(ctx, p, token, progress, profileDialPolicy{profile: p})
		publish(report, false)
	}()
	return initial, nil
}

func (b *desktopBridge) signalSummary(s signalSettings) (signalSummary, string) {
	scope, notice := b.signalOwnership()
	p := findSignal(s.cfg, s.cfg.DefaultProfileID)
	if directMode(p) {
		ep := p.Endpoints[0]
		p.URL = ep.Transport + "://" + net.JoinHostPort(ep.Host, strconv.Itoa(ep.Port))
	}
	// CLI flags are process-local. Show the actual override only when it
	// satisfies the same public URL rules as a portable profile.
	if b.model != nil && b.worker == nil {
		o := b.model.o
		override := strings.TrimSpace(o.signal)
		if override == "" && s.source == "none" {
			override = strings.TrimSpace(os.Getenv("LANDREMOTE_SIGNAL_URL"))
		}
		if override != "" && override != p.URL {
			safe := rendezvous.SignalProfile{ID: "override", Name: "Override", Mode: rendezvous.ModeSignalServer, URL: override, TLSPolicy: rendezvous.TLSSystemCA}
			raw, _ := json.Marshal(rendezvous.ProfileConfig{Version: 1, DefaultProfileID: safe.ID, Profiles: []rendezvous.SignalProfile{safe}})
			p = rendezvous.SignalProfile{}
			if _, _, e := rendezvous.DecodeBundle(raw); e == nil {
				p.URL = override
			}
		}
	}
	// Comparing the full active profile includes ICE destinations and local
	// credential handles, so a password rotation also requests a restart.
	// A renamed or unused profile does not change routing. Bound peers and
	// the selected fallback do, even if the default endpoint stays unchanged.
	p.Name = ""
	active := rendezvous.ProfileConfig{DefaultProfileID: p.ID, Profiles: []rendezvous.SignalProfile{p}}
	if p.ID != "" {
		active.PeerPolicies = s.cfg.PeerPolicies
		_, used := runtimeProfiles(s.cfg)
		for _, other := range s.cfg.Profiles {
			if other.ID != p.ID && used[other.ID] {
				other.Name = ""
				active.Profiles = append(active.Profiles, other)
			}
		}
	}
	if (b.signal.initial == nil || b.signal.awaitingWorker && b.worker != nil && b.worker.latest != nil) && s.revision != "" {
		b.signal.awaitingWorker = false
		b.signal.initial = &active
	}
	restart := false
	editable := scope == "user" || scope == "service-managed"
	if editable && (b.model != nil || scope == "service-managed") && b.signal.initial != nil {
		restart = !reflect.DeepEqual(*b.signal.initial, active)
		if scope == "service-managed" && b.signal.awaitingWorker {
			restart, notice = true, signalReloading
		} else if scope == "service-managed" && (restart || b.signal.pendingReload) {
			restart, notice = true, signalReloadPending
		} else if restart {
			notice = "信令配置已保存。请在会话结束后重启工作台以应用更改。"
		}
	}
	if s.revision != "" && editable && !restart && p.ID == builtinSignalProfileID && p.TokenRef == "" && notice == "" {
		if bp, _, ok := builtinDefaultSignalProfile(); ok && sameSignalDestination(bp, p) {
			notice = "当前使用内置默认内测信令（公开可用，限流保护）。同一局域网内也可直接用配对码配对，已配对设备会自动发现。"
		}
	}
	// Do not allow a manually authored path to inflate every poll.
	if len(p.URL) > 4096 {
		p.URL = ""
	}
	if s.v2 != nil {
		notice = "当前使用 V2 信令配置，可导出配置。此编辑器仅支持修改 V1 配置。"
	} else if s.revision == "" {
		notice = errSignalConfig.Error()
	}
	return signalSummary{Revision: s.revision, Scope: scope, Editable: editable && s.revision != "", Source: s.source,
		DefaultID: s.cfg.DefaultProfileID, EffectiveID: p.ID, EffectiveURL: p.URL, Restart: restart, Probe: b.signal.snapshot()}, notice
}

func publicSignalProfiles(s signalSettings, summary signalSummary, notice string) *signalPublicConfig {
	cfg := &signalPublicConfig{signalSummary: summary, Notice: notice, Profiles: []desktopSignalProfile{}, Policies: s.cfg.PeerPolicies, Missing: []string{}}
	for _, p := range s.cfg.Profiles {
		_, hasBuiltin := builtinTokenFor(p)
		has := p.TokenRef != "" || s.legacyFile != "" || (s.source == "builtin" && s.builtinToken != "") || hasBuiltin
		p.TokenRef = ""
		row := desktopSignalProfile{SignalProfile: p, HasToken: has, Legacy: s.source == "legacy"}
		row.SignalProfile.ICEServers = nil
		for _, server := range p.ICEServers {
			saved := server.CredentialRef != ""
			server.CredentialRef = ""
			row.ICEServers = append(row.ICEServers, desktopICEServer{server, saved})
		}
		cfg.Profiles = append(cfg.Profiles, row)
	}
	return cfg
}

const (
	signalReloadPending = "信令配置已保存，将在当前会话结束后自动生效。"
	signalReloading     = "信令配置已保存，后台服务正在重新加载…"
	signalReloaded      = "信令配置已保存，后台服务已自动重载。"
)

// Retry deferred saves on the serialized desktop poll, never on a background
// goroutine racing a viewer reservation or an update.
func (b *desktopBridge) reloadSignal(ctx context.Context) string {
	if b.activeSessionForServiceChange() || b.updater != nil && b.updater.Active() {
		return signalReloadPending
	}
	result := b.worker.operate(ctx, "reload-worker")
	if result.Code == "busy" {
		return signalReloadPending
	}
	b.signal.pendingReload = false
	b.signal.awaitingWorker = true
	if b.worker != nil {
		b.worker.latest = nil
	}
	if result.Code != "ok" {
		return signalReloading
	}
	wait, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for sleepContext(wait, 250*time.Millisecond) {
		code := b.worker.command(wait, workbenchRequest{Op: "snapshot"})
		if code == "ok" && (b.model == nil || b.checkWorkerSnapshot(code) == "ok") {
			return signalReloaded
		}
	}
	return signalReloading
}

func (b *desktopBridge) handleSignal(ctx context.Context, a signalRequest) desktopReply {
	if b.managed != nil {
		return b.managed.signalIntent(ctx, a)
	}
	reply := idleDesktopReply("ok", "")
	if a.Op == "cancel-signal-probe" {
		b.signal.stop()
	}
	if a.Op == "cancel-signal-probe" || a.Op == "signal-probe-status" {
		reply.Signal = &signalSummary{Probe: b.signal.snapshot()}
		return reply
	}
	s, err := loadSignalSettings(b.dir)
	summary, notice := b.signalSummary(s)
	reply.Signal = &summary
	switch a.Op {
	case "preview-signal-import":
		cfg, missing, e := rendezvous.DecodeBundle([]byte(a.Text))
		if e != nil {
			err = errors.New("配置包无效，请检查格式并移除凭据")
		} else {
			err = nil
			reply.SignalPreview = publicSignalProfiles(signalSettings{cfg: cfg}, signalSummary{DefaultID: cfg.DefaultProfileID}, "")
			if missing != nil {
				reply.SignalPreview.Missing = missing
			}
		}
	case "set-signal-config", "get-signal-config":
		if a.Op == "set-signal-config" {
			// A successful save clears the previous startup diagnostic.
			_, failed := readWorkerStartupError(b.dir)
			s, err = b.saveSignal(a)
			summary, notice = b.signalSummary(s)
			if err == nil && summary.Scope == "service-managed" {
				b.signal.pendingReload = summary.Restart || failed
				if b.signal.pendingReload {
					notice = b.reloadSignal(ctx)
					if notice == signalReloaded {
						summary, _ = b.signalSummary(s)
					}
					reply.RestartBridge = b.worker == nil && notice == signalReloading
				}
			} else if err == nil && summary.Restart && summary.Scope == "user" && b.model != nil && b.worker == nil && !b.activeSessionForServiceChange() && (b.updater == nil || !b.updater.Active()) {
				reply.RestartBridge = true
				notice = "信令配置已保存，正在自动重连…"
			}
			reply.Signal = &summary
		}
		reply.SignalConfig = publicSignalProfiles(s, summary, notice)
	case "export-signal-config":
		if err == nil {
			var data []byte
			if s.v2 != nil {
				data, err = rendezvous.EncodeBundleV2(effectiveSignalV2(*s.v2))
			} else if s.source == "legacy" || s.source == "builtin" {
				data, err = json.MarshalIndent(s.cfg, "", "  ")
			} else {
				data, err = rendezvous.NewProfileStore(b.dir).ExportRedacted()
				// ExportRedacted reads the on-disk snapshot, which can predate
				// a rotation. Only refresh a profile known to have no local token.
				p := findSignal(s.cfg, builtinSignalProfileID)
				if err == nil && p.Mode == rendezvous.ModeSignalServer && p.TokenRef == "" {
					var public rendezvous.ProfileConfig
					if err = json.Unmarshal(data, &public); err == nil {
						data, err = json.MarshalIndent(reconcileBuiltinProfile(public), "", "  ")
					}
				}
			}
			if err != nil {
				err = errSignalConfig
			} else {
				reply.SignalExport = string(data)
			}
		}
	case "probe-signal":
		if err == nil || len(a.Draft) > 0 {
			var probe signalProbeState
			probe, err = b.startSignalProbe(ctx, s, a)
			if err == nil {
				summary.Probe = probe
			}
		}
	}
	if raw, _ := json.Marshal(reply); len(raw) > 768<<10 {
		reply = idleDesktopReply("signal-error", "配置过大，无法在工作台中处理")
	} else if err != nil {
		reply.OK, reply.Code, reply.Message = false, "signal-error", err.Error()
		switch err {
		case errDirectTLS:
			reply.Code = "direct-tls"
		case errBuiltinDestination:
			reply.Code = "builtin-destination"
		}
	}
	return reply
}
