package main

import (
	"encoding/json"
	"errors"
	"os"
	"strings"

	"landremote/internal/assist"
	"landremote/internal/rendezvous"
)

type assistSignal struct {
	origin string
	key    string
	cfg    rendezvous.AssistDialConfig
	v1     rendezvous.SignalProfile
	media  rendezvous.EgressPolicyV2
}

// Assistance uses the default signal destination, without a peer route,
// enrollment token, TURN credential or port-forward from a paired profile.
func resolveAssistSignal(dir string) (assistSignal, error) {
	settings, err := loadSignalSettings(dir)
	if err != nil {
		return assistSignal{}, errSignalConfig
	}
	var s assistSignal
	var signal rendezvous.EgressPolicyV2
	p := findSignal(settings.cfg, settings.cfg.DefaultProfileID)
	if settings.v2 != nil {
		cfg := effectiveSignalV2(*settings.v2)
		for _, profile := range cfg.Profiles {
			if profile.ID != cfg.DefaultProfileID {
				continue
			}
			if profile.ICETransportPolicy == rendezvous.ICEPolicyRelayOnly {
				return assistSignal{}, errors.New("远程协助需要直连，请在「设置 → 网络与信令」中选择允许直连的信令配置")
			}
			p = signalDestinationV1(profile)
			signal, s.media = profile.SignalEgress, profile.MediaEgress
			s.cfg.Policy = singleServerPolicy(signal)
			break
		}
	} else {
		// Match resolveProfileSettings precedence only when profiles are
		// absent. An explicitly empty configuration disables all fallbacks.
		switch settings.source {
		case "none", "builtin":
			if url := strings.TrimSpace(os.Getenv("LANDREMOTE_SIGNAL_URL")); url != "" {
				p = rendezvous.SignalProfile{Mode: rendezvous.ModeSignalServer, URL: url}
			}
			if pin := strings.TrimSpace(os.Getenv("LANDREMOTE_SIGNAL_PIN")); pin != "" {
				p.CertPinSHA256 = pin
			}
		case "legacy":
			if p.CertPinSHA256 == "" {
				p.CertPinSHA256 = strings.TrimSpace(os.Getenv("LANDREMOTE_SIGNAL_PIN"))
			}
		}
		s.v1 = rendezvous.SignalProfile{
			AllowedInterfaces: p.AllowedInterfaces, AllowedCIDRs: p.AllowedCIDRs, AllowProxyTUN: p.AllowProxyTUN,
		}
		s.cfg.Policy = profileDialPolicy{profile: s.v1}
	}
	if p.Mode != rendezvous.ModeSignalServer || p.URL == "" {
		return assistSignal{}, errors.New("请先在「设置 → 网络与信令」中配置信令服务器")
	}
	s.origin, s.cfg.URL, err = assist.CanonicalOrigin(p.URL)
	if err != nil {
		return assistSignal{}, errors.New("远程协助需要有效的 WSS 信令服务器地址")
	}
	if p.CertPinSHA256 != "" {
		if _, err := rendezvous.NormalizePin(p.CertPinSHA256); err != nil {
			return assistSignal{}, errors.New("信令服务器的证书指纹无效")
		}
		s.cfg.CertPin = p.CertPinSHA256
	}
	// Ignore unrelated edits such as a label or a paired device policy.
	key, _ := json.Marshal([]any{s.origin, s.cfg.CertPin, s.v1, signal, s.media})
	s.key = signalDigest(key)
	return s, nil
}
