//go:build darwin || linux

package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	rv "landremote/internal/rendezvous"
)

func state(t *testing.T) string {
	dir := filepath.Join(t.TempDir(), "state")
	return dir
}
func run(t *testing.T, dir string, q request) reply {
	t.Helper()
	var in, out bytes.Buffer
	if err := json.NewEncoder(&in).Encode(q); err != nil {
		t.Fatal(err)
	}
	serve(t.Context(), dir, &in, &out)
	var r reply
	if err := json.Unmarshal(out.Bytes(), &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestDirectTransaction(t *testing.T) {
	for _, action := range []string{"confirm", "cancel", "wrongSAS", "EOF", "wrongID"} {
		t.Run(action, func(t *testing.T) {
			dir := state(t)
			initial := run(t, dir, request{Op: "list"})
			if initial.Status != "ready" || initial.Local == "" {
				t.Fatal(initial)
			}
			host, err := rv.NewEphemeralIdentity()
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ready := make(chan request, 1)
			done := make(chan rv.PairResult, 1)
			go func() {
				result, err := rv.RunDirectPairHost(ctx, rv.DirectPairHostConfig{ListenAddr: "127.0.0.1:0", Identity: host, Label: "Windows", OnListening: func(a net.Addr, code string) {
					ready <- request{Op: "pair", Mode: "direct", Address: a.String(), Code: strings.ToLower(code), Label: "Mac"}
				}})
				if err != nil {
					t.Error(err)
				}
				done <- result
			}()
			input, w := io.Pipe()
			reader, writer := io.Pipe()
			defer w.Close()
			defer reader.Close()
			go func() { defer writer.Close(); serve(ctx, dir, input, writer) }()
			enc, dec := json.NewEncoder(w), json.NewDecoder(reader)
			select {
			case q := <-ready:
				if err := enc.Encode(q); err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			var pending reply
			if err := dec.Decode(&pending); err != nil || pending.Status != "verify" || pending.Peer == nil || pending.Peer.ID != host.DeviceID {
				t.Fatal(err, pending)
			}
			res := <-done
			if pending.SAS != res.SAS || len(res.SAS) != 6 || res.Peer.Label != "Mac" || rv.ShortID(res.Peer.DeviceID) != initial.Local {
				t.Fatal("pair mismatch")
			}
			if records, err := rv.NewPeerStore(dir).List(); err != nil || len(records) != 0 {
				t.Fatal("premature trust")
			}
			if run(t, dir, request{Op: "list"}).Status != "error" {
				t.Fatal("concurrent access")
			}
			a := request{Op: "confirm", SAS: pending.SAS, ID: host.DeviceID}
			switch action {
			case "cancel":
				a.Op = "cancel"
			case "wrongSAS":
				a.SAS = "xxxxxx"
			case "wrongID":
				a.ID = res.Peer.DeviceID
			}
			if action != "EOF" {
				if err := enc.Encode(a); err != nil {
					t.Fatal(err)
				}
			}
			w.Close()
			var final reply
			if err := dec.Decode(&final); err != nil {
				t.Fatal(err)
			}
			if err := dec.Decode(&reply{}); err != io.EOF {
				t.Fatal("extra output")
			}
			listed := run(t, dir, request{Op: "list"})
			if listed.Status != "ready" || listed.Local != initial.Local {
				t.Fatal("identity changed")
			}
			if action != "confirm" {
				if final.Status != "error" || len(listed.Peers) != 0 {
					t.Fatal("unexpected trust")
				}
				return
			}
			if final.Status != "ready" || len(listed.Peers) != 1 || listed.Peers[0].ID != host.DeviceID {
				t.Fatal("missing device")
			}
			for _, f := range []string{"device-key.json", "paired-peers.json"} {
				if st, e := os.Stat(filepath.Join(dir, f)); e != nil || st.Mode().Perm() != 0600 {
					t.Fatal("unexpected permissions")
				}
			}
			if r := run(t, dir, request{Op: "remove", ID: host.DeviceID}); r.Status != "ready" || len(r.Peers) != 0 {
				t.Fatal("remove failed")
			}
		})
	}
}

func setBuiltinSignal(t *testing.T, address, pin, token string) {
	t.Helper()
	oldURL, oldPin, oldToken := defaultSignalURL, defaultSignalCertPin, defaultSignalToken
	t.Cleanup(func() {
		defaultSignalURL, defaultSignalCertPin, defaultSignalToken = oldURL, oldPin, oldToken
	})
	defaultSignalURL, defaultSignalCertPin, defaultSignalToken = address, pin, token
}

func TestBuiltinSignalList(t *testing.T) {
	const host = "signal.example.test:8443"
	const address = "wss://" + host + "/v1/ws"
	const token = "test-enrollment"
	pin := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, url, pin, wantHost string
	}{
		{"empty", "", "", ""},
		{"pinned", address, pin, host},
		{"system CA", address, "", host},
		{"invalid URL", "wss://", pin, ""},
		{"insecure", "ws://" + host, pin, ""},
		{"invalid pin", address, "invalid", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setBuiltinSignal(t, tc.url, tc.pin, token)
			var out bytes.Buffer
			serve(t.Context(), state(t), strings.NewReader(`{"op":"list"}`), &out)
			var r reply
			if err := json.Unmarshal(out.Bytes(), &r); err != nil {
				t.Fatal(err)
			}
			enabled := tc.wantHost != ""
			if r.Status != "ready" || r.BuiltinSignal != enabled || r.BuiltinSignalHost != tc.wantHost {
				t.Fatal("incorrect built-in signal metadata")
			}
			if r.BuiltinAssist != enabled || len(r.LocalID) != 64 || rv.ShortID(r.LocalID) != r.Local {
				t.Fatal("incorrect assistance availability or public device ID")
			}
			for _, secret := range []string{token, pin, "wss://", "/v1/ws"} {
				if strings.Contains(out.String(), secret) {
					t.Fatal("list exposed private signal settings")
				}
			}
			if _, err := pairingSignalConfig(request{Mode: "wss"}); (err == nil) != enabled {
				t.Fatal("empty address must select only a valid built-in signal")
			}
		})
	}
}

func TestPairOnlySignalMetadata(t *testing.T) {
	setBuiltinSignal(t, "wss://signal.example.test/other/ws", "", "")
	r := run(t, state(t), request{Op: "list"})
	if !r.BuiltinSignal || r.BuiltinSignalHost != "signal.example.test" || r.BuiltinAssist {
		t.Fatal("a custom pairing path must not enable built-in assistance")
	}
}

func TestPairingSignalCredentialsStayWithDestination(t *testing.T) {
	const address = "wss://signal.example.test:8443/v1/ws"
	const custom = "wss://custom.example.test/v1/ws"
	const token = "test-enrollment"
	pin := strings.Repeat("a", 64)
	setBuiltinSignal(t, address, pin, token)
	cfg, err := pairingSignalConfig(request{Mode: "wss", Address: "  "})
	if err != nil || cfg.URL != address || cfg.Token != token || cfg.CertPin != pin {
		t.Fatal("missing built-in settings")
	}
	for _, q := range []request{
		{Mode: "wss", Address: custom},
		{Mode: "wss", Address: address},
		{Mode: "wss", Address: custom, Pin: strings.Repeat("b", 64)},
		{Mode: "wss", Address: custom, Token: "custom-token"},
	} {
		cfg, err := pairingSignalConfig(q)
		if err != nil || cfg.URL != q.Address || cfg.Token != q.Token || cfg.CertPin != q.Pin {
			t.Fatal("explicit address must use only its own credentials")
		}
	}
	for _, q := range []request{{Pin: pin}, {Token: "custom-token"}, {Token: " "}} {
		if _, err := pairingSignalConfig(q); err == nil {
			t.Fatal("accepted a partial override without an address")
		}
	}
}

func TestWSS(t *testing.T) {
	t.Run("custom", func(t *testing.T) { testWSS(t, false) })
	t.Run("builtin", func(t *testing.T) { testWSS(t, true) })
}

func testWSS(t *testing.T, builtin bool) {
	dir := t.TempDir()
	cert, key := filepath.Join(dir, "cert"), filepath.Join(dir, "key")
	pin, err := rv.GenerateSelfSignedCert(cert, key, []string{"127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := rv.ServerTLSConfig(cert, key)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	if err != nil {
		t.Fatal(err)
	}
	const token = "test-enrollment"
	server := &http.Server{Handler: rv.NewServer(rv.ServerConfig{EnrollmentToken: token}).Handler()}
	go server.Serve(listener)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	host, _ := rv.NewEphemeralIdentity()
	mac, _ := rv.NewEphemeralIdentity()
	code, _ := rv.GeneratePairCode()
	url := "wss://" + listener.Addr().String() + "/v1/ws"
	q := request{Mode: "wss", Address: url, Token: token, Code: code, Pin: strings.Repeat("0", 64)}
	if _, err := pair(ctx, mac, q); err == nil {
		t.Fatal("wrong pin")
	}
	q.Pin = pin
	if builtin {
		setBuiltinSignal(t, url, pin, token)
		q = request{Mode: "wss", Code: code}
	}
	done := make(chan rv.PairResult, 1)
	go func() {
		result, e := rv.RunPairHost(ctx, rv.ClientConfig{URL: url, Identity: host, Token: token, CertPin: pin}, code, "Windows", time.Minute)
		if e != nil {
			t.Error(e)
		}
		done <- result
	}()
	var result rv.PairResult
	for ctx.Err() == nil {
		time.Sleep(75 * time.Millisecond)
		result, err = pair(ctx, mac, q)
		if err == nil {
			break
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.SAS == "" || result.SAS != r.SAS || result.Peer.DeviceID != host.DeviceID || r.Peer.DeviceID != mac.DeviceID {
		t.Fatal("WSS mismatch")
	}
}

func TestInvalidRequests(t *testing.T) {
	dir := state(t)
	code, _ := rv.GeneratePairCode()
	for _, q := range []request{
		{Op: "pair", Mode: "wss", Address: "ws://localhost", Code: code},
		{Op: "pair", Mode: "wss", Address: "wss://host", Pin: "invalid", Code: code},
		{Op: "pair", Mode: "direct", Address: "bad", Code: code},
		{Op: "pair", Mode: "direct", Address: "127.0.0.1:1", Code: "123456"},
		{Op: "confirm"},
	} {
		if r := run(t, dir, q); r.Status != "error" || strings.Contains(r.Message, code) {
			t.Fatal("malformed request accepted or code exposed")
		}
	}
}
