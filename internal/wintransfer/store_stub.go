//go:build !windows

package wintransfer

import "landremote/internal/transfer"

type UserContext struct{}

func NewUserContext() (*UserContext, error)                        { return nil, ErrUnsupported }
func (*UserContext) Close() error                                  { return nil }
func WithUserImpersonation(*UserContext, func() error) error       { return ErrUnsupported }
func ResolveDropTarget(int32, int32) DropTargetResult              { return DropTargetResult{Err: ErrUnsupported} }
func (*UserContext) ResolveDropTarget(x, y int32) DropTargetResult { return ResolveDropTarget(x, y) }
func CheckNoReparsePointEscape(string) error                       { return ErrUnsupported }

func (*UserContext) resolveDrop(*dropPoint, bool, bool) (ResolvedDropTarget, error) {
	return ResolvedDropTarget{}, ErrUnsupported
}

type Store struct{ User *UserContext }

func (Store) Resolve(transfer.Offer) (string, error) { return "", ErrUnsupported }
func (Store) Create(string, transfer.OfferFile) (*transfer.Incoming, error) {
	return nil, ErrUnsupported
}
