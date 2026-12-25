package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"reflect"
	"strings"
	"testing"
)

// Only the address source and deployment are scripted here. The separate
// TestWrongHostKeyStopsBeforeDeployment exercises real strict OpenSSH rejection.
func TestControllerRetryUsesFreshHintAndPreparation(t *testing.T) {
	old := netip.MustParseAddr("192.168.40.21")
	next := netip.MustParseAddr("172.20.50.42")
	badKey := errors.New("fixture: untrusted identity")
	for _, tc := range []struct {
		name       string
		second     netip.Addr
		prepareErr error
	}{{"moved", next, nil}, {"old address reassigned", old, badKey}} {
		t.Run(tc.name, func(t *testing.T) {
			// No trailing newline: a piped last address is still usable.
			hints := manualControllerAddress("", strings.NewReader(old.String()+"\r\n"+tc.second.String()), io.Discard)
			var events []string
			prepared := 0
			bootstrap := controllerBootstrap{address: func(ctx context.Context) (netip.Addr, error) {
				events = append(events, "resolve")
				return hints(ctx)
			}, prepare: func(ctx context.Context, ip netip.Addr) (preparedAttempt, error) {
				if _, ok := ctx.Deadline(); !ok {
					t.Fatal("unbounded deployment")
				}
				events = append(events, "verify "+ip.String())
				prepared++
				if prepared == 2 && tc.prepareErr != nil {
					return preparedAttempt{}, tc.prepareErr
				}
				return preparedAttempt{start: func(session context.Context) error {
					if session.Err() != nil || ctx.Err() != context.Canceled {
						t.Fatal("setup and session must have independent lifetimes")
					}
					events = append(events, "session "+ip.String())
					if prepared == 1 {
						return fmt.Errorf("data channel: %w", errLinkLost)
					}
					return nil
				}, release: func() { events = append(events, "release") }}, nil
			}}
			err := bootstrap.run(context.Background(), netip.Addr{}, true, io.Discard)
			want := []string{"resolve", "verify " + old.String(), "session " + old.String(), "release", "resolve", "verify " + tc.second.String()}
			if tc.prepareErr == nil {
				want = append(want, "session "+tc.second.String(), "release")
			}
			if !errors.Is(err, tc.prepareErr) || !reflect.DeepEqual(events, want) {
				t.Fatalf("got %v, %v; want %v, %v", events, err, want, tc.prepareErr)
			}
		})
	}
}

func TestControllerRetryIsBoundedAndFailClosed(t *testing.T) {
	for _, tc := range []struct {
		name          string
		retry, cancel bool
		cause         error
		attempts      int
	}{
		{"disabled", false, false, errLinkLost, 1}, {"at most once", true, false, errLinkLost, 2},
		{"clean stop", true, false, nil, 1}, {"Ctrl+C", true, false, context.Canceled, 1},
		{"cancel wins over disconnect", true, true, errLinkLost, 1}, {"signaling EOF", true, false, io.EOF, 1},
		{"timeout", true, false, context.DeadlineExceeded, 1}, {"untyped error", true, false, errors.New(errLinkLost.Error()), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var resolved, prepared, released int
			start := func(context.Context) error {
				if tc.cancel {
					cancel()
				}
				return tc.cause
			}
			b := controllerBootstrap{
				address: func(context.Context) (netip.Addr, error) { resolved++; return netip.MustParseAddr("192.168.42.8"), nil },
				prepare: func(context.Context, netip.Addr) (preparedAttempt, error) {
					prepared++
					return preparedAttempt{start: start, release: func() { released++ }}, nil
				},
			}
			err := b.run(ctx, netip.Addr{}, tc.retry, io.Discard)
			want := tc.cause
			if tc.cancel {
				want = context.Canceled
			}
			if !errors.Is(err, want) || resolved != tc.attempts || prepared != resolved || released != resolved {
				t.Fatalf("resolve/prepare/release=%d/%d/%d err=%v", resolved, prepared, released, err)
			}
		})
	}
}

func TestInvalidHintStopsBeforePreparation(t *testing.T) {
	local := netip.MustParseAddr("192.168.42.3")
	for _, s := range []string{"invalid", "127.0.0.1", "203.0.113.4", "fd00::1", local.String()} {
		b := controllerBootstrap{address: manualControllerAddress(s, nil, io.Discard)}
		// Nil prepare/session are deliberately unreachable.
		if err := b.run(context.Background(), local, true, io.Discard); err == nil {
			t.Errorf("accepted %s", s)
		}
	}
}
