//go:build !windows

package windisplay

type platformBackend struct{}

func (platformBackend) QueryPrimary() (Snapshot, error) { return Snapshot{}, ErrUnsupportedPlatform }
func (platformBackend) FindTarget(TargetIdentity) (Snapshot, error) {
	return Snapshot{}, ErrUnsupportedPlatform
}
func (platformBackend) SetMode(TargetIdentity, Mode) error { return ErrUnsupportedPlatform }
func (platformBackend) SetDPI(TargetIdentity, string, uint32, int32) error {
	return ErrUnsupportedPlatform
}
