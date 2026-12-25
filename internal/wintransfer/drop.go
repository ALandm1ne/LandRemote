// Package wintransfer implements file delivery in the interactive user's context.
package wintransfer

import (
	"errors"
	"strings"
)

var (
	ErrUnsupported         = errors.New("Windows file adapter unavailable")
	ErrDropSessionMismatch = errors.New("cannot verify the interactive drop session")
	ErrNoDropRoute         = errors.New("no permitted file drop route")
)

type DropTargetResult struct {
	Kind, Dir string
	Err       error
}

type DropTargetClassification string

const (
	DropTargetDirectory         DropTargetClassification = "directory"
	DropTargetOLEWindow         DropTargetClassification = "ole-window"
	DropTargetFallbackDownloads DropTargetClassification = "downloads"
)

type DropRoutingPlan struct {
	Route DropTargetClassification
	// Empty means rejection must be reported to the sender.
	OnOLEReject DropTargetClassification
}

// PlanDropRouting accepts a successful local inspection only. A verified
// filesystem view always wins. An OLE registration cannot promise that the
// application will accept the offered formats.
func PlanDropRouting(target DropTargetClassification, oleAgentReady, allowFallbackDownloads bool) (DropRoutingPlan, error) {
	switch target {
	case DropTargetDirectory:
		return DropRoutingPlan{Route: target}, nil
	case DropTargetOLEWindow:
		if oleAgentReady {
			p := DropRoutingPlan{Route: target}
			if allowFallbackDownloads {
				p.OnOLEReject = DropTargetFallbackDownloads
			}
			return p, nil
		}
	case DropTargetFallbackDownloads:
	default:
		return DropRoutingPlan{}, ErrNoDropRoute
	}
	if !allowFallbackDownloads {
		return DropRoutingPlan{}, ErrNoDropRoute
	}
	return DropRoutingPlan{Route: DropTargetFallbackDownloads}, nil
}

// ResolvedDropTarget contains local information only. Dir is the checked
// destination for a file route. A proxy must recheck the window owner and
// current geometry before delivery. Use ResolveOLEFallback after rejection.
type ResolvedDropTarget struct {
	DropRoutingPlan
	Kind      string // legacy directory kind: desktop, explorer or downloads
	Dir       string
	Window    uintptr
	ProcessID uint32

	fallback *oleFallback
}

type oleFallback struct {
	dir      string
	revision uint64
	recheck  func() (ResolvedDropTarget, error)
}

type dropPoint struct{ x, y int32 }

// Only successful, same-user inspection can supply a candidate. Its zero
// value means there was no usable view at the point.
type dropCandidate struct {
	kind, dir string
	window    uintptr
	pid       uint32
}

func (c dropCandidate) route(ready, fallback bool, downloads func() (string, error)) (ResolvedDropTarget, error) {
	class := DropTargetFallbackDownloads
	switch {
	case (c.kind == "desktop" || c.kind == "explorer") && c.dir != "":
		class = DropTargetDirectory
	case c.window != 0 && c.pid != 0:
		class = DropTargetOLEWindow
	}
	plan, err := PlanDropRouting(class, ready, fallback)
	if err != nil {
		return ResolvedDropTarget{}, err
	}
	result := ResolvedDropTarget{DropRoutingPlan: plan}
	switch plan.Route {
	case DropTargetDirectory:
		result.Kind, result.Dir = c.kind, c.dir
	case DropTargetOLEWindow:
		result.Window, result.ProcessID = c.window, c.pid
	case DropTargetFallbackDownloads:
		result.Kind = "downloads"
	}
	if plan.Route == DropTargetFallbackDownloads || plan.OnOLEReject == DropTargetFallbackDownloads {
		dir, err := downloads()
		if err != nil {
			return ResolvedDropTarget{}, err
		}
		if dir == "" {
			return ResolvedDropTarget{}, ErrNoDropRoute
		}
		if plan.Route == DropTargetOLEWindow {
			result.fallback = &oleFallback{dir: dir}
		} else {
			result.Dir = dir
		}
	}
	return result, nil
}

// ResolveDropRequest inspects the window under an encoded point without
// transferring data, changing focus or issuing drag/drop messages.
func (u *UserContext) ResolveDropRequest(active DropGeometryState, incoming DropCoordinateRequest, oleAgentReady, allowFallbackDownloads bool) (ResolvedDropTarget, error) {
	x, y, err := active.MapPoint(incoming)
	if err != nil {
		return ResolvedDropTarget{}, err
	}
	result, err := u.resolveAsUser(&dropPoint{x, y}, oleAgentReady, allowFallbackDownloads)
	if result.fallback != nil {
		result.fallback.revision = active.GeometryRevision
		result.fallback.recheck = func() (ResolvedDropTarget, error) {
			return u.resolveAsUser(nil, false, true)
		}
	}
	return result, err
}

func (u *UserContext) resolveAsUser(point *dropPoint, ready, fallback bool) (ResolvedDropTarget, error) {
	var result ResolvedDropTarget
	err := WithUserImpersonation(u, func() error {
		var e error
		result, e = u.resolveDrop(point, ready, fallback)
		return e
	})
	if err != nil {
		return ResolvedDropTarget{}, err
	}
	return result, nil
}

// ResolveOLEFallback is for explicit rejection or an unavailable proxy before
// delivery. Keep the source until delivery is confirmed. An ambiguous OLE
// outcome must not cause a second copy. Never hit-test a new window here.
func (t ResolvedDropTarget) ResolveOLEFallback(active DropGeometryState) DropTargetResult {
	f := t.fallback
	if t.Route != DropTargetOLEWindow || t.OnOLEReject != DropTargetFallbackDownloads || f == nil || f.recheck == nil {
		return DropTargetResult{Err: ErrNoDropRoute}
	}
	if err := ValidateDropRevision(active.GeometryRevision, f.revision); err != nil {
		return DropTargetResult{Err: err}
	}
	current, err := f.recheck()
	if err != nil {
		return DropTargetResult{Err: err}
	}
	if current.Route != DropTargetFallbackDownloads || !strings.EqualFold(current.Dir, f.dir) {
		return DropTargetResult{Err: ErrNoDropRoute}
	}
	return DropTargetResult{Kind: current.Kind, Dir: current.Dir}
}

func classify(root string, desktopView bool) string {
	switch root {
	case "Progman", "SHELLDLL_DefView":
		return "desktop"
	case "WorkerW":
		if desktopView {
			return "desktop"
		}
	case "CabinetWClass", "ExploreWClass":
		return "explorer"
	}
	return "downloads"
}
