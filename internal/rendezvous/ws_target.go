package rendezvous

import (
	"errors"
	"net"
	"net/url"
	"strings"
)

// CanonicalDialTarget separates the network target from the HTTP authority
// and the unbracketed TLS server name, including for IPv6 without a port.
func CanonicalDialTarget(u *url.URL) (dialAddr, httpHost, tlsServerName string, err error) {
	invalid := errors.New("websocket: invalid target")
	if u == nil || u.User != nil || u.Opaque != "" || u.Fragment != "" || u.RawQuery != "" || u.ForceQuery ||
		(u.Scheme != "wss" && u.Scheme != "ws") || !validEndpointHost(u.Hostname()) {
		return "", "", "", invalid
	}
	host, port := u.Hostname(), u.Port()
	authority := host
	if port != "" {
		if !validEndpointPort(port) {
			return "", "", "", invalid
		}
		authority = net.JoinHostPort(host, port)
	} else {
		if strings.Contains(host, ":") {
			authority = "[" + host + "]"
		}
		port = "443"
		if u.Scheme == "ws" {
			port = "80"
		}
	}
	if authority != u.Host {
		return "", "", "", invalid
	}
	return net.JoinHostPort(host, port), authority, host, nil
}
