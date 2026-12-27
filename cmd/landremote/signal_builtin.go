package main

import (
	"encoding/json"
	"strings"

	"landremote/internal/rendezvous"
)

const builtinSignalProfileID = "builtin-default"

// Injected at release build time via -ldflags; empty in public source.
var (
	defaultSignalURL     = ""
	defaultSignalCertPin = ""
	defaultSignalToken   = ""
)

func builtinDefaultSignalProfile() (rendezvous.SignalProfile, string, bool) {
	url := strings.TrimSpace(defaultSignalURL)
	pin := strings.TrimSpace(defaultSignalCertPin)
	tok := strings.TrimSpace(defaultSignalToken)
	if url == "" {
		return rendezvous.SignalProfile{}, "", false
	}
	p := rendezvous.SignalProfile{
		ID:            builtinSignalProfileID,
		Name:          "默认内测信令",
		Mode:          rendezvous.ModeSignalServer,
		URL:           url,
		TLSPolicy:     rendezvous.TLSSystemCA,
		TokenRequired: tok != "",
	}
	if pin != "" {
		p.TLSPolicy = rendezvous.TLSPinnedCert
		p.CertPinSHA256 = strings.ToLower(pin)
	}
	raw, err := json.Marshal(rendezvous.ProfileConfig{
		Version:          1,
		DefaultProfileID: p.ID,
		Profiles:         []rendezvous.SignalProfile{p},
	})
	if err != nil {
		return rendezvous.SignalProfile{}, "", false
	}
	cfg, _, err := rendezvous.DecodeBundle(raw)
	if err != nil || len(cfg.Profiles) != 1 {
		return rendezvous.SignalProfile{}, "", false
	}
	return cfg.Profiles[0], tok, true
}

func builtinTokenFor(p rendezvous.SignalProfile) (string, bool) {
	bp, btok, ok := builtinDefaultSignalProfile()
	if !ok || btok == "" || p.TokenRef != "" || !p.TokenRequired || !sameSignalDestination(bp, p) {
		return "", false
	}
	return btok, true
}
