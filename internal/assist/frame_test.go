package assist

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"testing"
	"time"
)

func TestFrameRejectsInvalidPayloadOrRole(t *testing.T) {
	h, c := channelPair(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	for _, tc := range []struct {
		sender  *Channel
		typ     byte
		payload []byte
	}{
		{h, FrameBindHost, make([]byte, 32)},
		{c, FrameBindHelper, make([]byte, 32)},
		{h, FrameOffer, []byte("{}")},
		{c, FrameOffer, []byte("{")},
		{c, FrameOffer, append([]byte("{}"), bytes.Repeat([]byte(" "), 49151)...)},
		{c, FrameAnswer, []byte("v=0")},
		{h, FrameAnswer, []byte{0xff}},
		{h, FrameAnswer, make([]byte, 49153)},
		{h, FrameCandidate, []byte("{\"x\":1,\"x\":2}")},
		{c, FrameCandidate, append([]byte("{}"), bytes.Repeat([]byte(" "), 4095)...)},
		{c, FrameReady, []byte{0}},
		{h, FrameHeartbeat, make([]byte, 7)},
		{c, FrameHeartbeatAck, make([]byte, 9)},
		{c, FrameControlPolicy, []byte{1}},
		{h, FrameControlPolicy, []byte{2}},
		{c, FrameBye, nil},
		{h, 0xff, nil},
	} {
		if err := tc.sender.WriteFrame(ctx, tc.typ, tc.payload); !errors.Is(err, ErrProtocol) {
			t.Fatalf("type %d len %d: %v", tc.typ, len(tc.payload), err)
		}
	}
	if h.writeSeq != 1 || c.writeSeq != 1 {
		t.Fatal("invalid frame advanced sequence")
	}
}

func TestFrameRejectsBadHeaders(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func([]byte)
	}{
		{"undersize", func(b []byte) { binary.BigEndian.PutUint32(b, 26) }},
		{"oversize", func(b []byte) { binary.BigEndian.PutUint32(b, 65537) }},
		{"version", func(b []byte) { b[5] = 2 }},
		{"unknown type", func(b []byte) { b[6] = 0xff }},
		{"session", func(b []byte) { b[7] ^= 1 }},
		{"replay", func(b []byte) { b[30] = 1 }},
		{"gap", func(b []byte) { b[30] = 3 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, c := channelPair(t)
			b := make([]byte, 31)
			b[3], b[5], b[6], b[30] = 27, 1, FrameReady, 2
			copy(b[7:23], h.sessionID[:])
			tc.mutate(b)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			sent := make(chan error, 1)
			go func() { _, err := c.conn.Write(b); sent <- err }()
			if _, err := h.ReadFrame(ctx); !errors.Is(err, ErrProtocol) {
				t.Fatalf("bad header: %v", err)
			}
			if err := <-sent; err != nil {
				t.Fatal(err)
			}
			if _, err := h.ReadFrame(ctx); !errors.Is(err, ErrProtocol) {
				t.Fatalf("continued after invalid frame: %v", err)
			}
		})
	}
}

func TestChannelDeadlinesAndClose(t *testing.T) {
	h, c := channelPair(t)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := h.ReadFrame(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("blocked read: %v", err)
	}
	// With no header bytes consumed, a read can be retried.
	retry, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	sent := make(chan error, 1)
	go func() { sent <- c.WriteFrame(retry, FrameReady, nil) }()
	f, err := h.ReadFrame(retry)
	if writeErr := <-sent; err != nil || writeErr != nil || f.Type != FrameReady {
		t.Fatalf("retry: read=%v write=%v", err, writeErr)
	}
	blocked, cancelWrite := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancelWrite()
	if err := h.WriteFrame(blocked, FrameReady, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("blocked write: %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ReadFrame(retry); err == nil || retry.Err() != nil {
		t.Fatalf("read after close: %v", err)
	}
}
