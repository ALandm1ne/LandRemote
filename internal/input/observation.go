package input

// Observation is a local, sticky summary for one verified transport. Looking at
// the status after switching windows must not erase evidence of prior progress.
// No peer-supplied data, coordinates, key codes, frame proofs or timing leave
// Host. An applied edge means Device.Apply succeeded, not that an app acted on it.
type Observation struct {
	FocusSeen, FrameIssued, FrameConfirmed bool
	ButtonApplied, KeyApplied              bool
	DeviceFailed                           bool // any device/backend refusal, including lock synchronization
	LastRejection                          Rejection
}

type Rejection uint8

const (
	NotRejected Rejection = iota
	PausedInput
	StaleInput
	OutsidePicture
	InvalidInput
	DeviceUnavailable
)

func (o *Observation) record(kind Kind, down bool, err error) {
	if (kind != Button && kind != Key) || !down {
		return
	}
	switch err {
	case nil:
		if kind == Button {
			o.ButtonApplied = true
		} else {
			o.KeyApplied = true
		}
	case ErrPaused:
		o.LastRejection = PausedInput
	case ErrFrame:
		o.LastRejection = StaleInput
	case ErrOutside:
		o.LastRejection = OutsidePicture
	case ErrDevice:
		o.LastRejection = DeviceUnavailable
	default:
		o.LastRejection = InvalidInput
	}
}

// Observation never renews presentation, a heartbeat or a grant.
func (h *Host) Observation() Observation {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.seen
}
