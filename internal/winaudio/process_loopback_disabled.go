//go:build !windows || !cgo || landremote_no_process_loopback

package winaudio

const processLoopbackAvailable = false

func openProcessLoopback(func() error) (captureSource, error) {
	return nil, ErrProcessLoopbackUnavailable
}
