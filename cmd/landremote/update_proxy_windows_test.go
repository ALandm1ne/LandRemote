package main

import (
	"errors"
	"net/http"
	"net/url"
	"testing"
)

func TestParseWindowsProxy(t *testing.T) {
	const (
		api         = "https://api.example.com/releases/latest"
		global      = "proxy.example:7897"
		direct      = ""
		httpProxy   = "http://proxy.example:7897"
		perProtocol = "http=one:8080; HTTPS = two:8443; socks=three:1080"
	)
	for _, tc := range []struct {
		name                           string
		enabled                        bool
		server, override, target, want string
	}{
		{"disabled", false, global, "", api, direct},
		{"blank", true, "  ", "", api, direct},
		{"global", true, " proxy.example:7897 ", "", api, httpProxy},
		{"explicit TLS", true, "https://proxy.example:8443", "", api, "https://proxy.example:8443"},
		{"explicit SOCKS", true, "socks5h://[::1]:1080", "", api, "socks5h://[::1]:1080"},
		{"https", true, perProtocol, "", api, "http://two:8443"},
		{"http", true, perProtocol, "", "http://api.example.com", "http://one:8080"},
		{"http fallback", true, "socks=three:1080;http=one:8080", "", api, "http://one:8080"},
		{"socks fallback", true, "socks=three:1080", "", api, "socks5://three:1080"},
		{"invalid entry skipped", true, "https=ftp://bad:80;http=one:8080", "", api, "http://one:8080"},
		{"unrelated protocol", true, "ftp=one:21", "", api, direct},
		{"exact", true, global, "other.example; API.EXAMPLE.COM ", api, direct},
		{"wildcard", true, global, "*.EXAMPLE.com", api, direct},
		{"boundary", true, global, "*.example.com", "https://notexample.com", httpProxy},
		{"IP wildcard", true, global, "10.*", "https://10.2.3.4", direct},
		{"implicit port", true, global, "*.example.com:443", api, direct},
		{"explicit port", true, global, "api.example.com:8443", "https://api.example.com:8443", direct},
		{"other port", true, global, "api.example.com:80", api, httpProxy},
		{"local name", true, global, "<LOCAL>", "https://intranet", direct},
		{"localhost", true, global, "<local>", "https://localhost", direct},
		{"loopback", true, global, "<local>", "https://127.0.0.1", direct},
		{"IPv6 loopback", true, global, "<local>", "https://[::1]", direct},
		{"IPv6 address", true, global, "<local>", "https://[2001:db8::1]", httpProxy},
		{"public name", true, global, "<local>", api, httpProxy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, err := url.Parse(tc.target)
			if err != nil {
				t.Fatal(err)
			}
			proxy, err := parseWindowsProxy(tc.enabled, tc.server, tc.override, target)
			if err != nil || (proxy == nil) != (tc.want == direct) || proxy != nil && proxy.String() != tc.want {
				t.Fatalf("proxy = %v, %v, want %q", proxy, err, tc.want)
			}
		})
	}
	target, _ := url.Parse(api)
	for _, server := range []string{"http://:80", "ftp://host:21", "file:///path", "not a proxy", "host:-1",
		"host:0", "host:65536", "http://user:secret@host:80", "https=host:80/path", "https=;socks=://",
		"invalid;host:8080", "https==host:8080", "*:7897"} {
		if proxy, err := parseWindowsProxy(true, server, "", target); err != nil || proxy != nil {
			t.Errorf("malformed proxy should be ignored: %q", server)
		}
	}
}

func TestUpdateProxyPrecedence(t *testing.T) {
	req, _ := http.NewRequest(http.MethodGet, "https://api.example.com", nil)
	env, _ := url.Parse("http://env.example:8080")
	// Inject the two sources to avoid Go's process-wide environment cache and real HKCU settings.
	reads := 0
	system := func(r *http.Request) (*url.URL, error) {
		reads++
		return parseWindowsProxy(true, "system.example:7897", "", r.URL)
	}
	if got, err := updateProxyWithFallback(http.ProxyURL(env), system)(req); err != nil || got != env || reads != 0 {
		t.Fatal("environment proxy did not take precedence")
	}
	envErr := errors.New("environment proxy error")
	failed := func(*http.Request) (*url.URL, error) { return nil, envErr }
	if _, err := updateProxyWithFallback(failed, system)(req); err != envErr || reads != 0 {
		t.Fatal("environment error should not fall back")
	}
	got, err := updateProxyWithFallback(http.ProxyURL(nil), system)(req)
	if err != nil || got == nil || got.Host != "system.example:7897" || reads != 1 {
		t.Fatal("missing system proxy fallback")
	}
}
