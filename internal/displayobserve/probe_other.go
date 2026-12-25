//go:build !windows

package displayobserve

import "errors"

func activePaths() ([]rawPath, error) {
	return nil, errors.New("active display observation requires Windows")
}

func CaptureTopology() (TopologySnapshot, error) {
	_, err := activePaths()
	return TopologySnapshot{}, err
}
