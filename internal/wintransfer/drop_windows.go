//go:build windows

package wintransfer

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var user32 = windows.NewLazySystemDLL("user32.dll")
var fromPoint = user32.NewProc("WindowFromPhysicalPoint")
var ancestor = user32.NewProc("GetAncestor")
var className = user32.NewProc("GetClassNameW")
var findWindow = user32.NewProc("FindWindowExW")

func (u *UserContext) ResolveDropTarget(x, y int32) DropTargetResult {
	t, err := u.resolveAsUser(&dropPoint{x, y}, false, true)
	return DropTargetResult{Kind: t.Kind, Dir: t.Dir, Err: err}
}

func ResolveDropTarget(x, y int32) DropTargetResult {
	u, e := NewUserContext()
	if e != nil {
		return DropTargetResult{Kind: "downloads", Err: e}
	}
	defer u.Close()
	return u.ResolveDropTarget(x, y)
}

func (p dropPoint) window() uintptr {
	if unsafe.Sizeof(uintptr(0)) == 8 {
		h, _, _ := fromPoint.Call(uintptr(uint64(uint32(p.x)) | uint64(uint32(p.y))<<32))
		return h
	}
	h, _, _ := fromPoint.Call(uintptr(p.x), uintptr(p.y))
	return h
}

func windowKind(root uintptr) string {
	var name [256]uint16
	n, _, _ := className.Call(root, uintptr(unsafe.Pointer(&name[0])), uintptr(len(name)))
	if n == 0 {
		return ""
	}
	view, _ := windows.UTF16PtrFromString("SHELLDLL_DefView")
	child, _, _ := findWindow.Call(root, 0, uintptr(unsafe.Pointer(view)), 0)
	return classify(windows.UTF16ToString(name[:]), child != 0)
}

func (u *UserContext) inspectDrop(s dropSession, hit uintptr, inspectOLE bool) (dropCandidate, error) {
	if hit == 0 {
		return dropCandidate{}, nil
	}
	root, _, _ := ancestor.Call(hit, 2) // GA_ROOT
	rootPID, err := s.windowOwner(root)
	if err != nil {
		return dropCandidate{}, err
	}
	if hit != root {
		if _, err := s.windowOwner(hit); err != nil {
			return dropCandidate{}, err
		}
	}
	kind := windowKind(root)
	var dir string
	switch kind {
	case "desktop":
		if rootPID == s.shellPID {
			dir, _ = u.token.KnownFolderPath(windows.FOLDERID_Desktop, 0)
		}
	case "explorer":
		dir = explorerFolder(root, hit)
	default:
		if inspectOLE {
			return s.inspectOLEWindow(hit, root)
		}
	}
	// Never turn ambiguous Explorer tabs or an unsafe directory into an
	// application drop. Only a checked path may win over Downloads.
	if dir != "" && CheckNoReparsePointEscape(dir) == nil {
		return dropCandidate{kind: kind, dir: dir}, nil
	}
	return dropCandidate{}, nil
}

func (s dropSession) inspectOLEWindow(hit, root uintptr) (dropCandidate, error) {
	return findOLEWindow(hit, root, s.windowOwner, oleDropHint, func(h uintptr) uintptr {
		parent, _, _ := ancestor.Call(h, 1) // GA_PARENT
		return parent
	})
}

// OLE registration often lives on a child view. Stop at the root, never
// follow owners into another top-level window, and bound a changing hierarchy.
func findOLEWindow(hit, root uintptr, owner func(uintptr) (uint32, error), hint func(uintptr) bool, parent func(uintptr) uintptr) (dropCandidate, error) {
	h := hit
	for depth := 0; h != 0 && depth < 64; depth++ {
		pid, err := owner(h)
		if err != nil {
			return dropCandidate{}, err
		}
		if hint(h) {
			return dropCandidate{window: h, pid: pid}, nil
		}
		if h == root {
			return dropCandidate{}, nil
		}
		h = parent(h)
	}
	return dropCandidate{}, ErrNoDropRoute
}

func (u *UserContext) downloads() (string, error) {
	dir, err := u.token.KnownFolderPath(windows.FOLDERID_Downloads, 0)
	if err != nil {
		return "", err
	}
	if err := CheckNoReparsePointEscape(dir); err != nil {
		return "", err
	}
	return dir, nil
}

func (u *UserContext) resolveDrop(point *dropPoint, oleAgentReady, allowFallbackDownloads bool) (ResolvedDropTarget, error) {
	return inDropSession(u.dropSession, func(s dropSession) (ResolvedDropTarget, error) {
		var hit uintptr
		if point != nil {
			hit = point.window()
		}
		candidate, err := u.inspectDrop(s, hit, oleAgentReady)
		if err != nil {
			return ResolvedDropTarget{}, err
		}
		result, err := candidate.route(oleAgentReady, allowFallbackDownloads, u.downloads)
		if err != nil {
			return ResolvedDropTarget{}, err
		}
		if result.Route != DropTargetFallbackDownloads && point.window() != hit {
			return ResolvedDropTarget{}, ErrNoDropRoute
		}
		if result.Route == DropTargetOLEWindow && windowPID(result.Window) != result.ProcessID {
			return ResolvedDropTarget{}, ErrDropSessionMismatch
		}
		return result, nil
	})
}

func inDropSession(current func() (dropSession, error), inspect func(dropSession) (ResolvedDropTarget, error)) (ResolvedDropTarget, error) {
	s, err := current()
	if err != nil {
		return ResolvedDropTarget{}, err
	}
	result, err := inspect(s)
	if err != nil {
		return ResolvedDropTarget{}, err
	}
	// COM and known-folder lookups can block across a desktop/user switch.
	if now, err := current(); err != nil || now != s {
		return ResolvedDropTarget{}, ErrDropSessionMismatch
	}
	return result, nil
}
