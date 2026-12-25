package rendezvous

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	wsGUID               = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	wsOpContinuation     = 0x0
	wsOpText             = 0x1
	wsOpBinary           = 0x2
	wsOpClose            = 0x8
	wsOpPing             = 0x9
	wsOpPong             = 0xA
	defaultMaxWSMessage  = 64 << 10
	defaultWSWriteTimout = 5 * time.Second
)

var (
	errWSMessageTooLarge = errors.New("websocket: message exceeds size limit")
	errWSProtocol        = errors.New("websocket: protocol error")
	errWSClosed          = errors.New("websocket: closed")
)

// WSConn is a minimal RFC 6455 WebSocket connection supporting text/binary
// messages, ping/pong keepalives, strict frame masking, and bounded payloads.
type WSConn struct {
	conn       net.Conn
	br         *bufio.Reader
	isClient   bool
	maxMessage int
	writeMu    sync.Mutex
	closeOnce  sync.Once
	closed     chan struct{}
	onPong     func()
}

func newWSConn(conn net.Conn, br *bufio.Reader, isClient bool, maxMessage int) *WSConn {
	if maxMessage <= 0 {
		maxMessage = defaultMaxWSMessage
	}
	if br == nil {
		br = bufio.NewReaderSize(conn, 8192)
	}
	return &WSConn{
		conn:       conn,
		br:         br,
		isClient:   isClient,
		maxMessage: maxMessage,
		closed:     make(chan struct{}),
	}
}

func computeWSAccept(key string) string {
	h := sha1.New()
	h.Write([]byte(strings.TrimSpace(key)))
	h.Write([]byte(wsGUID))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func headerContainsToken(h http.Header, name, token string) bool {
	want := strings.ToLower(token)
	for _, v := range h.Values(name) {
		for _, part := range strings.Split(v, ",") {
			if strings.ToLower(strings.TrimSpace(part)) == want {
				return true
			}
		}
	}
	return false
}

// UpgradeWS upgrades an incoming HTTP/1.1 request to an RFC 6455 WebSocket.
func UpgradeWS(w http.ResponseWriter, r *http.Request, maxMessage int) (*WSConn, error) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return nil, errors.New("websocket: expected GET")
	}
	if !headerContainsToken(r.Header, "Connection", "upgrade") ||
		!headerContainsToken(r.Header, "Upgrade", "websocket") ||
		strings.TrimSpace(r.Header.Get("Sec-WebSocket-Version")) != "13" {
		http.Error(w, "bad websocket upgrade", http.StatusBadRequest)
		return nil, errors.New("websocket: invalid upgrade headers")
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	rawKey, err := base64.StdEncoding.DecodeString(key)
	if err != nil || len(rawKey) != 16 {
		http.Error(w, "bad websocket key", http.StatusBadRequest)
		return nil, errors.New("websocket: invalid Sec-WebSocket-Key")
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return nil, errors.New("websocket: http.Hijacker unsupported")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + computeWSAccept(key) + "\r\n\r\n"
	_ = conn.SetWriteDeadline(time.Now().Add(defaultWSWriteTimout))
	if _, err := io.WriteString(conn, resp); err != nil {
		conn.Close()
		return nil, err
	}
	_ = conn.SetWriteDeadline(time.Time{})
	return newWSConn(conn, rw.Reader, false, maxMessage), nil
}

// DialWS opens an RFC 6455 WebSocket connection to a ws:// or wss:// URL.
func DialWS(ctx context.Context, rawURL string, tlsCfg *tls.Config, maxMessage int) (*WSConn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("websocket: parse url: %w", err)
	}
	if u.Scheme != "wss" && u.Scheme != "ws" {
		return nil, fmt.Errorf("websocket: unsupported scheme %q", u.Scheme)
	}
	host := u.Host
	if _, _, err := net.SplitHostPort(host); err != nil {
		if u.Scheme == "wss" {
			host = net.JoinHostPort(host, "443")
		} else {
			host = net.JoinHostPort(host, "80")
		}
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	var conn net.Conn
	if u.Scheme == "wss" {
		cfg := tlsCfg
		if cfg == nil {
			cfg = &tls.Config{MinVersion: tls.VersionTLS13}
		} else {
			cfg = cfg.Clone()
		}
		if cfg.ServerName == "" && !cfg.InsecureSkipVerify {
			h, _, _ := net.SplitHostPort(host)
			cfg.ServerName = h
		}
		td := &tls.Dialer{NetDialer: dialer, Config: cfg}
		conn, err = td.DialContext(ctx, "tcp", host)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", host)
	}
	if err != nil {
		return nil, err
	}

	var keyBytes [16]byte
	if _, err := rand.Read(keyBytes[:]); err != nil {
		conn.Close()
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(keyBytes[:])
	path := u.RequestURI()
	if path == "" {
		path = "/"
	}
	reqText := fmt.Sprintf(
		"GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		path, u.Host, key,
	)
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	}
	if _, err := io.WriteString(conn, reqText); err != nil {
		conn.Close()
		return nil, err
	}
	br := bufio.NewReaderSize(conn, 8192)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("websocket: handshake response: %w", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		conn.Close()
		return nil, fmt.Errorf("websocket: handshake status %d", resp.StatusCode)
	}
	if !headerContainsToken(resp.Header, "Connection", "upgrade") ||
		!headerContainsToken(resp.Header, "Upgrade", "websocket") ||
		strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Accept")) != computeWSAccept(key) {
		conn.Close()
		return nil, errors.New("websocket: invalid handshake accept")
	}
	_ = conn.SetDeadline(time.Time{})
	return newWSConn(conn, br, true, maxMessage), nil
}

func (c *WSConn) SetOnPong(fn func()) {
	c.onPong = fn
}

func (c *WSConn) SetReadDeadline(t time.Time) error {
	return c.conn.SetReadDeadline(t)
}

func (c *WSConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		close(c.closed)
		_ = c.writeControl(wsOpClose, []byte{0x03, 0xe8}) // 1000 normal closure
		err = c.conn.Close()
	})
	return err
}

func (c *WSConn) WriteText(payload []byte) error {
	if len(payload) > c.maxMessage {
		return errWSMessageTooLarge
	}
	return c.writeFrame(wsOpText, payload)
}

func (c *WSConn) WritePing(payload []byte) error {
	if len(payload) > 125 {
		payload = payload[:125]
	}
	return c.writeControl(wsOpPing, payload)
}

func (c *WSConn) writeControl(opcode byte, payload []byte) error {
	if len(payload) > 125 {
		return errWSProtocol
	}
	return c.writeFrame(opcode, payload)
}

func (c *WSConn) writeFrame(opcode byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	var hdr [14]byte
	hdr[0] = 0x80 | (opcode & 0x0f) // FIN=1
	n := 2
	maskBit := byte(0)
	if c.isClient {
		maskBit = 0x80
	}
	l := len(payload)
	switch {
	case l <= 125:
		hdr[1] = maskBit | byte(l)
	case l <= 65535:
		hdr[1] = maskBit | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(l))
		n = 4
	default:
		hdr[1] = maskBit | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(l))
		n = 10
	}
	var maskKey [4]byte
	var out []byte
	if c.isClient {
		if _, err := rand.Read(maskKey[:]); err != nil {
			return err
		}
		copy(hdr[n:n+4], maskKey[:])
		n += 4
		out = make([]byte, n+l)
		copy(out[:n], hdr[:n])
		for i := 0; i < l; i++ {
			out[n+i] = payload[i] ^ maskKey[i&3]
		}
	} else {
		out = make([]byte, n+l)
		copy(out[:n], hdr[:n])
		copy(out[n:], payload)
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(defaultWSWriteTimout))
	_, err := c.conn.Write(out)
	_ = c.conn.SetWriteDeadline(time.Time{})
	return err
}

// ReadMessage reads a complete text or binary WebSocket message, handling
// control frames (ping/pong/close) and RFC 6455 fragmentation transparently.
func (c *WSConn) ReadMessage() ([]byte, error) {
	var assembled []byte
	inFrag := false
	for {
		fin, opcode, payload, err := c.readFrame()
		if err != nil {
			return nil, err
		}
		switch opcode {
		case wsOpPing:
			_ = c.writeControl(wsOpPong, payload)
			continue
		case wsOpPong:
			if c.onPong != nil {
				c.onPong()
			}
			continue
		case wsOpClose:
			_ = c.Close()
			return nil, errWSClosed
		case wsOpText, wsOpBinary:
			if inFrag {
				return nil, errWSProtocol
			}
			if fin {
				return payload, nil
			}
			inFrag = true
			assembled = append(assembled[:0], payload...)
		case wsOpContinuation:
			if !inFrag {
				return nil, errWSProtocol
			}
			if len(assembled)+len(payload) > c.maxMessage {
				return nil, errWSMessageTooLarge
			}
			assembled = append(assembled, payload...)
			if fin {
				return assembled, nil
			}
		default:
			return nil, errWSProtocol
		}
	}
}

func (c *WSConn) readFrame() (bool, byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
		return false, 0, nil, err
	}
	if hdr[0]&0x70 != 0 { // RSV1..3 must be 0
		return false, 0, nil, errWSProtocol
	}
	fin := hdr[0]&0x80 != 0
	opcode := hdr[0] & 0x0f
	masked := hdr[1]&0x80 != 0
	if c.isClient && masked {
		return false, 0, nil, errWSProtocol
	}
	if !c.isClient && !masked {
		return false, 0, nil, errWSProtocol
	}
	isControl := opcode&0x08 != 0
	if isControl && !fin {
		return false, 0, nil, errWSProtocol
	}
	length := uint64(hdr[1] & 0x7f)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		if ext[0]&0x80 != 0 {
			return false, 0, nil, errWSProtocol
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	if isControl && length > 125 {
		return false, 0, nil, errWSProtocol
	}
	if length > uint64(c.maxMessage) {
		return false, 0, nil, errWSMessageTooLarge
	}
	var maskKey [4]byte
	if masked {
		if _, err := io.ReadFull(c.br, maskKey[:]); err != nil {
			return false, 0, nil, err
		}
	}
	payload := make([]byte, length)
	if length > 0 {
		if _, err := io.ReadFull(c.br, payload); err != nil {
			return false, 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= maskKey[i&3]
			}
		}
	}
	return fin, opcode, payload, nil
}
