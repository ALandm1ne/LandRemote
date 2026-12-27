package rendezvous

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
)

// CommitStage records the latest irreversible boundary for a single attempt.
// A partial write is indistinguishable from a complete write at the peer.
type CommitStage uint8

const (
	CommitNone CommitStage = iota
	CommitTCPConnected
	CommitTLSVerified
	CommitDirectReqWriteStarted
	CommitChallengeVerified
	CommitClientProofWriteStarted
	CommitAuthenticated
	CommitEnvelopeSent
	CommitReady
	CommitMediaVerified
)

type FailureClass uint8

const (
	FailureNetwork FailureClass = iota
	FailureAvailability
	FailureConfiguration
	FailureCredential
	FailureSecurity
	FailureAuthorization
	FailureHandshakeAmbiguous
	FailureCommitUnknown
	FailureProtocol
	FailureResource
	FailureCancelled
)

// TransportError carries the observation at the failing operation. Unwrap
// preserves the existing errors.Is checks for peer and replay failures.
type TransportError struct {
	Class FailureClass
	Stage CommitStage
	Err   error
}

func (e *TransportError) Error() string {
	if e.Err == nil {
		return "transport failed"
	}
	return e.Err.Error()
}
func (e *TransportError) Unwrap() error { return e.Err }

// ClassifyTransportError never infers a retryable failure from arbitrary
// strings, including remote text, or consults a possibly expired context.
func ClassifyTransportError(err error) FailureClass {
	var te *TransportError
	var cert *tls.CertificateVerificationError
	var name x509.HostnameError
	var authority x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	var network net.Error
	switch {
	case errors.Is(err, ErrPeerUnknown), errors.Is(err, ErrPeerRevoked), errors.Is(err, ErrStoreCorrupt), errors.Is(err, ErrSessionClosed):
		return FailureAuthorization
	case errors.Is(err, ErrBadSignature), errors.Is(err, ErrReplayedNonce), errors.Is(err, ErrClockSkew),
		errors.Is(err, ErrStaleEpoch), errors.Is(err, ErrWrongRecipient), errors.As(err, &cert),
		errors.As(err, &name), errors.As(err, &authority), errors.As(err, &invalid):
		return FailureSecurity
	case errors.Is(err, ErrDirectReplayFull), errors.Is(err, ErrReplayFull), errors.Is(err, ErrDirectPairAttempts):
		return FailureResource
	case errors.Is(err, errPairProof), errors.Is(err, errProbeAuthRejected):
		return FailureCredential
	case errors.As(err, &te):
		return te.Class
	case errors.Is(err, context.Canceled):
		return FailureCancelled
	case errors.Is(err, ErrEgressDenied), errors.Is(err, ErrEgressUnverified), errors.As(err, &network):
		return FailureNetwork
	default:
		return FailureProtocol
	}
}

// CanFallback requires a positive precommit observation from a transport.
// The coordinator additionally enforces its session and TLS downgrade rules.
func CanFallback(err error, allow bool) bool {
	var te *TransportError
	if !allow || !errors.As(err, &te) || te.Err == nil || te.Stage >= CommitDirectReqWriteStarted {
		return false
	}
	class := ClassifyTransportError(err)
	return class == FailureNetwork || class == FailureAvailability
}

func directFailure(stage CommitStage, err error) error {
	class := ClassifyTransportError(err)
	switch {
	case class == FailureSecurity || class == FailureAuthorization || class == FailureCredential || class == FailureResource:
	case errors.Is(err, ErrDirectFrame):
		class = FailureProtocol
	case stage >= CommitClientProofWriteStarted:
		class = FailureCommitUnknown
	case stage >= CommitDirectReqWriteStarted:
		class = FailureHandshakeAmbiguous
	}
	return &TransportError{Class: class, Stage: stage, Err: err}
}
