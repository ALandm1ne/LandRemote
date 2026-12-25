package main

import (
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"golang.org/x/sys/windows/registry"
)

func systemUpdateProxy(req *http.Request) (*url.URL, error) {
	// Re-read on each request so a running desktop bridge follows proxy toggles.
	key, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Internet Settings`, registry.QUERY_VALUE)
	if err != nil {
		return nil, nil
	}
	defer key.Close()
	enabled, _, _ := key.GetIntegerValue("ProxyEnable")
	server, _, _ := key.GetStringValue("ProxyServer")
	override, _, _ := key.GetStringValue("ProxyOverride")
	return parseWindowsProxy(enabled != 0, server, override, req.URL)
}

func parseWindowsProxy(enabled bool, server, override string, target *url.URL) (*url.URL, error) {
	server = strings.TrimSpace(server)
	if !enabled || server == "" || target == nil || target.Hostname() == "" || bypassWindowsProxy(override, target) {
		return nil, nil
	}
	if !strings.Contains(server, "=") {
		return windowsProxyURL(strings.TrimSuffix(server, ";"), "http"), nil
	}

	// The key selects a destination protocol. Even HTTPS destinations normally
	// use an HTTP CONNECT proxy unless the proxy URL specifies another scheme.
	proxies := make(map[string]*url.URL)
	for entry := range strings.SplitSeq(server, ";") {
		protocol, address, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		protocol = strings.ToLower(strings.TrimSpace(protocol))
		scheme := "http"
		if protocol == "socks" {
			scheme = "socks5"
		}
		if proxy := windowsProxyURL(address, scheme); proxy != nil {
			proxies[protocol] = proxy
		}
	}
	for _, protocol := range []string{strings.ToLower(target.Scheme), "http", "socks"} {
		if proxy := proxies[protocol]; proxy != nil {
			return proxy, nil
		}
	}
	return nil, nil
}

func windowsProxyURL(address, defaultScheme string) *url.URL {
	address = strings.TrimSpace(address)
	if !strings.Contains(address, "://") {
		address = defaultScheme + "://" + address
	}
	proxy, err := url.Parse(address)
	if err != nil || proxy.Hostname() == "" || strings.ContainsAny(proxy.Hostname(), ";=*,") ||
		proxy.User != nil || proxy.RawQuery != "" || proxy.ForceQuery || proxy.Fragment != "" ||
		(proxy.Path != "" && proxy.Path != "/") {
		return nil
	}
	switch proxy.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil
	}
	if port, err := strconv.ParseUint(proxy.Port(), 10, 16); err != nil || port == 0 {
		return nil
	}
	return proxy
}

func bypassWindowsProxy(override string, target *url.URL) bool {
	host, port := strings.ToLower(target.Hostname()), target.Port()
	if port == "" {
		switch strings.ToLower(target.Scheme) {
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	}
	for entry := range strings.SplitSeq(override, ";") {
		pattern := strings.ToLower(strings.TrimSpace(entry))
		if pattern == "<local>" {
			ip := net.ParseIP(host)
			if ip.IsLoopback() || (ip == nil && !strings.Contains(host, ".")) {
				return true
			}
			continue
		}
		if name, p, err := net.SplitHostPort(pattern); err == nil {
			if p != port {
				continue
			}
			pattern = name
		}
		if pattern == host || pattern == "["+host+"]" {
			return true
		}
		if matched, _ := path.Match(pattern, host); matched {
			return true
		}
	}
	return false
}
