package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"landremote/internal/clientcore"
	"landremote/internal/media"
	"landremote/internal/viewerwire"
)

var errFrame = errors.New("controller: invalid or stale viewer frame")

type videoSink struct {
	owner    *Client
	hardware clientcore.DecodeLimits
	events   chan clientcore.ViewerEvent
	// Guarded by owner.mu. Each session gets a distinct sink and event queue.
	config         viewerwire.VideoConfig
	acked, stopped bool
}

func newSink(c *Client, h clientcore.DecodeLimits) *videoSink {
	return &videoSink{owner: c, hardware: h, events: make(chan clientcore.ViewerEvent, 8)}
}

func (s *videoSink) Capabilities(ctx context.Context) (media.DecodeCaps, media.PresentAttestationCaps, error) {
	h := s.hardware
	return media.DecodeCaps{Codecs: map[string]media.CodecCaps{"h264": {NV12: h.Verified}},
		MaxWidth: h.MaxWidth, MaxHeight: h.MaxHeight, MaxFPS: h.MaxFPS, MaxDPB: h.MaxDPB}, media.PresentAttestationCaps{}, ctx.Err()
}

func (s *videoSink) Events() <-chan clientcore.ViewerEvent { return s.events }
func (s *videoSink) Reset(epoch uint64) {
	c := s.owner
	c.mu.Lock()
	s.config = viewerwire.VideoConfig{Epoch: epoch}
	s.acked = false
	c.mu.Unlock()
	// Reset and Configure run on the sole consumer. The invalid config
	// prevents new events while we discard the previous generation.
	for {
		select {
		case <-s.events:
		default:
			return
		}
	}
}
func (s *videoSink) Close() error {
	c := s.owner
	c.mu.Lock()
	s.stopped = true
	if c.sink == s {
		c.sink = nil
	}
	c.mu.Unlock()
	return nil
}

func (s *videoSink) Configure(ctx context.Context, cfg clientcore.VideoConfig, b clientcore.DecodeBudget) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	budget, err := json.Marshal(b)
	if err != nil {
		return err
	}
	c := s.owner
	c.mu.Lock()
	s.config, s.acked = cfg, false
	c.mu.Unlock()
	e := c.acquire(s)
	if e == nil {
		return clientcore.ErrClosed
	}
	defer c.release()
	e.OnVideoConfig(string(raw), string(budget))
	return ctx.Err()
}

func (s *videoSink) Submit(au media.AccessUnit) error {
	c := s.owner
	c.mu.Lock()
	ready := s.acked && s.config.Epoch == au.ID.Epoch && s.config.ConfigID == au.ID.ConfigID
	c.mu.Unlock()
	if !ready {
		return errFrame
	}
	packet, err := viewerwire.EncodeAU2(au)
	if err != nil {
		return err
	}
	e := c.acquire(s)
	if e == nil {
		return clientcore.ErrClosed
	}
	defer c.release()
	switch e.OnVideoAU(packet) {
	case 0:
		return nil
	case 1:
		return clientcore.ErrOverloaded
	default:
		c.mu.Lock()
		s.stopped = true
		c.mu.Unlock()
		return clientcore.ErrClosed
	}
}

// SendViewerFrame accepts exactly one native-to-Go packet. Only ACK and
// Present2 are enabled. The borrowed input never escapes this call.
func (c *Client) SendViewerFrame(frame []byte) error {
	h, err := viewerwire.ReadHeader(bytes.NewReader(frame), viewerwire.ViewerToCore, viewerwire.Capabilities{Version: 2})
	if err != nil || int(h.PayloadLen) != len(frame)-viewerwire.HeaderSize {
		return errFrame
	}
	body := frame[viewerwire.HeaderSize:]
	switch h.Kind {
	case viewerwire.KindConfigAck:
		ack, err := viewerwire.DecodeConfigAck(body)
		if err != nil {
			return errFrame
		}
		return c.post(clientcore.ViewerEvent{Ack: &ack})
	case viewerwire.KindPresent2:
		receipt, err := viewerwire.DecodePresentReceipt(body)
		if err != nil {
			return errFrame
		}
		return c.post(clientcore.ViewerEvent{Present: &receipt})
	default:
		return errFrame
	}
}

func (c *Client) post(event clientcore.ViewerEvent) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.sink
	if c.closing || !c.foreground || s == nil || s.stopped {
		return clientcore.ErrClosed
	}
	if a := event.Ack; a != nil {
		if s.acked || a.Epoch != s.config.Epoch || a.ConfigID != s.config.ConfigID {
			return errFrame
		}
	} else if p := event.Present; p == nil || !s.acked || p.Epoch != s.config.Epoch || p.ConfigID != s.config.ConfigID {
		return errFrame
	}
	select {
	case s.events <- event:
		if a := event.Ack; a != nil {
			s.acked = a.OK
			s.stopped = !a.OK
		}
		return nil
	default:
		return clientcore.ErrOverloaded
	}
}
