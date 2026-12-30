package rendezvous

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestAssistClientDrainOnClose(t *testing.T) {
	directory := NewServer(ServerConfig{AssistEnable: true})
	server := httptest.NewServer(directory.Handler())
	defer server.Close()
	defer directory.CloseAll()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cfg := AssistDialConfig{URL: "ws://" + server.Listener.Addr().String()}
	host, err := DialAssistHost(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	helper, err := DialAssistHelper(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer helper.Close()
	a, err := host.AcceptAttempt(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Consume(ctx); err != nil {
		t.Fatal(err)
	}
	if err := helper.WaitConsumed(ctx); err != nil {
		t.Fatal(err)
	}
	want := bytes.Repeat([]byte("last"), 10000)
	if _, err := a.Conn().Write(want); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-helper.stream.client.done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	got, err := io.ReadAll(helper.Conn())
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("received %d of %d bytes before close: %v", len(got), len(want), err)
	}
}

func TestAssistClientAutomaticRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := isolatedAssistClient(t)
		defer c.shutdown(net.ErrClosed)
		go c.refreshLoop(30 * time.Second)
		synctest.Wait()
		for range 2 {
			time.Sleep(30 * time.Second)
			synctest.Wait()
			c.mu.Lock()
			out := c.out
			c.out = nil
			c.mu.Unlock()
			if len(out) != 1 || out[0].Type != "refresh" || out[0].Route != c.route || out[0].TTL != 60 {
				t.Fatalf("refresh: %+v", out)
			}
			if err := c.dispatch(assistMessage{Type: "refreshed", TTL: 60}); err != nil {
				t.Fatal(err)
			}
		}
		c.mu.Lock()
		c.current.command = "consume"
		c.mu.Unlock()
		if err := c.dispatch(assistMessage{Type: "consumed", Attempt: c.current.key}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if len(c.out) != 0 || c.err != nil {
			t.Fatalf("unexpected post-consume refresh: %+v, %v", c.out, c.err)
		}
	})
}

func TestAssistClientPinnedWSSAndCancellation(t *testing.T) {
	directory := NewServer(ServerConfig{AssistEnable: true})
	server := httptest.NewTLSServer(directory.Handler())
	defer server.Close()
	defer directory.CloseAll()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cfg := AssistDialConfig{
		URL:     "wss://assist.example.test/v1/ws",
		CertPin: strings.Repeat("0", 64),
		Policy: fixtureDial(func(ctx context.Context, network, addr string) (net.Conn, error) {
			if network != "tcp" || addr != "assist.example.test:443" {
				t.Fatalf("unexpected dial target %s %s", network, addr)
			}
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		}),
	}
	if h, err := DialAssistHost(ctx, cfg); h != nil || ClassifyTransportError(err) != FailureSecurity {
		t.Fatalf("incorrect pin: %v", err)
	}
	cfg.CertPin = CertFingerprint(server.Certificate())
	host, err := DialAssistHost(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	poll, stop := context.WithCancel(ctx)
	stop()
	if _, err := host.AcceptAttempt(poll); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled accept: %v", err)
	}
	helper, err := DialAssistHelper(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer helper.Close()
	a, err := host.AcceptAttempt(ctx)
	if err != nil || a.Attempt() != helper.Attempt() || a.Attempt() == [16]byte{} {
		t.Fatalf("reservation: %v", err)
	}
	if err := helper.WaitConsumed(poll); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled wait: %v", err)
	}
	cancel()
	select {
	case <-host.client.done:
	case <-time.After(time.Second):
		t.Fatal("dial cancellation did not close the host")
	}
	select {
	case <-helper.stream.client.done:
	case <-time.After(time.Second):
		t.Fatal("dial cancellation did not close the helper")
	}
}
