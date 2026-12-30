//go:build !windows

package main

import "github.com/pion/webrtc/v4"

// The non-Windows session has no transfer-v2 ticket/drag adapter. Retain
// legacy mapping when the other end advertises the optional extension.
func bindDropPoint(*dropGeometry, int32, int32) (int32, int32, bool) { return 0, 0, false }
func publishDropRevision(*sharingEpoch, *webrtc.DataChannel, sharingGrant, dropGeometry) bool {
	return false
}
func receiveDropRevision(s *sharingEpoch, m *dropGeometryMessage) bool {
	s.remoteGeometry.Store(&m.dropGeometry)
	return true
}
