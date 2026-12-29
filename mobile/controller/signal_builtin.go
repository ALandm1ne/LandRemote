package controller

import (
	"encoding/json"
	"net"
	"strconv"
	"strings"

	"landremote/internal/rendezvous"
)

// Optional -ldflags "-X landremote/mobile/controller.defaultSignalURL=...".
// Build-time values are part of the application binary.
var (
	defaultSignalURL     string
	defaultSignalCertPin string
	defaultSignalToken   string
)

func (s *mobileStore) activeSignal() (signalSettings, string, error) {
	signalMu.Lock()
	cfg, err := s.readSignal()
	signalMu.Unlock()
	if err != nil {
		return signalSettings{}, "", err
	}
	if cfg.URL != "" {
		return cfg, "custom", nil
	}
	builtin := signalSettings{URL: defaultSignalURL, CertPin: defaultSignalCertPin}
	if strings.HasPrefix(builtin.URL, "wss://") && builtin.valid(defaultSignalToken != "") && validToken(defaultSignalToken) {
		return builtin, "builtin", nil
	}
	return signalSettings{}, "none", nil
}

func (s *mobileStore) signalSummary() string {
	cfg, source, err := s.activeSignal()
	if err != nil {
		return failure(err)
	}
	summary := struct {
		Source   string `json:"source"`
		URL      string `json:"url"`
		CertPin  string `json:"cert_pin"`
		HasToken bool   `json:"has_token"`
	}{source, cfg.URL, cfg.CertPin, cfg.TokenRef != "" || source == "builtin" && defaultSignalToken != ""}
	data, _ := json.Marshal(map[string]any{"ok": true, "signal": summary})
	return string(data)
}

// Import only public endpoint data. Desktop policy, credential references,
// listeners and peer bindings do not grant mobile network authority.
func importedSignal(bundle []byte) (signalSettings, error) {
	var selected signalSettings
	choose := func(id, preferred, mode, url, pin string, endpoints []rendezvous.EndpointV2) {
		if selected.URL != "" && id != preferred {
			return
		}
		switch mode {
		case rendezvous.ModeSignalServer:
			selected = signalSettings{URL: url, CertPin: pin}
		case rendezvous.ModeDirectEndpoint:
			if len(endpoints) > 0 {
				ep := endpoints[0]
				addr := net.JoinHostPort(ep.Host, strconv.Itoa(int(ep.Port)))
				selected = signalSettings{URL: ep.Transport + "://" + addr, CertPin: ep.CertPinSHA256, TLSName: ep.TLSName}
			}
		}
	}
	if cfg, err := rendezvous.DecodeBundleV2(bundle); err == nil {
		for _, p := range cfg.Profiles {
			choose(p.ID, cfg.DefaultProfileID, p.Mode, p.URL, p.CertPinSHA256, p.Endpoints)
		}
	} else {
		legacy, _, err := rendezvous.DecodeBundle(bundle)
		if err != nil {
			return signalSettings{}, errInvalidRequest
		}
		for _, p := range legacy.Profiles {
			var endpoints []rendezvous.EndpointV2
			if len(p.Endpoints) > 0 {
				ep := p.Endpoints[0]
				endpoints = []rendezvous.EndpointV2{{Host: ep.Host, Port: uint16(ep.Port), Transport: ep.Transport}}
			}
			choose(p.ID, legacy.DefaultProfileID, p.Mode, p.URL, p.CertPinSHA256, endpoints)
		}
	}
	if !selected.valid(false) {
		return signalSettings{}, errInvalidRequest
	}
	return selected, nil
}
