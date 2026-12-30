package rendezvous

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"landremote/internal/assist"
)

var (
	ErrAssistUnavailable = errors.New("assist_unavailable")
	ErrAssistRateLimited = errors.New("assist_rate_limited")
	ErrAssistUnsupported = errors.New("assist_unsupported")
	ErrAssistSlotLocked  = errors.New("assist_slot_locked")
)

// AssistDialConfig uses the same endpoint, certificate pin and egress
// policy as ordinary signaling. The directory never receives a code or ID.
type AssistDialConfig struct {
	URL     string
	CertPin string
	Policy  DialPolicy
	Route   [32]byte
	Attempt [16]byte      // helper only, randomly generated if zero
	TTL     time.Duration // host only, whole seconds, defaults to two minutes
}

type AssistHostClient struct{ client *assistClient }
type AssistAttempt struct{ stream *assistStream }
type AssistHelperClient struct{ stream *assistStream }

// DialAssistHost publishes a slot. The context owns the connection, including
// automatic refreshes and any subsequently consumed session.
func DialAssistHost(ctx context.Context, cfg AssistDialConfig) (*AssistHostClient, error) {
	if cfg.TTL == 0 {
		cfg.TTL = 2 * time.Minute
	}
	if cfg.TTL < time.Minute || cfg.TTL > 24*time.Hour || cfg.TTL%time.Second != 0 {
		return nil, errors.New("assist: invalid slot TTL")
	}
	c, err := dialAssist(ctx, cfg, assistMessage{Type: "create", TTL: int(cfg.TTL / time.Second)})
	if err != nil {
		return nil, err
	}
	go c.refreshLoop(cfg.TTL / 2)
	return &AssistHostClient{client: c}, nil
}

// DialAssistHelper returns only after the directory reserves the requested
// route. The context owns the connection until Close.
func DialAssistHelper(ctx context.Context, cfg AssistDialConfig) (*AssistHelperClient, error) {
	if cfg.Attempt == [16]byte{} {
		if _, err := rand.Read(cfg.Attempt[:]); err != nil {
			return nil, err
		}
	}
	c, err := dialAssist(ctx, cfg, assistMessage{Type: "join", Attempt: base64.RawURLEncoding.EncodeToString(cfg.Attempt[:])})
	if err != nil {
		return nil, err
	}
	return &AssistHelperClient{stream: c.current}, nil
}

func (h *AssistHostClient) Close() error {
	h.client.shutdown(net.ErrClosed)
	return nil
}

// AcceptAttempt returns each live reservation at most once. A locked slot
// returns ErrAssistSlotLocked so the caller can rotate its verification code.
func (h *AssistHostClient) AcceptAttempt(ctx context.Context) (*AssistAttempt, error) {
	c := h.client
	c.mu.Lock()
	defer c.mu.Unlock()
	for {
		if c.err != nil {
			return nil, c.err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if s := c.current; s != nil {
			if s.consumed {
				return nil, ErrAssistUnavailable
			}
			if !s.accepted && s.command == "" {
				s.accepted = true
				return &AssistAttempt{stream: s}, nil
			}
		}
		c.waitLocked(ctx)
	}
}

func (a *AssistAttempt) Attempt() [16]byte { return a.stream.id }
func (a *AssistAttempt) Conn() net.Conn    { return a.stream }
func (a *AssistAttempt) Close() error      { return a.stream.Close() }

// Consume detaches the authenticated session from the directory.
func (a *AssistAttempt) Consume(ctx context.Context) error {
	return a.stream.resolve(ctx, "consume")
}

// Release declines the reservation. It waits for the server's acknowledgement
// or ErrAssistSlotLocked, including when Conn().Close() already requested it.
func (a *AssistAttempt) Release(ctx context.Context) error {
	return a.stream.resolve(ctx, "release")
}

func (h *AssistHelperClient) Attempt() [16]byte { return h.stream.id }
func (h *AssistHelperClient) Conn() net.Conn    { return h.stream }
func (h *AssistHelperClient) Close() error      { return h.stream.Close() }
func (h *AssistHelperClient) WaitConsumed(ctx context.Context) error {
	return h.stream.resolve(ctx, "consume")
}

type assistClient struct {
	ws    *WSConn
	host  bool
	route string
	ttl   int

	mu         sync.Mutex
	current    *assistStream
	out        []assistMessage
	refreshing bool
	changed    chan struct{}
	done       chan struct{}
	err        error
}

func dialAssist(ctx context.Context, cfg AssistDialConfig, req assistMessage) (*assistClient, error) {
	_, endpoint, err := assist.CanonicalOrigin(cfg.URL)
	if err != nil && testing.Testing() {
		_, endpoint, err = assist.CanonicalOriginForTest(cfg.URL)
	}
	if err != nil {
		return nil, err
	}
	var tlsCfg *tls.Config
	if strings.HasPrefix(endpoint, "wss://") || cfg.CertPin != "" {
		tlsCfg, err = ClientTLSConfig(cfg.CertPin, "")
		if err != nil {
			return nil, err
		}
	}
	ws, err := DialWSWithPolicy(ctx, endpoint, tlsCfg, defaultMaxWSMessage, cfg.Policy)
	if err != nil {
		return nil, err
	}
	req.Route = base64.RawURLEncoding.EncodeToString(cfg.Route[:])
	c := &assistClient{
		ws: ws, host: req.Type == "create", route: req.Route, ttl: req.TTL,
		changed: make(chan struct{}), done: make(chan struct{}),
	}
	stop := context.AfterFunc(ctx, func() { c.shutdown(ctx.Err()) })
	err = c.open(req)
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		stop()
		c.shutdown(err)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	go func() {
		defer stop()
		c.shutdown(c.readLoop())
	}()
	go c.writeLoop()
	return c, nil
}

func (c *assistClient) open(req assistMessage) error {
	if err := c.ws.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return err
	}
	if err := c.send(req); err != nil {
		return err
	}
	reply, err := c.receive()
	if err != nil {
		return err
	}
	if c.host {
		if reply.Type != "created" || reply.TTL != req.TTL {
			return errWSProtocol
		}
	} else {
		if reply.Type != "reserved" || reply.Attempt != req.Attempt {
			return errWSProtocol
		}
		c.current = newAssistStream(c, req.Attempt)
	}
	return c.ws.SetReadDeadline(time.Time{})
}

func (c *assistClient) receive() (assistMessage, error) {
	raw, err := c.ws.ReadTextMessage()
	if err == errWSClosed {
		return assistMessage{}, io.EOF
	}
	if err != nil {
		return assistMessage{}, err
	}
	m, err := parseAssist(raw)
	if err != nil || m.Type != "error" {
		return m, err
	}
	switch m.Code {
	case "assist_unavailable":
		return m, ErrAssistUnavailable
	case "assist_rate_limited":
		return m, ErrAssistRateLimited
	case "assist_unsupported":
		return m, ErrAssistUnsupported
	case "assist_slot_locked":
		return m, ErrAssistSlotLocked
	default:
		return m, errWSProtocol
	}
}

func (c *assistClient) send(m assistMessage) error {
	raw, err := marshalAssist(m)
	if err != nil {
		return err
	}
	return c.ws.WriteText(raw)
}

func (c *assistClient) shutdown(err error) {
	c.mu.Lock()
	if c.err == nil {
		c.err = err
		close(c.done)
		c.notifyLocked()
	}
	c.mu.Unlock()
	c.ws.Abort()
}

func (c *assistClient) notifyLocked() {
	close(c.changed)
	c.changed = make(chan struct{})
}

func (c *assistClient) waitLocked(ctx context.Context) {
	changed := c.changed
	c.mu.Unlock()
	select {
	case <-changed:
	case <-ctx.Done():
	}
	c.mu.Lock()
}

// All data and control frames share a FIFO. At most one refresh and one
// resolution request can be pending in addition to the bounded data queue.
func (c *assistClient) enqueueLocked(m assistMessage) {
	c.out = append(c.out, m)
	c.notifyLocked()
}

func (c *assistClient) writeLoop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for c.err == nil {
		if len(c.out) == 0 {
			c.waitLocked(context.Background())
			continue
		}
		m := c.out[0]
		c.out = slices.Delete(c.out, 0, 1)
		c.notifyLocked()
		c.mu.Unlock()
		if err := c.send(m); err != nil {
			c.shutdown(err)
		} else if m.Type == "close" {
			c.shutdown(net.ErrClosed)
		}
		c.mu.Lock()
	}
}

func (c *assistClient) refreshLoop(interval time.Duration) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-tick.C:
			c.mu.Lock()
			if c.err != nil || c.current != nil && c.current.consumed {
				c.mu.Unlock()
				return
			}
			if c.refreshing {
				c.mu.Unlock()
				c.shutdown(ErrAssistUnavailable)
				return
			}
			if c.current == nil || c.current.command != "consume" {
				c.refreshing = true
				c.enqueueLocked(assistMessage{Type: "refresh", Route: c.route, TTL: c.ttl})
			}
			c.mu.Unlock()
		}
	}
}

func (c *assistClient) readLoop() error {
	for {
		m, err := c.receive()
		if err != nil {
			return err
		}
		if err := c.dispatch(m); err != nil {
			return err
		}
	}
}

func (c *assistClient) dispatch(m assistMessage) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.current
	switch m.Type {
	case "reserved":
		if !c.host || s != nil {
			return errWSProtocol
		}
		c.current = newAssistStream(c, m.Attempt)
	case "refreshed":
		if !c.refreshing || m.TTL != c.ttl {
			return errWSProtocol
		}
		c.refreshing = false
	case "close":
		return io.EOF
	default:
		if s == nil || s.key != m.Attempt {
			return errWSProtocol
		}
		switch m.Type {
		case "consumed":
			if s.consumed || c.host && s.command != "consume" {
				return errWSProtocol
			}
			s.consumed = true
		case "released":
			if !c.host || s.consumed {
				return errWSProtocol
			}
			s.released = true
			c.current = nil
			c.out = slices.DeleteFunc(c.out, func(p assistMessage) bool { return p.Attempt == s.key })
		case "data":
			if s.closing || s.command == "release" {
				return nil
			}
			data, _ := base64.RawURLEncoding.DecodeString(m.Data)
			if s.input.Len()+len(data) > assistReadBytes {
				if c.host && s.command == "" {
					s.requestLocked("release")
					return nil
				}
				return errWSMessageTooLarge
			}
			s.input.Write(data)
		default:
			return errWSProtocol
		}
	}
	c.notifyLocked()
	return nil
}

func (s *assistStream) requestLocked(command string) {
	if s.command == "" {
		s.command = command
		s.client.enqueueLocked(assistMessage{Type: command, Attempt: s.key})
	}
}

func (s *assistStream) resolve(ctx context.Context, command string) error {
	c := s.client
	c.mu.Lock()
	defer c.mu.Unlock()
	for {
		if s.released || s.consumed {
			if s.consumed && command == "consume" || s.released && command == "release" {
				return nil
			}
			return ErrAssistUnavailable
		}
		if c.err != nil {
			return c.err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if c.host {
			if s.command != "" && s.command != command {
				return ErrAssistUnavailable
			}
			s.requestLocked(command)
		}
		c.waitLocked(ctx)
	}
}
