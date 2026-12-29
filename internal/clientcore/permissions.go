package clientcore

import (
	"errors"
	"strconv"
	"strings"

	"landremote/internal/rendezvous"
)

var ErrReadOnly = errors.New("controller: read-only session")

var ErrAttestation = errors.New("controller: certified render receipts required")

func (r *Request) normalizeMode() error {
	switch r.ControlMode {
	case "":
		// Zero-value legacy requests always mean S1.
		if r.Display || r.FileTransfer {
			return ErrReadOnly
		}
		r.ReadOnly = true
	case "desktop":
		if r.ReadOnly {
			return ErrNegotiation
		}
		if !r.PresentAttestationCaps.ReliableRenderReceipt || !r.PresentAttestationCaps.SupportsReorderID {
			return ErrAttestation
		}
	default:
		return ErrNegotiation
	}
	return nil
}

func validateSDP(s string, control bool) error {
	return ValidateSessionSDP(s, control, false)
}

// ValidateSessionSDP validates the SDP m-line and codec permission boundary.
// When audio is false it preserves the exact legacy video-only / control checks.
// When audio is true it permits a single optional Opus/48000/2 audio m-line
// (active or port-0 rejected in an Answer) in addition to H.264 video (and
// ordered SCTP data channel in control mode).
func ValidateSessionSDP(s string, control, audio bool) error {
	if !audio {
		if control {
			return ValidateControlSDP(s)
		}
		return ValidateVideoOnlySDP(s)
	}
	var current string
	var videos, audios, apps int
	var h264, opus, sctp bool
	var audioActive bool
	errKind := ErrReadOnly
	if control {
		errKind = ErrNegotiation
	}
	for raw := range strings.SplitSeq(strings.ToLower(s), "\n") {
		l := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(l, "m="):
			f := strings.Fields(l)
			if len(f) != 4 {
				return errKind
			}
			port, err := strconv.ParseUint(f[1], 10, 16)
			if err != nil {
				return errKind
			}
			switch f[0] {
			case "m=video":
				if port == 0 || f[2] != "udp/tls/rtp/savpf" || f[3] != "96" || videos > 0 {
					return errKind
				}
				videos++
				current = "video"
			case "m=audio":
				if f[2] != "udp/tls/rtp/savpf" || f[3] != "111" || audios > 0 {
					return errKind
				}
				audios++
				audioActive = port != 0
				current = "audio"
			case "m=application":
				if !control || port == 0 || f[2] != "udp/dtls/sctp" || f[3] != "webrtc-datachannel" || apps > 0 {
					return errKind
				}
				apps++
				current = "application"
			default:
				return errKind
			}
		case strings.HasPrefix(l, "a=rtpmap:"):
			switch current {
			case "video":
				if h264 || l != "a=rtpmap:96 h264/90000" {
					return errKind
				}
				h264 = true
			case "audio":
				if opus || l != "a=rtpmap:111 opus/48000/2" {
					return errKind
				}
				opus = true
			default:
				return errKind
			}
		case strings.HasPrefix(l, "a=sctp"):
			if !control || current != "application" || sctp {
				return errKind
			}
			port, err := strconv.ParseUint(strings.TrimPrefix(l, "a=sctp-port:"), 10, 16)
			if err != nil || port == 0 {
				return errKind
			}
			sctp = true
		case strings.HasPrefix(l, "a=dc"), strings.HasPrefix(l, "a=unordered"), strings.HasPrefix(l, "a=max-retr"), strings.HasPrefix(l, "a=max-packet"):
			return errKind
		}
	}
	if videos != 1 || !h264 || audios > 1 || (audioActive && !opus) {
		return errKind
	}
	if control && (apps != 1 || !sctp) {
		return ErrNegotiation
	}
	return nil
}

// DCEP carries the label and reliability parameters. Those checks are
// repeated against the actual open channel in the transport adapter.
func ValidateControlSDP(s string) error {
	var section int
	var h264, sctp bool
	for raw := range strings.SplitSeq(strings.ToLower(s), "\n") {
		l := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(l, "m="):
			f := strings.Fields(l)
			if len(f) != 4 {
				return ErrNegotiation
			}
			port, err := strconv.ParseUint(f[1], 10, 16)
			if err != nil || port == 0 {
				return ErrNegotiation
			}
			section++
			switch section {
			case 1:
				if f[0] != "m=video" || f[2] != "udp/tls/rtp/savpf" || f[3] != "96" {
					return ErrNegotiation
				}
			case 2:
				if f[0] != "m=application" || f[2] != "udp/dtls/sctp" || f[3] != "webrtc-datachannel" {
					return ErrNegotiation
				}
			default:
				return ErrNegotiation
			}
		case strings.HasPrefix(l, "a=rtpmap:"):
			if section != 1 || h264 || l != "a=rtpmap:96 h264/90000" {
				return ErrNegotiation
			}
			h264 = true
		case strings.HasPrefix(l, "a=sctp"):
			port, err := strconv.ParseUint(strings.TrimPrefix(l, "a=sctp-port:"), 10, 16)
			if section != 2 || sctp || err != nil || port == 0 {
				return ErrNegotiation
			}
			sctp = true
		case strings.HasPrefix(l, "a=dc"), strings.HasPrefix(l, "a=unordered"), strings.HasPrefix(l, "a=max-retr"), strings.HasPrefix(l, "a=max-packet"):
			return ErrNegotiation
		}
	}
	if !h264 || !sctp {
		return ErrNegotiation
	}
	return nil
}
func ReadOnlyHello() rendezvous.VideoHello {
	return rendezvous.VideoHello{VideoHelloPayload: rendezvous.VideoHelloPayload{Video: true, ReadOnly: true}}
}

func readOnlyReady(r rendezvous.VideoReady) bool {
	return readOnlyReadyFor(ReadOnlyHello(), r)
}

func readOnlyReadyFor(h rendezvous.VideoHello, r rendezvous.VideoReady) bool {
	return (!r.Audio || h.Audio) && !r.Display && !r.Clipboard && !r.ClipboardLazyFiles && !r.FileTransfer &&
		r.ClipboardVersion == 0 && r.FileTransferVersion == 0 && r.ControlMode == "" &&
		!r.MobileForegroundV1 && !r.TextInputV1 && !r.TextTargetV1
}

// ValidateVideoOnlySDP checks the permission boundary independently of
// the Peer adapter's SDP/codec validation. Even rejected extra m-lines
// would advertise capabilities outside this mode.
func ValidateVideoOnlySDP(sdp string) error {
	videos := 0
	for _, line := range strings.Split(strings.ToLower(sdp), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "a=sctp") || strings.HasPrefix(line, "a=dcmap:") {
			return ErrReadOnly
		}
		if !strings.HasPrefix(line, "m=") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 4 || fields[0] != "m=video" {
			return ErrReadOnly
		}
		if port, err := strconv.ParseUint(fields[1], 10, 16); err != nil || port == 0 {
			return ErrReadOnly
		}
		videos++
	}
	if videos != 1 {
		return ErrReadOnly
	}
	return nil
}
