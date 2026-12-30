package assist

import (
	"crypto/sha256"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

var errOrigin = errors.New("assist: invalid signaling origin")

// CanonicalOrigin maps a WSS signal profile or endpoint to the authority
// bound into the authentication transcript and its assist WebSocket URL.
func CanonicalOrigin(rawURL string) (origin, assistWSURL string, err error) {
	return canonicalOrigin(rawURL, false)
}

// CanonicalOriginForTest also permits plaintext numeric loopback fixtures.
func CanonicalOriginForTest(rawURL string) (origin, assistWSURL string, err error) {
	return canonicalOrigin(rawURL, true)
}

func canonicalOrigin(raw string, test bool) (string, string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Opaque != "" || u.Host == "" ||
		u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") || u.RawPath != "" ||
		strings.HasSuffix(u.Host, ":") {
		return "", "", errOrigin
	}
	switch u.Path {
	case "", "/", "/v1/ws", "/v1/assist/ws":
	default:
		return "", "", errOrigin
	}
	host, port := u.Hostname(), u.Port()
	if u.Scheme != "wss" && !(test && u.Scheme == "ws" && port != "" &&
		(host == "127.0.0.1" || host == "::1")) {
		return "", "", errOrigin
	}

	bracketed := strings.HasPrefix(u.Host, "[")
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Zone() != "" || ip.Is6() != bracketed {
			return "", "", errOrigin
		}
		host = ip.String()
	} else {
		host = strings.TrimSuffix(host, ".")
		if bracketed || !validDNSName(host) {
			return "", "", errOrigin
		}
		host = strings.ToLower(host)
	}
	if port == "" {
		port = "443"
	}
	p, err := strconv.ParseUint(port, 10, 16)
	if err != nil || p == 0 {
		return "", "", errOrigin
	}
	origin := u.Scheme + "://" + net.JoinHostPort(host, strconv.Itoa(int(p)))
	return origin, origin + "/v1/assist/ws", nil
}

// Match the signal profile's ASCII DNS grammar. Do not treat ambiguous
// numeric address spellings as DNS names or fold non-ASCII characters.
func validDNSName(host string) bool {
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	numeric := true
	for label := range strings.SplitSeq(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
		if strings.HasPrefix(label, "0x") || strings.HasPrefix(label, "0X") {
			numeric = numeric && strings.Trim(label[2:], "0123456789abcdefABCDEF") == ""
		} else {
			numeric = numeric && strings.Trim(label, "0123456789") == ""
		}
	}
	return !numeric
}

// RouteKey takes the canonical origin and normalized nine-digit ID.
func RouteKey(origin, assistID string) [32]byte {
	return sha256.Sum256([]byte("landremote/assist/v1/slot|" + origin + "|" + assistID))
}
