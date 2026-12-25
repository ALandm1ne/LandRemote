package clipboardwire

import (
	"context"
	"crypto/sha256"
	"io"
)

// ChunkSender borrows immutable data. Send Begin once, then reuse one wire
// buffer until io.EOF. Only the verified receiver sends OpComplete.
type ChunkSender struct {
	ctx    context.Context
	begin  Message
	data   []byte
	offset int
}

func NewChunkSender(request Message, data []byte) (*ChunkSender, error) {
	return NewChunkSenderContext(context.Background(), request, data)
}

// NewChunkSenderContext stops serving bytes when the source copy is revoked.
func NewChunkSenderContext(ctx context.Context, request Message, data []byte) (*ChunkSender, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if request.Opcode != OpRequest || request.Validate() != nil || ValidateData(request.Format, data) != nil {
		return nil, invalid
	}
	request.Opcode = OpBegin
	request.Total = uint32(len(data))
	request.SHA256 = sha256.Sum256(data)
	return &ChunkSender{ctx: ctx, begin: request, data: data}, nil
}

func (s *ChunkSender) Begin() Message { return s.begin }

// NextChunk returns an encoded frame backed by buf if capacity permits.
func (s *ChunkSender) NextChunk(buf []byte) ([]byte, error) {
	if s.ctx != nil && s.ctx.Err() != nil {
		s.data = nil
		return nil, s.ctx.Err()
	}
	if s.offset >= len(s.data) {
		s.data = nil
		return nil, io.EOF
	}
	end := min(len(s.data), s.offset+MaxChunkPayload)
	m := Message{Ref: s.begin.Ref, Opcode: OpChunk, Format: s.begin.Format, RequestID: s.begin.RequestID, Offset: uint32(s.offset), Data: s.data[s.offset:end]}
	b, err := encodeInto(buf, m)
	if err == nil {
		s.offset = end
		if end == len(s.data) {
			s.data = nil
		}
	}
	return b, err
}

// StreamAssembler owns one ordered transfer. Serialize Push and Cancel.
// Check the pending request and advertised length before accepting a Begin.
type StreamAssembler struct {
	begin Message
	data  []byte
}

func (a *StreamAssembler) Reset()  { *a = StreamAssembler{} }
func (a *StreamAssembler) Cancel() { a.Reset() }

// ReceiveStream binds the first frame to a pending request before allocating
// anything. The caller routes only this request's frames and transfers their
// storage to the receiver. On success send the returned Complete once.
func ReceiveStream(ctx context.Context, request Message, expected uint32, frames <-chan Message) (data []byte, digest [32]byte, complete Message, err error) {
	if request.Opcode != OpRequest || request.Validate() != nil || expected > request.Format.limit() {
		return nil, digest, Message{}, invalid
	}
	var a StreamAssembler
	defer a.Cancel()
	for {
		select {
		case <-ctx.Done():
			return nil, digest, Message{}, ctx.Err()
		case m, open := <-frames:
			if !open {
				return nil, digest, Message{}, io.ErrUnexpectedEOF
			}
			if err := ctx.Err(); err != nil {
				return nil, digest, Message{}, err
			}
			if a.begin.Opcode == 0 {
				if m.Opcode != OpBegin || m.Ref != request.Ref || m.RequestID != request.RequestID || m.Format != request.Format || m.Total != expected {
					return nil, digest, Message{}, invalid
				}
				digest = m.SHA256
			}
			data, err = a.Push(m)
			if err != nil {
				return nil, digest, Message{}, err
			}
			if data != nil {
				if err := ctx.Err(); err != nil {
					return nil, digest, Message{}, err
				}
				complete = request
				complete.Opcode = OpComplete
				return data, digest, complete, nil
			}
		}
	}
}

// Push consumes a Begin followed by contiguous Chunks. A non-nil result
// (including empty text) transfers ownership of verified bytes to the caller.
func (a *StreamAssembler) Push(m Message) ([]byte, error) {
	if m.Validate() != nil {
		a.Reset()
		return nil, invalid
	}
	switch {
	case a.begin.Opcode == 0 && m.Opcode == OpBegin:
		a.begin = m
		a.data = make([]byte, 0, m.Total)
	case m.Opcode == OpChunk && a.begin.Opcode == OpBegin && a.begin.Ref == m.Ref &&
		a.begin.Format == m.Format && a.begin.RequestID == m.RequestID &&
		int(m.Offset) == len(a.data) && len(m.Data) <= cap(a.data)-len(a.data):
		a.data = append(a.data, m.Data...)
	default:
		a.Reset()
		return nil, invalid
	}
	if len(a.data) != int(a.begin.Total) {
		return nil, nil
	}
	begin, data := a.begin, a.data
	a.Reset()
	if sha256.Sum256(data) != begin.SHA256 || ValidateData(begin.Format, data) != nil {
		return nil, invalid
	}
	return data, nil
}
