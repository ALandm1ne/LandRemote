//go:build !windows

package wintransfer

import "landremote/internal/transfer"

type PinnedDirectory struct{}

func (*PinnedDirectory) checkClaim() error { return ErrUnsupported }

func (*PinnedDirectory) Close() error { return nil }
func (*PinnedDirectory) create(*DiskRouteTicket, transfer.OfferFile) (*transfer.Incoming, error) {
	return nil, ErrUnsupported
}
func (*UserContext) inspectFrame(*frameBinding, dropPoint, bool, bool) (FrameDropTarget, error) {
	return FrameDropTarget{}, ErrUnsupported
}
