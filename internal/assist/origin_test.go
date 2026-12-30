package assist

import (
	"crypto/sha256"
	"strings"
	"testing"
)

func TestCanonicalOrigin(t *testing.T) {
	for raw, want := range map[string]string{
		"wss://Example.COM":                    "wss://example.com:443",
		"WSS://Signal.Test.:00443/v1/ws":       "wss://signal.test:443",
		"wss://192.0.2.3:8443/":                "wss://192.0.2.3:8443",
		"wss://[2001:0DB8::0001]/v1/assist/ws": "wss://[2001:db8::1]:443",
		"wss://[::1]:9000":                     "wss://[::1]:9000",
	} {
		origin, ws, err := CanonicalOrigin(raw)
		if err != nil || origin != want || ws != want+"/v1/assist/ws" {
			t.Errorf("CanonicalOrigin(%q) = %q, %q, %v", raw, origin, ws, err)
		}
	}
	for _, raw := range []string{
		"", "wss:", "https://host", "wss://", "wss://user@host", "wss://x:pw@host", "wss://host:0", "wss://host:", "wss://host:65536",
		"wss://host?", "wss://host?q=1", "wss://host#", "wss://host/#frag", "wss://host/other", "wss://host/v1/ws/", "wss://host/v1%2fws",
		"wss://::1", "wss://[localhost]", "wss://[127.0.0.1]", "wss://[fe80::1%25eth0]", "wss://999.1.2.3", "wss://127.1", "wss://0x7f000001",
		"wss://K.test", "wss://域名", "wss://.a", "wss://a..b", "wss://bad_name", "wss://a-.b", "wss://" + strings.Repeat("a", 64),
		"ws://localhost:1234", "ws://127.0.0.2:1234", "ws://127.0.0.1", "ws://[::1]", "ws://example.org:80",
	} {
		if _, _, err := CanonicalOriginForTest(raw); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
	for _, raw := range []string{"ws://127.0.0.1:1234", "ws://[::1]:5678"} {
		if _, _, err := CanonicalOrigin(raw); err == nil {
			t.Errorf("permitted plaintext %q", raw)
		}
		if got, _, err := CanonicalOriginForTest(raw + "/v1/ws"); err != nil || got != raw {
			t.Errorf("loopback %q got %q, %v", raw, got, err)
		}
	}
	if RouteKey("wss://a:443", "001002003") != sha256.Sum256([]byte("landremote/assist/v1/slot|wss://a:443|001002003")) {
		t.Fatal("route encoding changed")
	}
}
