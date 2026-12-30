package assist

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/binary"
	"encoding/json/jsontext"
	"io"
	"time"
	"unicode/utf8"
)

const (
	FrameBindHost      byte = 0x01
	FrameBindHelper    byte = 0x02
	FrameOffer         byte = 0x03
	FrameAnswer        byte = 0x04
	FrameCandidate     byte = 0x05
	FrameReady         byte = 0x06
	FrameHeartbeat     byte = 0x07
	FrameHeartbeatAck  byte = 0x08
	FrameControlPolicy byte = 0x09
	FrameBye           byte = 0x0a

	frameHeaderLen = 27 // excludes the four-byte length
	maxFrameLength = 65536
)

// Frame carries an authenticated application message. Sequence 1 in each
// direction is reserved for the TLS exporter binding.
type Frame struct {
	Type      byte
	SessionID [16]byte
	Seq       uint64
	Payload   []byte
}

// Channel serializes reads and writes independently. Each returned frame
// owns its payload. Use FrameBye for graceful shutdown before Close.
type Channel struct {
	conn               *tls.Conn
	sessionID          [16]byte
	hostPub, helperPub ed25519.PublicKey
	isHost             bool
	reader, writer     chan struct{}
	readSeq, writeSeq  uint64
	readErr, writeErr  error
}

func (c *Channel) SessionID() [16]byte          { return c.sessionID }
func (c *Channel) HostPub() ed25519.PublicKey   { return bytes.Clone(c.hostPub) }
func (c *Channel) HelperPub() ed25519.PublicKey { return bytes.Clone(c.helperPub) }

// Close interrupts in-flight I/O without waiting for a peer to read a TLS alert.
func (c *Channel) Close() error { return c.conn.NetConn().Close() }

// A canceled operation must finish setting its deadline before the next
// operation may begin. Reset only the deadline we changed.
func withContext(ctx context.Context, setDeadline func(time.Time) error, op func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ctx.Done() == nil {
		return op()
	}
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = setDeadline(time.Now())
		close(done)
	})
	err := op()
	if !stop() {
		<-done
		_ = setDeadline(time.Time{})
		if err != nil {
			return ctx.Err()
		}
	}
	return err
}

// ReadFrame reads one complete application frame. A partially received frame
// interrupted by cancellation, or any protocol error, is fatal to the stream.
func (c *Channel) ReadFrame(ctx context.Context) (Frame, error) {
	select {
	case <-ctx.Done():
		return Frame{}, ctx.Err()
	case c.reader <- struct{}{}:
		defer func() { <-c.reader }()
	}
	var frame Frame
	err := withContext(ctx, c.conn.SetReadDeadline, func() error {
		var err error
		frame, err = c.readFrame()
		return err
	})
	return frame, err
}

func (c *Channel) readFrame() (Frame, error) {
	if c.readErr != nil {
		return Frame{}, c.readErr
	}
	var hdr [4 + frameHeaderLen]byte
	if n, err := io.ReadFull(c.conn, hdr[:4]); err != nil {
		if n != 0 {
			c.readErr = err
		}
		return Frame{}, err
	}
	// After consuming the length, no subsequent read can safely retry on error.
	c.readErr = ErrProtocol
	size := binary.BigEndian.Uint32(hdr[:])
	if size < frameHeaderLen || size > maxFrameLength {
		return Frame{}, ErrProtocol
	}
	if _, err := io.ReadFull(c.conn, hdr[4:]); err != nil {
		return Frame{}, err
	}
	f := Frame{
		Type:      hdr[6],
		SessionID: [16]byte(hdr[7:23]),
		Seq:       binary.BigEndian.Uint64(hdr[23:]),
	}
	if binary.BigEndian.Uint16(hdr[4:]) != 1 || f.SessionID != c.sessionID || f.Seq == 0 || f.Seq != c.readSeq+1 {
		return Frame{}, ErrProtocol
	}
	f.Payload = make([]byte, size-frameHeaderLen)
	if _, err := io.ReadFull(c.conn, f.Payload); err != nil {
		return Frame{}, err
	}
	if !validFrame(f.Type, f.Payload, !c.isHost, f.Seq) {
		return Frame{}, ErrProtocol
	}
	c.readSeq, c.readErr = f.Seq, nil
	return f, nil
}

// WriteFrame checks the role, type and payload before writing any bytes.
func (c *Channel) WriteFrame(ctx context.Context, typ byte, payload []byte) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case c.writer <- struct{}{}:
		defer func() { <-c.writer }()
	}
	return withContext(ctx, c.conn.SetWriteDeadline, func() error {
		return c.writeFrame(typ, payload)
	})
}

func (c *Channel) writeFrame(typ byte, payload []byte) error {
	if c.writeErr != nil {
		return c.writeErr
	}
	seq := c.writeSeq + 1
	if !validFrame(typ, payload, c.isHost, seq) {
		return ErrProtocol
	}
	size := frameHeaderLen + len(payload)
	packet := make([]byte, 4+size)
	binary.BigEndian.PutUint32(packet, uint32(size))
	binary.BigEndian.PutUint16(packet[4:], 1)
	packet[6] = typ
	copy(packet[7:23], c.sessionID[:])
	binary.BigEndian.PutUint64(packet[23:], seq)
	copy(packet[31:], payload)
	c.writeErr = writePacket(c.conn, packet)
	if c.writeErr == nil {
		c.writeSeq = seq
	}
	return c.writeErr
}

func validFrame(typ byte, payload []byte, fromHost bool, seq uint64) bool {
	if seq == 0 || len(payload) > maxFrameLength-frameHeaderLen {
		return false
	}
	if seq == 1 {
		return len(payload) == 32 && ((fromHost && typ == FrameBindHost) || (!fromHost && typ == FrameBindHelper))
	}
	switch typ {
	case FrameOffer:
		return !fromHost && len(payload) <= 49152 && jsontext.Value(payload).IsValid()
	case FrameAnswer:
		return fromHost && len(payload) > 0 && len(payload) <= 49152 && utf8.Valid(payload)
	case FrameCandidate:
		return len(payload) <= 4096 && jsontext.Value(payload).IsValid()
	case FrameReady:
		return len(payload) == 0
	case FrameHeartbeat, FrameHeartbeatAck:
		return len(payload) == 8
	case FrameControlPolicy:
		return fromHost && len(payload) == 1 && payload[0] <= 1
	case FrameBye:
		return len(payload) == 1
	default:
		return false
	}
}
