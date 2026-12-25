//go:build !windows || !cgo

package winmedia

func ProbeHardwareCapabilities() (HardwareCapabilities, error) {
	return HardwareCapabilities{}, errNoMedia
}
