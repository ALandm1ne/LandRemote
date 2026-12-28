package main

import (
	"encoding/json"
	"slices"
	"strings"
	"sync"

	"landremote/internal/rendezvous"
)

const builtinSignalProfileID = "builtin-default"

// Injected at release build time via -ldflags; empty in public source.
var (
	defaultSignalURL     = ""
	defaultSignalCertPin = ""
	defaultSignalToken   = ""
)

type builtinSignalKey struct{ url, pin, token string }

var builtinSignalCache struct {
	sync.Mutex
	key     builtinSignalKey
	profile rendezvous.SignalProfile
	token   string
	ok      bool
}

func builtinDefaultSignalProfile() (rendezvous.SignalProfile, string, bool) {
	cache := &builtinSignalCache
	cache.Lock()
	defer cache.Unlock()
	key := builtinSignalKey{defaultSignalURL, defaultSignalCertPin, defaultSignalToken}
	if cache.key != key {
		cache.profile, cache.token, cache.ok = buildBuiltinSignalProfile(key)
		cache.key = key
	}
	return cache.profile, cache.token, cache.ok
}

func buildBuiltinSignalProfile(key builtinSignalKey) (rendezvous.SignalProfile, string, bool) {
	url := strings.TrimSpace(key.url)
	pin := strings.TrimSpace(key.pin)
	tok := strings.TrimSpace(key.token)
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

// The caller owns the loaded profile slice. A local token is bound to its
// exact saved destination and must never follow a built-in rotation.
func reconcileBuiltinProfile(cfg rendezvous.ProfileConfig) rendezvous.ProfileConfig {
	bp, _, ok := builtinDefaultSignalProfile()
	if !ok {
		return cfg
	}
	for i := range cfg.Profiles {
		p := &cfg.Profiles[i]
		if p.ID == builtinSignalProfileID && p.Mode == rendezvous.ModeSignalServer && p.TokenRef == "" {
			p.URL, p.TLSPolicy = bp.URL, bp.TLSPolicy
			p.CertPinSHA256, p.TokenRequired = bp.CertPinSHA256, bp.TokenRequired
			break
		}
	}
	return cfg
}

func builtinTokenFor(p rendezvous.SignalProfile) (string, bool) {
	bp, btok, ok := builtinDefaultSignalProfile()
	if !ok || btok == "" || p.TokenRef != "" || !p.TokenRequired || !sameSignalDestination(bp, p) {
		return "", false
	}
	return btok, true
}

// Keep the committed snapshot intact for rollback and credential bindings.
// Apply binary defaults only to a separate routing or export projection.
func effectiveSignalV2(cfg rendezvous.ProfileConfigV2) rendezvous.ProfileConfigV2 {
	bp, _, ok := builtinDefaultSignalProfile()
	if !ok {
		return cfg
	}
	for i, p := range cfg.Profiles {
		if p.ID == bp.ID && p.Mode == bp.Mode && p.TokenRef == "" {
			cfg.Profiles = slices.Clone(cfg.Profiles)
			p.URL, p.TLSPolicy = bp.URL, bp.TLSPolicy
			p.CertPinSHA256, p.TokenRequired = bp.CertPinSHA256, bp.TokenRequired
			cfg.Profiles[i] = p
			break
		}
	}
	return cfg
}

func signalDestinationV1(p rendezvous.SignalProfileV2) rendezvous.SignalProfile {
	return rendezvous.SignalProfile{ID: p.ID, Mode: p.Mode, URL: p.URL, TLSPolicy: p.TLSPolicy,
		CertPinSHA256: p.CertPinSHA256, TokenRequired: p.TokenRequired, TokenRef: p.TokenRef}
}
