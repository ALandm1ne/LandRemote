package rendezvous

import (
	"bytes"
	"encoding/base64"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAssistStrictWireSchema(t *testing.T) {
	enc := base64.RawURLEncoding.EncodeToString
	route := enc(make([]byte, 32))
	attempt := enc(make([]byte, 16))
	for _, valid := range []assistMessage{
		{Type: "create", Route: route, TTL: 60},
		{Type: "refresh", Route: route, TTL: 86400},
		{Type: "join", Route: route, Attempt: attempt},
		{Type: "data", Attempt: attempt, Data: "AA"},
		{Type: "data", Attempt: attempt, Data: enc(make([]byte, 32768))},
		{Type: "cancel"}, {Type: "close"},
		{Type: "error", Code: "assist_rate_limited"},
	} {
		raw, err := marshalAssist(valid)
		if err != nil {
			t.Fatal(err)
		}
		valid.V = 1
		if got, err := parseAssist(raw); err != nil || got != valid {
			t.Fatalf("round trip %s: %v", valid.Type, err)
		}
	}
	for _, raw := range []string{
		`null`, `[]`, `{"v":1,"type":"close"}{}`, `{"type":"close"}`, `{"V":1,"type":"close"}`,
		`{"v":"1","type":"close"}`, `{"v":1,"type":"cancel","attempt":null}`,
		`{"v":1,"type":"close","\u0074ype":"cancel"}`, `{"v":1,"type":"close","other":""}`,
		`{"v":1,"type":"error","code":"offline"}`, `{"v":1,"type":"release"}`,
		`{"v":1,"type":"created","ttl":59}`, `{"v":1,"type":"refreshed","ttl":86401}`,
		`{"v":1,"type":"created","ttl":60.0}`, `{"v":1,"type":"created","TTL":60}`,
		`{"v":1,"type":"join","route":"` + route + `","attempt":"` + attempt + `=="}`,
		`{"v":1,"type":"create","route":"` + route[:42] + `B","ttl":60}`,
		`{"v":1,"type":"reserved","attempt":"` + attempt[:21] + `B"}`,
		`{"v":1,"type":"consume","attempt":"` + attempt[:20] + `"}`,
		`{"v":1,"type":"data","attempt":"` + attempt + `","data":"AA\n"}`,
		`{"v":1,"type":"data","attempt":"` + attempt + `","data":"AB"}`,
		`{"v":1,"type":"data","attempt":"` + attempt + `","data":""}`,
		`{"v":1,"type":"data","attempt":"` + attempt + `","data":"` + enc(make([]byte, 32769)) + `"}`,
	} {
		if _, err := parseAssist([]byte(raw)); err == nil {
			t.Errorf("accepted %.100q", raw)
		}
	}
}

func TestAssistWSTextOnlyAndLegacyBinary(t *testing.T) {
	for _, tc := range []struct {
		name             string
		wire             []byte
		textOnly, reject bool
	}{
		{"binary", []byte{0x82, 1, 'b'}, true, true},
		{"binary-fragment", []byte{0x02, 1, 'b'}, true, true},
		{"text-fragments", []byte{0x01, 1, 'a', 0x80, 1, 'b'}, true, false},
		{"legacy-binary", []byte{0x82, 2, 'a', 'b'}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, peer := net.Pipe()
			defer peer.Close()
			ws := newWSConn(local, nil, true, 0)
			defer ws.Abort()
			_ = local.SetReadDeadline(time.Now().Add(time.Second))
			go peer.Write(tc.wire)
			read := ws.ReadMessage
			if tc.textOnly {
				read = ws.ReadTextMessage
			}
			raw, err := read()
			if tc.reject {
				if !errors.Is(err, errWSProtocol) {
					t.Fatalf("binary input: %v", err)
				}
			} else if err != nil || !bytes.Equal(raw, []byte("ab")) {
				t.Fatalf("message %q: %v", raw, err)
			}
		})
	}
}

type assistBlockedSocket struct {
	net.Conn
	writing chan struct{}
	closes  atomic.Int32
}

func (c *assistBlockedSocket) Write(p []byte) (int, error) {
	select {
	case c.writing <- struct{}{}:
	default:
	}
	return c.Conn.Write(p)
}

func (c *assistBlockedSocket) Close() error {
	c.closes.Add(1)
	return c.Conn.Close()
}

func TestAssistWSAbortInterruptsWriterAndClose(t *testing.T) {
	local, peer := net.Pipe()
	defer peer.Close()
	c := &assistBlockedSocket{Conn: local, writing: make(chan struct{}, 1)}
	ws := newWSConn(c, nil, false, 0)
	done := make(chan struct{}, 3)
	go func() {
		_ = ws.WriteText([]byte(strings.Repeat("x", 1024)))
		done <- struct{}{}
	}()
	select {
	case <-c.writing:
	case <-time.After(time.Second):
		t.Fatal("writer did not start")
	}
	go func() { ws.Close(); done <- struct{}{} }()
	<-ws.closed
	go func() { ws.Abort(); ws.Abort(); done <- struct{}{} }()
	timeout := time.After(time.Second)
	for range 3 {
		select {
		case <-done:
		case <-timeout:
			t.Fatal("Abort waited for a blocked write")
		}
	}
	if c.closes.Load() != 1 {
		t.Fatalf("closed socket %d times", c.closes.Load())
	}
}
