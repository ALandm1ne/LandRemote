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

func TestWSS(t *testing.T) {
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
	server := &http.Server{Handler: rv.NewServer(rv.ServerConfig{EnrollmentToken: "test-enrollment"}).Handler()}
	go server.Serve(listener)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	host, _ := rv.NewEphemeralIdentity()
	mac, _ := rv.NewEphemeralIdentity()
	code, _ := rv.GeneratePairCode()
	url := "wss://" + listener.Addr().String() + "/v1/ws"
	q := request{Mode: "wss", Address: url, Token: "test-enrollment", Code: code, Pin: strings.Repeat("0", 64)}
	if _, err := pair(ctx, mac, q); err == nil {
		t.Fatal("wrong pin")
	}
	q.Pin = pin
	done := make(chan rv.PairResult, 1)
	go func() {
		result, e := rv.RunPairHost(ctx, rv.ClientConfig{URL: url, Identity: host, Token: q.Token, CertPin: pin}, code, "Windows", time.Minute)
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
