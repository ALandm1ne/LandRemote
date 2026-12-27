package manageipc

import "errors"

// These codes are safe to return over IPC. Never relay a decoder error or raw
// frame to the caller, since a request may contain credentials.
var (
	ErrFrameTooLarge     = errors.New("frame-too-large")
	ErrInvalidFrame      = errors.New("invalid-frame")
	ErrInvalidBinding    = errors.New("invalid-binding")
	ErrSequence          = errors.New("invalid-sequence")
	ErrAccessDenied      = errors.New("access-denied")
	ErrConflict          = errors.New("conflict")
	ErrOperationMismatch = errors.New("operation-mismatch")
	ErrExpired           = errors.New("operation-expired")
	ErrUnknown           = errors.New("result-unknown")
	ErrPending           = errors.New("pending")
	ErrBusy              = errors.New("busy")
	ErrRevisionExhausted = errors.New("revision-exhausted")
)

func validCode(code string) bool {
	switch code {
	case "ok", "unsupported", "unavailable", "cancelled", "recovery-required", "upgrade-required",
		ErrFrameTooLarge.Error(), ErrInvalidFrame.Error(), ErrInvalidBinding.Error(), ErrSequence.Error(),
		ErrAccessDenied.Error(), ErrConflict.Error(), ErrOperationMismatch.Error(), ErrExpired.Error(),
		ErrUnknown.Error(), ErrPending.Error(), ErrBusy.Error(), ErrRevisionExhausted.Error():
		return true
	}
	return false
}
