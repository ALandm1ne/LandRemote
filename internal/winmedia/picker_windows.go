//go:build windows && cgo

package winmedia

import (
	"context"
	"fmt"
	"time"
)

// PickSingleItemAsync can complete successfully without returning an item.
// Neither that nor AsyncStatus.Canceled proves a human saw/dismissed its UI.
func pickerResult(state int, hr int32) (bool, error) {
	if hr < 0 {
		stage := "get_Status"
		switch state {
		case pickAsyncError:
			stage = "status=Error"
		case pickGetResults:
			stage = "status=Completed, GetResults"
		}
		return false, fmt.Errorf("Windows picker %s (HRESULT 0x%08x)", stage, uint32(hr))
	}
	switch state {
	case pickPending:
		return false, nil
	case pickSelected:
		return true, nil
	case pickEmpty:
		return false, fmt.Errorf("%w: Windows picker status=Completed, result=null: no target returned (picker visibility is unknown)", ErrSelectionRequired)
	case pickCanceled:
		return false, fmt.Errorf("%w: Windows picker status=Canceled: no target selected", ErrSelectionRequired)
	default:
		return false, fmt.Errorf("unexpected Windows picker result %d", state)
	}
}

// Both waits run on the same locked STA that owns the HWND and picker. Keep
// dispatching window messages even while the WinRT selection is outstanding.
func waitPicker(ctx context.Context, pump func() bool, ready func() (bool, error)) error {
	tick := time.NewTicker(12 * time.Millisecond)
	defer tick.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !pump() {
			return ErrWindowClosed
		}
		if done, err := ready(); err != nil || done {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func chooseTarget(ctx context.Context, w *window, log LogFunc) (*capture, error) {
	log("On the HOST desktop, bring the LandRemote window forward and click 'Choose display...'. No screen is being shared yet.")
	if err := waitPicker(ctx, w.alive, func() (bool, error) {
		click := w.takeChooseClick()
		if click < 0 {
			log("Host window lost focus before the request; bring it forward and click again.")
		}
		return click > 0, nil
	}); err != nil {
		return nil, err
	}
	requested := time.Now()
	c, err := pick(w)
	if err != nil {
		return nil, err
	}
	log("Windows picker requested from the host window; waiting for a target.")
	if err = waitPicker(ctx, w.alive, c.selected); err != nil {
		c.close()
		return nil, fmt.Errorf("picker request ended after %s: %w", time.Since(requested).Round(time.Millisecond), err)
	}
	return c, nil
}

// CheckPicker stops at a non-null item. Never start a capture session, read a
// frame, open an encoder or send anything to another machine in this command.
func CheckPicker(ctx context.Context, log LogFunc) error {
	if err := start(); err != nil {
		return err
	}
	defer stop()
	w, err := openWindow(pickerCheckWindow)
	if err != nil {
		return err
	}
	defer w.close()
	c, err := chooseTarget(ctx, w, log)
	if err != nil {
		return err
	}
	c.close()
	log("PICKER OK: Windows returned a target; released without capturing or transmitting any frames.")
	return nil
}
