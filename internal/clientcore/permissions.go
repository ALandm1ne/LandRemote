package clientcore

import (
	"errors"
	"strconv"
	"strings"

	"landremote/internal/rendezvous"
)

var ErrReadOnly = errors.New("controller: read-only session")

// ReadOnlyHello is the only production permission request in M1.
func ReadOnlyHello() rendezvous.VideoHello {
	return rendezvous.VideoHello{VideoHelloPayload: rendezvous.VideoHelloPayload{Video: true, ReadOnly: true}}
}

func readOnlyReady(r rendezvous.VideoReady) bool {
	return !r.Audio && !r.Display && !r.Clipboard && !r.ClipboardLazyFiles && !r.FileTransfer &&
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
