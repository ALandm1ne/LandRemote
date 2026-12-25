package wintransfer

import (
	"errors"
	"testing"
)

func TestPlanDropRouting(t *testing.T) {
	const (
		dir = DropTargetDirectory
		app = DropTargetOLEWindow
		dl  = DropTargetFallbackDownloads
	)
	for _, tc := range []struct {
		target          DropTargetClassification
		ready, fallback bool
		want, reject    DropTargetClassification
	}{
		{dir, false, false, dir, ""}, {dir, false, true, dir, ""},
		{dir, true, false, dir, ""}, {dir, true, true, dir, ""},
		{app, false, false, "", ""}, {app, false, true, dl, ""},
		{app, true, false, app, ""}, {app, true, true, app, dl},
		{dl, false, false, "", ""}, {dl, false, true, dl, ""},
		{dl, true, false, "", ""}, {dl, true, true, dl, ""},
		{"", false, true, "", ""}, {"unknown", true, true, "", ""},
	} {
		got, err := PlanDropRouting(tc.target, tc.ready, tc.fallback)
		var wantErr error
		if tc.want == "" {
			wantErr = ErrNoDropRoute
		}
		if !errors.Is(err, wantErr) || got != (DropRoutingPlan{tc.want, tc.reject}) {
			t.Errorf("%+v: %+v, %v", tc, got, err)
		}
	}
}

func TestResolveInspectedDrop(t *testing.T) {
	for _, root := range []string{"Progman", "SHELLDLL_DefView", "WorkerW", "CabinetWClass", "ExploreWClass"} {
		kind := classify(root, true)
		dir := t.TempDir()
		c := dropCandidate{kind: kind, dir: dir, window: 42, pid: 8}
		for _, ready := range []bool{true, false} {
			// A usable view must never consult Downloads, even when also
			// advertising an OLE registration.
			got, err := c.route(ready, true, nil)
			if err != nil || got.Route != DropTargetDirectory || got.Dir != dir ||
				got.Kind != kind || got.Window != 0 || got.OnOLEReject != "" {
				t.Errorf("%s: %+v, %v", root, got, err)
			}
		}
	}
	dl := t.TempDir()
	downloads := func() (string, error) { return dl, nil }
	app := dropCandidate{window: 42, pid: 8}
	got, err := app.route(true, true, downloads)
	if err != nil || got.Route != DropTargetOLEWindow || got.Window != 42 || got.ProcessID != 8 ||
		got.OnOLEReject != DropTargetFallbackDownloads || got.Dir != "" || got.fallback == nil || got.fallback.dir != dl {
		t.Fatal("OLE with prechecked fallback", got, err)
	}
	got, err = app.route(true, false, nil)
	if err != nil || got.Route != DropTargetOLEWindow || got.OnOLEReject != "" || got.Dir != "" {
		t.Fatal("OLE without fallback", got, err)
	}
	if rejected := got.ResolveOLEFallback(DropGeometryState{GeometryRevision: 9}); !errors.Is(rejected.Err, ErrNoDropRoute) || rejected.Dir != "" {
		t.Fatal("OLE rejection bypassed disabled fallback", rejected)
	}
	for _, c := range []dropCandidate{
		{}, {kind: "explorer"}, {kind: "desktop"}, {kind: "app", dir: "untrusted"},
		{window: 42}, {pid: 8}, app,
	} {
		ready := c != app
		got, err := c.route(ready, true, downloads)
		if err != nil || got.Route != DropTargetFallbackDownloads || got.Kind != "downloads" ||
			got.Window != 0 || got.ProcessID != 0 || got.Dir != dl {
			t.Errorf("unsafe or unavailable target %+v: %+v, %v", c, got, err)
		}
		got, err = c.route(ready, false, nil)
		if !errors.Is(err, ErrNoDropRoute) || got != (ResolvedDropTarget{}) {
			t.Errorf("disabled fallback %+v: %+v, %v", c, got, err)
		}
	}
}

func TestDropFallbackFailureIsExplicit(t *testing.T) {
	for _, c := range []dropCandidate{{}, {window: 42, pid: 8}} {
		for _, failure := range []error{nil, ErrDropSessionMismatch, errors.New("unsafe downloads directory")} {
			got, err := c.route(true, true, func() (string, error) {
				if failure == nil {
					return "", nil
				}
				return "unchecked", failure
			})
			if failure == nil {
				failure = ErrNoDropRoute
			}
			if !errors.Is(err, failure) || got != (ResolvedDropTarget{}) {
				t.Errorf("returned unusable target %+v: %+v, %v", c, got, err)
			}
		}
	}
}

func TestOLERejectionRevalidatesFallback(t *testing.T) {
	dir := t.TempDir()
	app := dropCandidate{window: 9, pid: 12}
	target, err := app.route(true, true, func() (string, error) { return dir, nil })
	if err != nil || target.fallback == nil {
		t.Fatal(target, err)
	}
	target.fallback.revision = 28
	for _, tc := range []struct {
		revision          uint64
		current           string
		checkErr, wantErr error
	}{
		{28, dir, nil, nil},
		{28, t.TempDir(), nil, ErrNoDropRoute},
		{28, dir, ErrDropSessionMismatch, ErrDropSessionMismatch},
		{29, dir, nil, ErrStaleDropGeometry},
		{0, dir, nil, ErrStaleDropGeometry},
	} {
		calls := 0
		target.fallback.recheck = func() (ResolvedDropTarget, error) {
			calls++
			return (dropCandidate{}).route(false, true, func() (string, error) {
				return tc.current, tc.checkErr
			})
		}
		got := target.ResolveOLEFallback(DropGeometryState{GeometryRevision: tc.revision})
		if !errors.Is(got.Err, tc.wantErr) || (tc.revision == 28) != (calls == 1) {
			t.Errorf("%+v: %+v, rechecks %d", tc, got, calls)
		}
		if tc.wantErr == nil && (got.Dir != dir || got.Kind != "downloads") ||
			tc.wantErr != nil && (got.Dir != "" || got.Kind != "") {
			t.Errorf("unexpected rejection destination %+v: %+v", tc, got)
		}
	}
}
