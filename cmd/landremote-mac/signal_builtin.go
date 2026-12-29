//go:build darwin || linux

package main

import (
	"errors"
	"strings"

	rv "landremote/internal/rendezvous"
)

// Optional release defaults, set by the linker and never saved to disk.
var defaultSignalURL, defaultSignalCertPin, defaultSignalToken string

func signalConfig(address, pin, token string) (rv.ClientConfig, error) {
	address = strings.TrimSpace(address)
	if !rv.ValidSignalURL(address) {
		return rv.ClientConfig{}, errors.New("请填写完整的 wss:// 信令地址，不能包含凭据或查询参数。")
	}
	pin = strings.TrimSpace(pin)
	if pin != "" {
		if _, err := rv.NormalizePin(pin); err != nil {
			return rv.ClientConfig{}, errors.New("证书指纹格式不正确，需要 SHA-256。")
		}
	}
	return rv.ClientConfig{URL: address, CertPin: pin, Token: strings.TrimSpace(token)}, nil
}

func builtinSignalConfig() (rv.ClientConfig, bool) {
	if !strings.HasPrefix(strings.TrimSpace(defaultSignalURL), "wss://") {
		return rv.ClientConfig{}, false
	}
	cfg, err := signalConfig(defaultSignalURL, defaultSignalCertPin, defaultSignalToken)
	return cfg, err == nil
}

func pairingSignalConfig(q request) (rv.ClientConfig, error) {
	// Select the whole built-in profile or none of it. Even a manually
	// entered copy of the built-in URL must use only supplied credentials.
	if strings.TrimSpace(q.Address) == "" && q.Pin == "" && q.Token == "" {
		if cfg, ok := builtinSignalConfig(); ok {
			return cfg, nil
		}
	}
	return signalConfig(q.Address, q.Pin, q.Token)
}
