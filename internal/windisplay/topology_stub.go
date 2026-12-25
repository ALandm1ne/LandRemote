//go:build !windows

package windisplay

func enumerateRenderGPUs() ([]renderGPU, error) { return nil, ErrUnsupportedPlatform }

func (platformTopologyBackend) QueryActiveTopology() (TopologySnapshot, error) {
	return TopologySnapshot{}, ErrUnsupportedPlatform
}
func (platformTopologyBackend) ApplyVirtualOnly(VirtualTarget, Mode) error {
	return ErrUnsupportedPlatform
}
func (platformTopologyBackend) RestoreTopology(TopologySnapshot) (bool, error) {
	return false, ErrUnsupportedPlatform
}
func (platformTopologyBackend) QueryVirtualTarget(VirtualTarget) (Snapshot, error) {
	return Snapshot{}, ErrUnsupportedPlatform
}
func (platformTopologyBackend) SetVirtualMode(VirtualTarget, Mode) error {
	return ErrUnsupportedPlatform
}
func (platformTopologyBackend) SetVirtualDPI(VirtualTarget, string, uint32, int32) error {
	return ErrUnsupportedPlatform
}
