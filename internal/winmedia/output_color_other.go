//go:build !windows || !cgo

package winmedia

func QueryOutputColor(monitor uintptr) (OutputColorInfo, error) {
	return OutputColorInfo{}, errNoMedia
}
