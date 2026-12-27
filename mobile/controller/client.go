package controller

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"

	"landremote/internal/clientcore"
	"landremote/internal/inputwire"
	"landremote/internal/viewerwire"
)

type Client struct {
	mu                  sync.Mutex
	events              Events
	runtime             *clientcore.Runtime
	sink                *videoSink
	foreground, closing bool
	callbacks           int
	drained, done       chan struct{}
	hardware            clientcore.DecodeLimits
	profile             string
}

// A Go platform adapter can wrap the native Events proxy and supply an
// authenticated stack without adding Go-only types to the bound interface.
type portProvider interface {
	OpenControllerPorts(stateDir string) (clientcore.Ports, error)
}

// NewClient never creates a pairing or a plaintext identity. A standalone
// native proxy can configure and inspect the client before ports are wired.
func NewClient(stateDir string, events Events) (*Client, error) {
	if events == nil || strings.TrimSpace(stateDir) == "" || strings.IndexByte(stateDir, 0) >= 0 {
		return nil, errors.New("controller: state directory and events required")
	}
	var ports clientcore.Ports
	if provider, ok := events.(portProvider); ok {
		var err error
		ports, err = provider.OpenControllerPorts(stateDir)
		if err != nil {
			return nil, err
		}
	}
	return &Client{events: events, runtime: clientcore.NewRuntime(ports), drained: make(chan struct{}), done: make(chan struct{})}, nil
}

func (c *Client) status() string {
	c.mu.Lock()
	state := "idle"
	if c.closing {
		state = "closed"
	} else if s := c.runtime.Current(); s != nil {
		state = string(s.State())
	}
	foreground, profile, verified := c.foreground, c.profile, c.hardware.Verified
	c.mu.Unlock()
	data, _ := json.Marshal(struct {
		OK         bool   `json:"ok"`
		State      string `json:"state"`
		ReadOnly   bool   `json:"read_only"`
		Foreground bool   `json:"foreground"`
		Profile    string `json:"profile"`
		Verified   bool   `json:"verified"`
	}{true, state, true, foreground, profile, verified})
	return string(data)
}

const (
	invalid  = `{"ok":false,"error":"invalid_request"}`
	closed   = `{"ok":false,"error":"closed"}`
	readOnly = `{"ok":false,"error":"read_only"}`
	busy     = `{"ok":false,"error":"busy"}`
	success  = `{"ok":true}`
)

// Request accepts {"command":"status"} or a command and its specific
// argument. No command changes host permissions. Errors never echo text,
// keys, paths, raw SDP, or native diagnostics.
func (c *Client) Request(requestJSON string) string {
	if len(requestJSON) > viewerwire.MaxJSON {
		return invalid
	}
	var fields map[string]json.RawMessage
	if viewerwire.DecodeStrictJSON([]byte(requestJSON), &fields) != nil {
		return invalid
	}
	var cmd string
	if json.Unmarshal(fields["command"], &cmd) != nil {
		return invalid
	}
	delete(fields, "command")
	c.mu.Lock()
	stopped := c.closing
	c.mu.Unlock()
	if stopped && cmd != "status" {
		return closed
	}
	switch cmd {
	case "status":
		if len(fields) != 0 {
			return invalid
		}
		return c.status()
	case "disconnect":
		if len(fields) != 0 {
			return invalid
		}
		c.disconnect()
	case "set_budget":
		var h clientcore.DecodeLimits
		if len(fields) != 1 || viewerwire.DecodeStrictJSON(fields["budget"], &h) != nil {
			return invalid
		}
		b, err := clientcore.IntersectBudget(h, clientcore.DecodeLimits{}, clientcore.DecodeLimits{}, clientcore.DecodeLimits{})
		if err != nil {
			return `{"ok":false,"error":"unverified_budget"}`
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.closing {
			return closed
		}
		if c.sink != nil {
			return busy
		}
		c.hardware = h
		data, _ := json.Marshal(struct {
			OK     bool                    `json:"ok"`
			Budget clientcore.DecodeBudget `json:"budget"`
		}{true, b})
		return string(data)
	case "set_profile":
		var profile *string
		if len(fields) != 1 || json.Unmarshal(fields["profile"], &profile) != nil || profile == nil || len(*profile) > 128 || strings.ContainsAny(*profile, "\r\n\x00") {
			return invalid
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.closing {
			return closed
		}
		if c.sink != nil {
			return busy
		}
		c.profile = *profile
	case "connect":
		var peer string
		if len(fields) != 1 || json.Unmarshal(fields["peer"], &peer) != nil || peer == "" {
			return invalid
		}
		return c.connect(peer)
	case "submit_present":
		if len(fields) != 1 {
			return invalid
		}
		r, err := viewerwire.DecodePresentReceipt(fields["present"])
		if err != nil || c.post(clientcore.ViewerEvent{Present: &r}) != nil {
			return `{"ok":false,"error":"invalid_present"}`
		}
	case "submit_touch_tap":
		var x, y *float64
		if len(fields) != 2 || json.Unmarshal(fields["x"], &x) != nil || json.Unmarshal(fields["y"], &y) != nil || x == nil || y == nil || *x < 0 || *y < 0 {
			return invalid
		}
		return readOnly
	case "submit_text_commit":
		var text string
		if len(fields) != 1 || json.Unmarshal(fields["text"], &text) != nil || inputwire.ValidateSafeTextInput([]byte(text)) != nil {
			return invalid
		}
		return readOnly
	default:
		return invalid
	}
	return success
}

func (c *Client) connect(peer string) string {
	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		return closed
	}
	if c.sink != nil {
		c.mu.Unlock()
		return busy
	}
	if !c.foreground || !c.hardware.Verified {
		c.mu.Unlock()
		return `{"ok":false,"error":"not_ready"}`
	}
	sink := newSink(c, c.hardware)
	c.sink = sink
	req := clientcore.Request{PeerID: peer, ProfileID: c.profile, Hardware: c.hardware, Sink: sink}
	c.mu.Unlock()

	session, err := c.runtime.Start(context.Background(), req)
	if err != nil {
		sink.Close()
		if errors.Is(err, clientcore.ErrPorts) {
			return `{"ok":false,"error":"platform_unavailable"}`
		}
		if errors.Is(err, clientcore.ErrBusy) {
			return busy
		}
		return closed
	}
	c.mu.Lock()
	stop := c.closing || c.sink != sink || sink.stopped
	c.mu.Unlock()
	if stop {
		session.BeginClose()
	}
	go func() {
		err := session.Wait()
		if err != nil {
			if e := c.acquire(nil); e != nil {
				e.OnError("session_failed", "Video session ended")
				c.release()
			}
		}
		c.notify()
	}()
	c.notify()
	return success
}

func (c *Client) disconnect() {
	c.mu.Lock()
	session := c.runtime.Current()
	if c.sink != nil {
		c.sink.stopped = true
	}
	c.mu.Unlock()
	if session != nil {
		session.BeginClose()
	}
}

func (c *Client) SetForeground(active bool) error {
	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		return clientcore.ErrClosed
	}
	c.foreground = active
	session := c.runtime.Current()
	if !active && c.sink != nil {
		c.sink.stopped = true
	}
	c.mu.Unlock()
	if !active && session != nil {
		session.BeginClose()
	}
	c.notify()
	return nil
}

// Close fences entry synchronously. When called during a callback it
// schedules the drain instead of waiting for the callback's own ticket.
func (c *Client) Close() error {
	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		return nil
	}
	c.closing = true
	c.foreground = false
	inCallback := c.callbacks != 0
	if !inCallback {
		close(c.drained)
	}
	c.mu.Unlock()
	c.runtime.Disconnect()
	finish := func() {
		c.runtime.Close()
		<-c.drained
		c.mu.Lock()
		c.events = nil
		c.sink = nil
		c.mu.Unlock()
		close(c.done)
	}
	if inCallback {
		go finish()
	} else {
		finish()
	}
	return nil
}
