//go:build !windows

package winupdate

import "context"

// BeginTransaction is available only on Windows.
func BeginTransaction(context.Context, TransactionRequest) (*TransactionHandle, error) {
	return nil, ErrUnsupported
}

func BeginServiceWatch(context.Context, TransactionRequest) (*ServiceWatch, error) {
	return nil, ErrUnsupported
}

// RunHelper is available only on Windows.
func RunHelper([]string) error { return ErrUnsupported }

// No cross-process update lock is available on this platform.
func LockMaintenanceRecovery(string) (func(), error) { return nil, ErrUnsupported }
