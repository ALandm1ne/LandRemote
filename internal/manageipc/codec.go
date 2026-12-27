package manageipc

import (
	"bytes"
	"encoding/binary"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"strconv"
)

const (
	HandshakeLimit = 4 << 10
	RequestLimit   = 16 << 10
	EmergencyLimit = 4 << 10
	ViewerLimit    = 64 << 10
	ConfigLimit    = 256 << 10
	SnapshotLimit  = 256 << 10
	StatusLimit    = 256 << 10
	ReplyLimit     = 1 << 20
	maxArray       = 1024
	maxDepth       = 32
)

func ReadHello(r io.Reader) (Hello, error) {
	var h Hello
	err := readFrame(r, HandshakeLimit, &h)
	if err == nil && !h.valid() {
		err = ErrInvalidBinding
	}
	return h, err
}
func ReadWelcome(r io.Reader) (Welcome, error) {
	var w Welcome
	err := readFrame(r, HandshakeLimit, &w)
	if err == nil && !w.valid() {
		err = ErrInvalidBinding
	}
	return w, err
}
func WriteHello(w io.Writer, h Hello) error {
	if !h.valid() {
		return ErrInvalidBinding
	}
	return writeFrame(w, HandshakeLimit, h)
}
func WriteWelcome(w io.Writer, v Welcome) error {
	if !v.valid() {
		return ErrInvalidBinding
	}
	return writeFrame(w, HandshakeLimit, v)
}

func readSize(r io.Reader, limit int) (int, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n == 0 {
		return 0, ErrInvalidFrame
	}
	if n > uint32(limit) {
		return 0, ErrFrameTooLarge
	}
	return int(n), nil
}

func readFrame(r io.Reader, limit int, dst any) error {
	n, err := readSize(r, limit)
	if err != nil {
		return err
	}
	data := make([]byte, n)
	if _, err = io.ReadFull(r, data); err != nil {
		return err
	}
	return unmarshal(data, dst)
}

// Only admin and worker have both normal and large request classes.
// Require op within the ordinary prefix before allocating a large frame.
func readRequest(r io.Reader, c Channel, d Direction) (Request, error) {
	var q Request
	bounds, ok := requestBounds[route{c, d}]
	if !ok {
		return q, ErrAccessDenied
	}
	n, err := readSize(r, bounds.max)
	if err != nil {
		return q, err
	}
	first := min(n, bounds.min)
	data := make([]byte, first)
	if _, err = io.ReadFull(r, data); err != nil {
		return q, err
	}
	if first < n {
		rule, ok := Lookup(c, d, prefixOperation(data))
		if !ok || n > rule.RequestLimit {
			return q, ErrFrameTooLarge
		}
		full := make([]byte, n)
		copy(full, data)
		if _, err = io.ReadFull(r, full[first:]); err != nil {
			return q, err
		}
		data = full
	}
	if err = unmarshal(data, &q); err != nil {
		return Request{}, err
	}
	return q, nil
}

func prefixOperation(data []byte) string {
	dec := jsontext.NewDecoder(bytes.NewReader(data))
	start, err := dec.ReadToken()
	if err != nil || start.Kind() != '{' {
		return ""
	}
	for dec.PeekKind() == '"' {
		name, err := dec.ReadToken()
		if err != nil {
			return ""
		}
		if name.String() == "op" {
			t, err := dec.ReadToken()
			if err == nil && t.Kind() == '"' {
				return t.String()
			}
			return ""
		}
		if dec.SkipValue() != nil {
			return ""
		}
	}
	return ""
}

func unmarshal(data []byte, dst any) error {
	if !validObject(data) || json.Unmarshal(data, dst, json.RejectUnknownMembers(true)) != nil {
		return ErrInvalidFrame
	}
	return nil
}

// jsontext checks duplicate keys (also inside raw bodies), UTF-8 and syntax.
// Bound nesting and arrays before decoding slices. The wire has no nullable
// values or floating-point numbers. A frame ends at the final object delimiter.
func validObject(data []byte) bool {
	if len(data) < 2 || data[0] != '{' || data[len(data)-1] != '}' {
		return false
	}
	dec := jsontext.NewDecoder(bytes.NewReader(data))
	for {
		start := dec.InputOffset()
		t, err := dec.ReadToken()
		if err != nil || dec.StackDepth() > maxDepth {
			return false
		}
		depth := dec.StackDepth()
		k, n := dec.StackIndex(depth)
		switch t.Kind() {
		case jsontext.KindNull:
			return false
		case jsontext.KindString:
			// The ,string option checks decimal syntax after JSON unescaping.
			// Check the original spelling too, before discarding those bytes.
			if k == '{' && n%2 == 0 && bytes.IndexByte(data[start:dec.InputOffset()], '\\') >= 0 {
				switch dec.StackPointer().LastToken() {
				case "seq", "if_revision", "generation", "revision", "grant_revision",
					"deny_revision", "revoked_epoch", "paired_at", "epoch":
					return false
				}
			}
		case jsontext.KindNumber:
			if _, err := strconv.ParseUint(t.String(), 10, 64); err != nil {
				return false
			}
		}
		if depth == 0 {
			return dec.InputOffset() == int64(len(data))
		}
		if k == '[' && n > maxArray {
			return false
		}
	}
}

func writeFrame(w io.Writer, limit int, v any) error {
	payload, err := json.Marshal(v)
	if err != nil {
		return ErrInvalidFrame
	}
	if len(payload) > limit {
		return ErrFrameTooLarge
	}
	if !validObject(payload) {
		return ErrInvalidFrame
	}
	// Keep prefix and payload in one serialized full write. A partial frame
	// poisons the stream, even if the writer returned a nil error.
	buf := make([]byte, 4+len(payload))
	binary.BigEndian.PutUint32(buf, uint32(len(payload)))
	copy(buf[4:], payload)
	n, err := w.Write(buf)
	if err == nil && n != len(buf) {
		return io.ErrShortWrite
	}
	return err
}
