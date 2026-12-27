package rendezvous

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"slices"
	"testing"
	"time"
)

func TestTransportErrorFallback(t *testing.T) {
	for _, tc := range []struct {
		err   error
		class FailureClass
		allow bool
	}{
		{directFailure(CommitNone, &net.DNSError{IsTimeout: true}), FailureNetwork, true},
		{directFailure(CommitNone, &net.OpError{Op: "dial", Err: context.DeadlineExceeded}), FailureNetwork, true},
		{&TransportError{Class: FailureAvailability, Err: io.EOF}, FailureAvailability, true},
		{directFailure(CommitNone, context.Canceled), FailureCancelled, false},
		{directFailure(CommitTCPConnected, x509.HostnameError{}), FailureSecurity, false},
		{directFailure(CommitDirectReqWriteStarted, ErrBadSignature), FailureSecurity, false},
		{directFailure(CommitClientProofWriteStarted, ErrReplayedNonce), FailureSecurity, false},
		{directFailure(CommitClientProofWriteStarted, ErrPeerRevoked), FailureAuthorization, false},
		{directFailure(CommitAuthenticated, ErrDirectReplayFull), FailureResource, false},
		{directFailure(CommitNone, errors.New("unknown")), FailureProtocol, false},
		{&TransportError{Class: FailureCredential, Err: io.EOF}, FailureCredential, false},
		{&TransportError{Class: FailureNetwork, Stage: CommitEnvelopeSent, Err: io.EOF}, FailureNetwork, false},
	} {
		if got := ClassifyTransportError(tc.err); got != tc.class || CanFallback(tc.err, true) != tc.allow ||
			CanFallback(tc.err, false) {
			t.Fatalf("got class %d, fallback %v, want %d, %v", got, CanFallback(tc.err, true), tc.class, tc.allow)
		}
	}
}

type observeDirectWrite struct {
	net.Conn
	stages *[]CommitStage
	writes []CommitStage
	failAt CommitStage
}

func (c *observeDirectWrite) Write(b []byte) (int, error) {
	stages := *c.stages
	var stage CommitStage
	if len(stages) != 0 {
		stage = stages[len(stages)-1]
	}
	c.writes = append(c.writes, stage)
	if stage == c.failAt {
		return 1, nil // the caller cannot know how much the server received
	}
	return c.Conn.Write(b)
}

func TestDirectCommitBeforeWrite(t *testing.T) {
	host, controller := directTestID(t), directTestID(t)
	for _, tc := range []struct {
		name         string
		proof, short bool
	}{
		{"short request", false, true}, {"lost challenge", false, false},
		{"short proof", true, true}, {"lost ACK", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stages []CommitStage
			d, err := NewDirectDialer(DirectConfig{
				Identity:      controller,
				AuthorizePeer: func(id string) bool { return id == host.DeviceID },
				OnStage:       func(stage CommitStage) { stages = append(stages, stage) },
			})
			if err != nil {
				t.Fatal(err)
			}
			client, server := net.Pipe()
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			want := FailureHandshakeAmbiguous
			expected := []CommitStage{CommitDirectReqWriteStarted}
			writes := slices.Clone(expected)
			if tc.proof {
				want = FailureCommitUnknown
				expected = append(expected, CommitChallengeVerified, CommitClientProofWriteStarted)
				writes = append(writes, CommitClientProofWriteStarted)
			}
			stream := &observeDirectWrite{Conn: client, stages: &stages}
			last := expected[len(expected)-1]
			if tc.short {
				stream.failAt = last
			}
			done := make(chan error, 1)
			go func() {
				_, err := d.Handshake(ctx, stream, host.DeviceID, "stage", 1)
				done <- err
			}()
			if tc.proof || !tc.short {
				var req directRequest
				if err := readDirectFrame(server, directHandshakeLimit, &req); err != nil {
					t.Fatal(err)
				}
				if tc.proof {
					h := newDirectHello(host)
					sig := ed25519.Sign(host.Private, directSigningBytes(directTranscript(req, h), "server"))
					if err := writeDirectFrame(server, directHandshakeLimit, directChallenge{h, sig}); err != nil {
						t.Fatal(err)
					}
					if !tc.short {
						if err := readDirectFrame(server, directHandshakeLimit, new(directProof)); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			if !tc.short {
				server.Close()
			}
			err = <-done
			var te *TransportError
			if !errors.As(err, &te) || te.Class != want || te.Stage != last || CanFallback(err, true) ||
				!slices.Equal(stages, expected) || !slices.Equal(stream.writes, writes) {
				t.Fatalf("stages %v writes %v failure %#v", stages, stream.writes, te)
			}
		})
	}
}

func TestTransportErrorCancellationKeepsSecurity(t *testing.T) {
	for _, cause := range []error{ErrBadSignature, ErrPeerRevoked, ErrReplayedNonce, errPairProof} {
		client, server := net.Pipe()
		ctx, cancel := context.WithCancel(t.Context())
		cfg := DirectConfig{HandshakeTimeout: time.Second}
		_, err := cfg.handshake(ctx, client, func(net.Conn) (*DirectConn, error) {
			cancel()
			return nil, cause
		})
		cancel()
		server.Close()
		if !errors.Is(err, cause) || errors.Is(err, context.Canceled) {
			t.Fatalf("lost security result %v: %v", cause, err)
		}
	}
}

func TestDirectSharedListenerHistory(t *testing.T) {
	p := directLoopback(t, TransportTCP, 0)
	next, err := NewDirectListener(p.listener.ln, p.listener.cfg)
	if err != nil {
		t.Fatal(err)
	}
	p.listener = next
	req := directRequest{newDirectHello(p.controller), p.host.DeviceID, p.client.SessionID(), p.client.Epoch()}
	if err := tryDirectRequest(t, p, req, nil); !errors.Is(err, ErrStaleEpoch) {
		t.Fatalf("replacement listener forgot the accepted epoch: %v", err)
	}
}
