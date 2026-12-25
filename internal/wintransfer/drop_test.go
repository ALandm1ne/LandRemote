package wintransfer

import "testing"

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		root string
		view bool
		want string
	}{{"Progman", false, "desktop"}, {"WorkerW", true, "desktop"}, {"WorkerW", false, "downloads"}, {"ExploreWClass", false, "explorer"}, {"CabinetWClass", false, "explorer"}, {"Chrome_WidgetWin_1", true, "downloads"}, {"", false, "downloads"}} {
		if got := classify(tc.root, tc.view); got != tc.want {
			t.Error(tc, got)
		}
	}
}
