//go:build windows && cgo

package winmedia

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestPickerResultsDoNotInventUserCancellation(t *testing.T) {
	// ERROR_CANCELLED returned by GetResults or by an async error is still an
	// HRESULT, not evidence of an explicit user cancel or a successful null item.
	const cancelledHR int32 = -2147023673 // 0x800704c7
	for _, tc := range []struct {
		state    int
		hr       int32
		selected bool
		want     string
	}{
		{pickPending, 0, false, ""}, {pickSelected, 0, true, ""},
		{pickEmpty, 0, false, "status=Completed, result=null"},
		{pickCanceled, 0, false, "status=Canceled"},
		{pickAsyncError, cancelledHR, false, "status=Error (HRESULT 0x800704c7)"},
		{pickGetResults, cancelledHR, false, "GetResults (HRESULT 0x800704c7)"},
		{pickPending, -2147467259, false, "get_Status (HRESULT 0x80004005)"},
		{99, 0, false, "unexpected"},
	} {
		got, err := pickerResult(tc.state, tc.hr)
		if errors.Is(err, ErrSelectionRequired) != (tc.state == pickEmpty || tc.state == pickCanceled) {
			t.Fatalf("unexpected selection policy for state=%d hr=%08x: %v", tc.state, uint32(tc.hr), err)
		}
		if got != tc.selected || (err == nil) != (tc.want == "") || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("state=%d hr=%08x: selected=%v err=%v", tc.state, uint32(tc.hr), got, err)
		}
	}
}

func TestWaitPickerPumpsAndStopsBeforeSelection(t *testing.T) {
	i := 0
	err := waitPicker(context.Background(), func() bool { i++; return i < 2 }, func() (bool, error) { return false, nil })
	if !errors.Is(err, ErrWindowClosed) || i != 2 {
		t.Fatalf("closed: %d, %v", i, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	err = waitPicker(ctx, func() bool { return true }, func() (bool, error) { calls++; cancel(); return false, nil })
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("canceled: %d, %v", calls, err)
	}
}
