package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"landremote/internal/rendezvous"
	"landremote/internal/winmedia"
)

func TestPairedSourceEndEvidence(t *testing.T) {
	for _, c := range []struct {
		cause error
		want  string
	}{
		{nil, rendezvous.ByeLocalClose}, {context.Canceled, rendezvous.ByeLocalClose},
		{winmedia.ErrWindowClosed, rendezvous.ByeLocalClose},
		{fmt.Errorf("source: %w", winmedia.ErrOrdinaryDesktopUnavailable), byeDesktopUnavailable},
		{winmedia.ErrSelectionRequired, byeSourceFailed}, // display resize is not proof of a lock
		{errors.New("desktop_unavailable"), byeSourceFailed},
	} {
		if got := sourceByeReason(c.cause); got != c.want {
			t.Errorf("source=%v: got %s, want %s", c.cause, got, c.want)
		}
	}
	if !errors.Is(winmedia.ErrOrdinaryDesktopUnavailable, winmedia.ErrSelectionRequired) {
		t.Fatal("changed standalone selection-required contract")
	}
}

func TestViewerEndMessageUsesOnlyVerifiedReasons(t *testing.T) {
	for _, c := range []struct {
		payload   string
		connected bool
		want      string
	}{
		{`{"reason":"desktop_unavailable"}`, true, "远控会话已结束：被控端的普通桌面不可用"},
		{`{"reason":"desktop_unavailable"}`, false, "暂不可连接：被控端的普通桌面不可用"},
		{`{"reason":"host_unavailable"}`, true, "被控端暂未就绪"}, // also used by older hosts without a precise cause
		{`{"reason":"source_failed"}`, true, "被控端无法继续共享画面"},
		{`{"reason":"local_close"}`, true, "查看器已关闭"},
		{`{"reason":"revoked"}`, true, "远控会话已中断"},
		{`{"reason":"untrusted debug data"}`, false, "查看器连接失败"},
		{`{"reason":"local_close",`, true, "远控会话已中断"},
	} {
		cause := parseHostVideoEnd([]byte(c.payload)).cause()
		if cause != nil {
			cause = fmt.Errorf("viewer: %w", cause)
		}
		if got := viewerEndMessage(cause, c.connected); !strings.HasPrefix(got, c.want) || strings.Contains(got, "untrusted") {
			t.Errorf("%s -> %q, want %q", c.payload, got, c.want)
		}
	}
	if got := viewerEndMessage(errors.New("desktop_unavailable"), true); !strings.HasPrefix(got, "远控会话已中断") {
		t.Fatalf("inferred a desktop switch from an untyped local error: %s", got)
	}
}

// Exercise the pre-media path: only this host's signed BYE on this session
// may display the remote-desktop refusal, not a peer at another session.
func TestViewerDesktopRefusalAtHello(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	host, _ := rendezvous.NewEphemeralIdentity()
	viewer, _ := rendezvous.NewEphemeralIdentity()
	_, store := pairStores(t, host, viewer)
	sig := newTestSignal()
	done := make(chan error, 1)
	go func() {
		done <- RunPairedVideoController(ctx, PairedVideoControllerConfig{Identity: viewer, PeerID: host.DeviceID, Store: store, Client: sig, SampleEndpoint: func(context.Context) (endpoint, error) { return endpoint{}, nil }, OfferTimeout: time.Minute})
	}()
	hello := simAwait(t, ctx, sig.out).Envelope
	if hello.Kind != rendezvous.KindHello {
		t.Fatalf("expected hello, got %s", hello.Kind)
	}
	send := func(id *rendezvous.Identity, session, reason string) {
		t.Helper()
		env, err := rendezvous.SignEnvelope(id, viewer.DeviceID, rendezvous.KindBye, session, hello.Epoch+1, 0, rendezvous.ByePayload{Reason: reason}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		sig.in <- rendezvous.RelayMessage{From: host.DeviceID, Envelope: env}
	}
	other, _ := rendezvous.RandomHex(16)
	send(host, other, rendezvous.ByeLocalClose)
	send(viewer, hello.SessionID, rendezvous.ByeLocalClose)
	send(host, hello.SessionID, byeDesktopUnavailable)
	if err := simAwait(t, ctx, done); !errors.Is(err, hostVideoEnd(byeDesktopUnavailable)) {
		t.Fatalf("did not stop at authenticated desktop refusal: %v", err)
	}
}
