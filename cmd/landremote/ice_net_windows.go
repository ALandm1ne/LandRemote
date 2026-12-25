package main

import (
	"errors"
	"net"
	"net/netip"
	"strings"
	"syscall"
	"time"

	"github.com/pion/transport/v5"
	"github.com/pion/transport/v5/stdnet"
	"github.com/pion/webrtc/v4"
	"golang.org/x/sys/windows"
)

func (s *candidateSet) iceServers() ([]webrtc.ICEServer, error) {
	var servers []webrtc.ICEServer
	for _, spec := range s.servers {
		server := webrtc.ICEServer{Username: spec.Username}
		if spec.TURN() {
			if spec.CredentialRef == "" && !spec.CredentialRequired {
				continue
			}
			secret, err := readBoundSecret(s.dir, spec.CredentialRef, iceBinding(s.profileID, spec))
			if err != nil {
				return nil, errors.New("无法读取 TURN 密码，请重新输入")
			}
			server.Credential = secret
		}
		for _, raw := range spec.URLs {
			if !spec.TURN() {
				// Pion only gathers UDP Binding candidates. Never downgrade
				// a request for TCP or secure STUN to cleartext UDP.
				if strings.HasPrefix(raw, "stun:") && strings.HasSuffix(raw, "?transport=tcp") {
					continue
				}
				raw, _, _ = strings.Cut(raw, "?")
			}
			server.URLs = append(server.URLs, raw)
		}
		if len(server.URLs) > 0 {
			servers = append(servers, server)
		}
	}
	return servers, nil
}

// Pion opens additional sockets outside the host UDP mux for STUN and TURN.
// Pin those sockets too, including TURN/TLS dials with no source specified.
type iceNet struct {
	*stdnet.Net
	set *candidateSet
}

func newICENet(s *candidateSet) (*iceNet, error) {
	n, err := stdnet.NewNet()
	if err != nil {
		return nil, err
	}
	return &iceNet{n, s}, nil
}

var errICEInterface = errors.New("candidate: no approved ICE interface")

func (n *iceNet) ListenUDP(_ string, addr *net.UDPAddr) (transport.UDPConn, error) {
	a, ok := n.set.binding(addr.AddrPort().Addr().Unmap())
	if !ok {
		return nil, errICEInterface
	}
	return listenBoundUDP(endpoint{IP: a.IP, Index: a.index}, uint16(addr.Port))
}
func (n *iceNet) ListenPacket(network, address string) (net.PacketConn, error) {
	addr, err := net.ResolveUDPAddr(network, address)
	if err != nil {
		return nil, err
	}
	return n.ListenUDP(network, addr)
}

func (n *iceNet) dial(network string, remote netip.AddrPort) (net.Conn, error) {
	for _, a := range n.set.local {
		if a.IP.Is4() != remote.Addr().Unmap().Is4() {
			continue
		}
		src := netip.AddrPortFrom(a.IP, 0)
		d := net.Dialer{Timeout: 3 * time.Second, LocalAddr: net.UDPAddrFromAddrPort(src)}
		if strings.HasPrefix(network, "tcp") {
			d.LocalAddr = net.TCPAddrFromAddrPort(src)
		}
		d.Control = func(_, _ string, raw syscall.RawConn) error {
			if a.IP.Is4() {
				return bindUnicastIF(raw, a.index)
			}
			var sockErr error
			if err := raw.Control(func(fd uintptr) {
				sockErr = windows.SetsockoptInt(windows.Handle(fd), windows.IPPROTO_IPV6, 31, a.index)
			}); err != nil {
				return err
			}
			return sockErr
		}
		if c, err := d.Dial(network, remote.String()); err == nil {
			return c, nil
		}
	}
	return nil, errICEInterface
}
func (n *iceNet) DialTCP(network string, _, remote *net.TCPAddr) (transport.TCPConn, error) {
	c, err := n.dial(network, remote.AddrPort())
	if err != nil {
		return nil, err
	}
	return c.(*net.TCPConn), nil
}
func (n *iceNet) DialUDP(network string, _, remote *net.UDPAddr) (transport.UDPConn, error) {
	c, err := n.dial(network, remote.AddrPort())
	if err != nil {
		return nil, err
	}
	return c.(*net.UDPConn), nil
}
