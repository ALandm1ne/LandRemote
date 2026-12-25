package clipboardwire

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/png"
	"io"
	"testing"
)

func TestReceiveStreamBinding(t *testing.T) {
	req := testRequest()
	s, _ := NewChunkSender(req, []byte("test"))
	b, _ := s.NextChunk(nil)
	m, _ := DecodeV2(b)
	for _, mode := range []string{"ok", "stale", "size", "cancel", "eof"} {
		ctx, cancel := context.WithCancel(context.Background())
		frames := make(chan Message, 2)
		begin := s.Begin()
		switch mode {
		case "stale":
			begin.RequestID++
		case "size":
			begin.Total = MaxTextBytes
		case "cancel":
			cancel()
		}
		frames <- begin
		if mode != "eof" {
			frames <- m
		}
		close(frames)
		data, digest, ack, err := ReceiveStream(ctx, req, 4, frames)
		cancel()
		if mode == "ok" {
			if err != nil || string(data) != "test" || digest != begin.SHA256 || ack.Opcode != OpComplete || ack.Ref != req.Ref || ack.RequestID != req.RequestID || ack.Validate() != nil {
				t.Fatal(ack, err)
			}
		} else if err == nil || ack.Opcode != 0 || data != nil {
			t.Fatal(mode)
		}
	}
}

func TestMaximumChunkCount(t *testing.T) {
	// A real uncompressed PNG, padded to the exact wire limit with one
	// private ancillary chunk. Reuse one array for all 2,731 frames.
	var encoded bytes.Buffer
	encoded.Grow(MaxPNGBytesV2)
	enc := png.Encoder{CompressionLevel: png.NoCompression}
	if err := enc.Encode(&encoded, image.NewNRGBA(image.Rect(0, 0, 2048, 4050))); err != nil {
		t.Fatal(err)
	}
	p := encoded.Bytes()
	padding := MaxPNGBytesV2 - len(p)
	if padding < 12 || padding > 1<<20 {
		t.Fatal(padding)
	}
	p = p[:MaxPNGBytesV2]
	copy(p[33+padding:], p[33:len(p)-padding])
	binary.BigEndian.PutUint32(p[33:], uint32(padding-12))
	copy(p[37:], "vpAg")
	binary.BigEndian.PutUint32(p[33+padding-4:], crc32.ChecksumIEEE(p[37:33+padding-4]))
	if _, err := Digest(Item{Kind: KindImagePNG, ImagePNG: p}); err == nil {
		t.Fatal("v1 image limit changed")
	}
	req := testRequest()
	req.Format = FormatPNG
	s, err := NewChunkSender(req, p)
	if err != nil {
		t.Fatal(err)
	}
	var a StreamAssembler
	if _, err := a.Push(s.Begin()); err != nil {
		t.Fatal(err)
	}
	var result []byte
	var buf [MaxWireMessageBytes]byte
	var count, offset int
	for {
		b, err := s.NextChunk(buf[:])
		if err == io.EOF {
			break
		}
		if err != nil || &b[0] != &buf[0] {
			t.Fatal(err)
		}
		m, err := DecodeV2(b)
		if err != nil || int(m.Offset) != offset {
			t.Fatal(err)
		}
		count++
		offset += len(m.Data)
		result, err = a.Push(m)
		if err != nil {
			t.Fatal(err)
		}
	}
	if count != 2731 || offset != MaxPNGBytesV2 || !bytes.Equal(result, p) {
		t.Fatal(count, offset)
	}
}

func TestStreamBounded(t *testing.T) {
	for _, n := range []int{0, 1, MaxChunkPayload, MaxTextBytes} {
		data := bytes.Repeat([]byte("A"), n)
		sender, err := NewChunkSender(testRequest(), data)
		if err != nil {
			t.Fatal(err)
		}
		var a StreamAssembler
		got, err := a.Push(sender.Begin())
		if err != nil {
			t.Fatal(err)
		}
		var buf [MaxWireMessageBytes]byte
		for {
			frame, err := sender.NextChunk(buf[:0])
			if err == io.EOF {
				break
			}
			if err != nil || &frame[0] != &buf[0] || got != nil {
				t.Fatal(err)
			}
			m, err := DecodeV2(frame)
			if err != nil {
				t.Fatal(err)
			}
			got, err = a.Push(m)
			if err != nil {
				t.Fatal(err)
			}
		}
		if got == nil || !bytes.Equal(got, data) || a.data != nil {
			t.Fatal(n)
		}
	}
}

func TestStreamInvalidation(t *testing.T) {
	sender, _ := NewChunkSender(testRequest(), []byte("hello"))
	b, _ := sender.NextChunk(nil)
	chunk, _ := DecodeV2(b)
	var a StreamAssembler
	for _, mod := range []func(*Message){
		func(m *Message) { m.Offset++ }, func(m *Message) { m.Generation++ }, func(m *Message) { m.RequestID++ }, func(m *Message) { m.Format = FormatPNG },
		func(m *Message) { m.Data = []byte("wrong") }, func(m *Message) { m.Data = []byte("excess") }, func(m *Message) { *m = sender.Begin() },
	} {
		a.Push(sender.Begin())
		m := chunk
		mod(&m)
		if _, err := a.Push(m); err == nil || a.data != nil {
			t.Fatal("failed to discard")
		}
	}
	for _, drop := range []func(){a.Cancel, a.Reset} {
		a.Push(sender.Begin())
		part := chunk
		part.Data = part.Data[:1]
		a.Push(part)
		drop()
		if _, err := a.Push(chunk); err == nil || a.data != nil {
			t.Fatal("survived cancellation")
		}
	}
	begin := sender.Begin()
	begin.Total = ^uint32(0)
	if _, err := a.Push(begin); err == nil || a.data != nil {
		t.Fatal("unbounded begin")
	}
}
