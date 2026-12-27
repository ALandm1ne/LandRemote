package manageipc

import (
	"bytes"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"io"
	"math"
	"strings"
	"testing"
	"testing/iotest"
)

func check(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
func encoded(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	check(t, err, nil)
	return b
}
func frame(b []byte) io.Reader {
	return bytes.NewReader(append(binary.BigEndian.AppendUint32(nil, uint32(len(b))), b...))
}
func sessions(t *testing.T, ch Channel, persistent bool) (*Session, *Session) {
	t.Helper()
	var token string
	if ch == View {
		token = NewNonce()
	}
	h := NewHello(ch, NewID(), token)
	w := NewWelcome(h, NewID(), NewID())
	a, err := NewSession(h, w, persistent)
	check(t, err, nil)
	b, err := NewSession(h, w, persistent)
	check(t, err, nil)
	return a, b
}

type shortWriter struct{}

func (shortWriter) Write(b []byte) (int, error) { return len(b) - 1, nil }

func TestCodecLimits(t *testing.T) {
	type payload struct {
		X string `json:"x"`
	}
	for name, limit := range map[string]int{
		"HELLO": HandshakeLimit, "WELCOME": HandshakeLimit, "ordinary": RequestLimit, "emergency": EmergencyLimit,
		"viewer": ViewerLimit, "config": ConfigLimit, "snapshot": SnapshotLimit, "status": StatusLimit, "reply": ReplyLimit,
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			v := payload{strings.Repeat("a", limit-len(`{"x":""}`))}
			check(t, writeFrame(&buf, limit, v), nil)
			if buf.Len() != limit+4 || binary.BigEndian.Uint32(buf.Bytes()) != uint32(limit) {
				t.Fatal("wrong byte order or frame length")
			}
			var got payload
			check(t, readFrame(&buf, limit, &got), nil)
			if got != v {
				t.Fatal("payload changed")
			}
			v.X += "z"
			check(t, writeFrame(io.Discard, limit, v), ErrFrameTooLarge)
			// A length alone suffices to reject the frame, before reading its body.
			check(t, readFrame(bytes.NewReader(binary.BigEndian.AppendUint32(nil, uint32(limit+1))), limit, &got), ErrFrameTooLarge)
		})
	}
	var buf bytes.Buffer
	h := NewHello(Control, NewID(), "")
	w := NewWelcome(h, NewID(), "")
	check(t, WriteHello(shortWriter{}, h), io.ErrShortWrite)
	check(t, WriteHello(&buf, h), nil)
	check(t, WriteWelcome(&buf, w), nil)
	first, err := ReadHello(iotest.OneByteReader(&buf))
	check(t, err, nil)
	if first != h {
		t.Fatal("HELLO changed")
	}
	second, err := ReadWelcome(&buf)
	check(t, err, nil)
	if second.ConnectionID != w.ConnectionID || buf.Len() != 0 {
		t.Fatal("read crossed frame boundary")
	}
	_, err = ReadHello(bytes.NewReader([]byte{0, 0, 0, 0}))
	check(t, err, ErrInvalidFrame)
	_, err = ReadHello(bytes.NewReader([]byte{0, 0, 0, 3, 1}))
	check(t, err, io.ErrUnexpectedEOF)
	_, err = ReadHello(bytes.NewReader(binary.LittleEndian.AppendUint32(nil, 100)))
	check(t, err, ErrFrameTooLarge)
	_, err = ReadHello(bytes.NewReader(binary.BigEndian.AppendUint32(nil, math.MaxUint32)))
	check(t, err, ErrFrameTooLarge)

	a, b := sessions(t, Control, false)
	check(t, a.WriteRequest(&buf, ToServer, Request{Operation: "service.status"}), nil)
	raw := string(buf.Bytes()[4:])
	for name, s := range map[string]string{
		"duplicate":           strings.Replace(raw, `"v":2`, `"v":2,"\u0076":2`, 1),
		"unknown":             strings.Replace(raw, `"v":2`, `"v":2,"V":2`, 1),
		"unknown body":        strings.Replace(raw, "{}", `{"path":"forbidden"}`, 1),
		"duplicate body":      strings.Replace(raw, "{}", `{"x":1,"x":1}`, 1),
		"null body":           strings.Replace(raw, "{}", "null", 1),
		"wrong body":          strings.Replace(raw, "{}", "[]", 1),
		"version":             strings.Replace(raw, `"v":2`, `"v":3`, 1),
		"float":               strings.Replace(raw, `"v":2`, `"v":2.0`, 1),
		"exponent":            strings.Replace(raw, `"v":2`, `"v":2e0`, 1),
		"numeric seq":         strings.Replace(raw, `"seq":"1"`, `"seq":1`, 1),
		"noncanonical seq":    strings.Replace(raw, `"seq":"1"`, `"seq":"01"`, 1),
		"escaped number":      strings.Replace(raw, `"seq":"1"`, `"seq":"\u0031"`, 1),
		"exponent seq":        strings.Replace(raw, `"seq":"1"`, `"seq":"1e0"`, 1),
		"padded seq":          strings.Replace(raw, `"seq":"1"`, `"seq":" 1"`, 1),
		"signed seq":          strings.Replace(raw, `"seq":"1"`, `"seq":"+1"`, 1),
		"overflow":            strings.Replace(raw, `"seq":"1"`, `"seq":"18446744073709551616"`, 1),
		"malformed UTF8":      strings.Replace(raw, "service.status", "service.\xff", 1),
		"trailing data":       raw + "{}",
		"trailing whitespace": raw + " ",
		"oversized array":     strings.Replace(raw, "{}", `{"x":[`+strings.Repeat("0,", maxArray)+"0]}", 1),
		"unknown op":          strings.Replace(raw, "service.status", "service.unknown", 1),
	} {
		t.Run(name, func(t *testing.T) {
			receiver := &Session{connection: b.connection, service: b.service, channel: b.channel}
			if _, err := receiver.ReadRequest(frame([]byte(s)), ToServer); err == nil {
				t.Fatal("malformed frame accepted")
			}
		})
	}
	if validObject([]byte(`{"a":[` + strings.Repeat("0,", maxArray) + "0]}")) {
		t.Fatal("array too large")
	}
	for _, ch := range []Channel{Emergency, Control, Admin, Worker, View, Maint} {
		limit := map[Channel]int{Emergency: 4096, Control: 16384, Admin: 262144, Worker: 16384, View: 65536, Maint: 16384}[ch]
		_, err = readRequest(bytes.NewReader(binary.BigEndian.AppendUint32(nil, uint32(limit+1))), ch, ToServer)
		check(t, err, ErrFrameTooLarge)
	}
	// Admin messages do not all receive the larger config allowance.
	_, err = readRequest(frame([]byte(`{"op":"policy.allow","body":"`+strings.Repeat("a", RequestLimit)+`"}`)), Admin, ToServer)
	check(t, err, ErrFrameTooLarge)
	t.Run("reply-limits", testReplies)
}

func testReplies(t *testing.T) {
	for _, tc := range []struct {
		channel Channel
		op      string
		limit   int
		id      string
	}{
		{Control, "service.status", StatusLimit, ""},
		{Control, "pair.begin", ReplyLimit, NewID()},
	} {
		a, b := sessions(t, tc.channel, false)
		var buf bytes.Buffer
		check(t, a.WriteRequest(&buf, ToServer, Request{Operation: tc.op, OperationID: tc.id}), nil)
		_, err := b.ReadRequest(&buf, ToServer)
		check(t, err, nil)
		p := Reply{Operation: tc.op, OperationID: tc.id, Code: "ok"}
		bad := p
		bad.Sequence = 2
		check(t, b.WriteReply(&buf, ToClient, bad), ErrSequence)
		bad = p
		bad.ConnectionID = NewID()
		check(t, b.WriteReply(&buf, ToClient, bad), ErrInvalidBinding)
		bad = p
		bad.RuntimeReady = true
		check(t, b.WriteReply(&buf, ToClient, bad), ErrInvalidFrame)
		bad = p
		bad.Body.RouteID, bad.Body.RouteToken = NewID(), NewNonce()
		check(t, b.WriteReply(&buf, ToClient, bad), ErrAccessDenied)
		p.Body.Page = []Projection{{ID: NewID(), Status: strings.Repeat("x", tc.limit)}}
		check(t, b.WriteReply(&buf, ToClient, p), ErrFrameTooLarge)
		if buf.Len() != 0 {
			t.Fatal("oversized reply partially written")
		}
		_, err = a.ReadReply(bytes.NewReader(binary.BigEndian.AppendUint32(nil, uint32(tc.limit+1))), ToClient)
		check(t, err, ErrFrameTooLarge)
	}
}

func testHandshakeAndSequence(t *testing.T) {
	if ValidID(strings.Repeat("0", 32)) || ValidNonce(strings.Repeat("0", 64)) || ValidID(strings.Repeat("F", 32)) {
		t.Fatal("zero or noncanonical ID accepted")
	}
	h := NewHello(View, NewID(), NewNonce())
	w := NewWelcome(h, NewID(), NewID())
	if len(h.ClientNonce) != 64 || len(w.ServerNonce) != 64 || len(w.ConnectionID) != 32 || len(h.RouteToken) != 64 {
		t.Fatal("wrong identifier sizes")
	}
	for _, change := range []func(*Welcome){
		func(w *Welcome) { w.ClientNonce = NewNonce() },
		func(w *Welcome) { w.ServerNonce = w.ClientNonce },
		func(w *Welcome) { w.InstallationID = NewID() },
		func(w *Welcome) { w.ConnectionID = w.ConnectionID[:31] },
		func(w *Welcome) { w.WorkerEpoch = "" },
		func(w *Welcome) { w.Channel = Worker },
		func(w *Welcome) { w.Capabilities = []string{"SignBytes"} },
	} {
		bad := w
		change(&bad)
		_, err := NewSession(h, bad, true)
		check(t, err, ErrInvalidBinding)
	}
	for _, persistent := range []bool{false, true} {
		a, b := sessions(t, Control, persistent)
		var buf bytes.Buffer
		q := Request{Operation: "service.status"}
		for seq := uint64(1); seq <= 3; seq++ {
			if !persistent && seq == 2 {
				check(t, a.WriteRequest(&buf, ToServer, q), ErrSequence)
				break
			}
			check(t, a.WriteRequest(&buf, ToServer, q), nil)
			if persistent {
				check(t, a.WriteRequest(&buf, ToServer, q), ErrPending)
			}
			cmd, err := b.ReadRequest(&buf, ToServer)
			check(t, err, nil)
			if cmd.Request.Sequence != seq || cmd.Request.Body != nil {
				t.Fatal("invalid decoded command")
			}
			if _, ok := cmd.Body.(Empty); !ok {
				t.Fatal("untyped business payload")
			}
			p := Reply{Operation: q.Operation, Code: "ok"}
			check(t, b.WriteReply(&buf, ToClient, p), nil)
			result, err := a.ReadReply(&buf, ToClient)
			check(t, err, nil)
			if result.Sequence != seq {
				t.Fatal("incorrect reply sequence")
			}
		}
	}
	a, b := sessions(t, Control, true)
	var buf bytes.Buffer
	check(t, a.WriteRequest(&buf, ToServer, Request{Operation: "service.status", Sequence: 2}), ErrSequence)
	check(t, a.WriteRequest(&buf, ToServer, Request{Operation: "service.status"}), nil)
	wire := bytes.Clone(buf.Bytes())
	_, other := sessions(t, Control, true)
	_, err := other.ReadRequest(bytes.NewReader(wire), ToServer)
	check(t, err, ErrInvalidBinding)
	_, err = b.ReadRequest(&buf, ToServer)
	check(t, err, nil)
	check(t, b.WriteReply(&buf, ToClient, Reply{Operation: "service.status", Code: "ok"}), nil)
	_, err = b.ReadRequest(bytes.NewReader(wire), ToServer)
	check(t, err, ErrSequence)
	a, b = sessions(t, Control, true)
	a.dirs[0].last = math.MaxUint64
	check(t, a.WriteRequest(&buf, ToServer, Request{Operation: "service.status"}), ErrSequence)
	skipped := bytes.Replace(wire, []byte(`"seq":"1"`), []byte(`"seq":"2"`), 1)
	var original Request
	check(t, readFrame(bytes.NewReader(wire), RequestLimit, &original), nil)
	b.connection, b.service = original.ConnectionID, original.ServiceEpoch
	_, err = b.ReadRequest(bytes.NewReader(skipped), ToServer)
	check(t, err, ErrSequence)
}
