//go:build windows

package displayobserve

import (
	"errors"
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Pointer-free winuser/wingdi CCD ABI. Keep LUID as two DWORDs: forcing its
// alignment to 8 would shift the target inside DISPLAYCONFIG_PATH_INFO.
// All size/offset assumptions, including the tagged mode union, are tested.
type ccdSource struct {
	Adapter           [2]uint32
	ID, Index, Status uint32
}

type ccdTarget struct {
	Adapter                                  [2]uint32
	ID, Index, Technology, Rotation, Scaling uint32
	Refresh                                  rate
	Scanline, Available, Status              uint32
}

type ccdPath struct {
	Source ccdSource
	Target ccdTarget
	Flags  uint32
}

type ccdMode struct {
	Kind, ID uint32
	Adapter  [2]uint32
	Data     [6]uint64
}

type ccdSourceMode struct {
	Size        size
	PixelFormat uint32
	Left, Top   int32
}

type ccdSignal struct {
	PixelRate          uint64
	HSync, VSync       rate
	Active, Total      size
	Standard, Scanline uint32
}

const (
	onlyActive       = 0x2 // QDC_ONLY_ACTIVE_PATHS (not the persistence database)
	virtualAware     = 0x10
	refreshAware     = 0x40
	pathActive       = 0x1
	pathVirtualMode  = 0x8
	pathBoostRefresh = 0x10
	modeSource       = 1
	modeTarget       = 2
)

var (
	user32      = windows.NewLazySystemDLL("user32.dll")
	getSizes    = user32.NewProc("GetDisplayConfigBufferSizes")
	queryConfig = user32.NewProc("QueryDisplayConfig")
)

func activePaths() ([]rawPath, error) {
	// The virtual-refresh-aware query was added in Windows 11. Windows 10
	// still has virtual modes. Do not fall back to cached/persisted topology.
	rows, err := queryActive(onlyActive | virtualAware | refreshAware)
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return queryActive(onlyActive | virtualAware)
	}
	return rows, err
}

func queryActive(flags uint32) ([]rawPath, error) {
	for attempt := 0; attempt < 4; attempt++ {
		var np, nm uint32
		rc, _, _ := getSizes.Call(uintptr(flags), uintptr(unsafe.Pointer(&np)), uintptr(unsafe.Pointer(&nm)))
		if rc != 0 {
			return nil, fmt.Errorf("GetDisplayConfigBufferSizes: %w", syscall.Errno(rc))
		}
		// The API gives upper bounds; do not allocate unbounded driver sizes.
		if np > 1024 || nm > 4096 {
			return nil, errors.New("unexpected active display configuration size")
		}
		paths := make([]ccdPath, max(np, 1))
		modes := make([]ccdMode, max(nm, 1))
		rc, _, _ = queryConfig.Call(uintptr(flags), uintptr(unsafe.Pointer(&np)), uintptr(unsafe.Pointer(&paths[0])), uintptr(unsafe.Pointer(&nm)), uintptr(unsafe.Pointer(&modes[0])), 0)
		if rc == uintptr(windows.ERROR_INSUFFICIENT_BUFFER) {
			continue
		}
		if rc != 0 {
			return nil, fmt.Errorf("QueryDisplayConfig: %w", syscall.Errno(rc))
		}
		if np > uint32(len(paths)) || nm > uint32(len(modes)) {
			return nil, errors.New("invalid active display configuration count")
		}
		out := make([]rawPath, 0, np)
		for _, p := range paths[:np] {
			if p.Flags&pathActive == 0 {
				return nil, errors.New("inactive path in active display query")
			}
			out = append(out, rawPath{
				source: endpoint{p.Source.Adapter, p.Source.ID}, target: endpoint{p.Target.Adapter, p.Target.ID},
				technology: p.Target.Technology, mode: readMode(p, modes[:nm], flags),
			})
		}
		return out, nil
	}
	return nil, errors.New("display paths kept changing during query")
}

func lookup(modes []ccdMode, index, kind, id uint32, adapter [2]uint32) *ccdMode {
	if uint64(index) >= uint64(len(modes)) {
		return nil
	}
	m := &modes[index]
	if m.Kind != kind || m.ID != id || m.Adapter != adapter {
		return nil
	}
	return m
}

func readMode(p ccdPath, modes []ccdMode, flags uint32) *mode {
	si, ti := p.Source.Index, p.Target.Index
	// For virtual-mode paths the actual mode index is the HIGH word. The low
	// word is a clone group or desktop image index, not the requested mode.
	if p.Flags&pathVirtualMode != 0 {
		si >>= 16
		ti >>= 16
	}
	s := lookup(modes, si, modeSource, p.Source.ID, p.Source.Adapter)
	t := lookup(modes, ti, modeTarget, p.Target.ID, p.Target.Adapter)
	if s == nil || t == nil || p.Target.Available == 0 {
		return nil
	}
	src := (*ccdSourceMode)(unsafe.Pointer(&s.Data[0]))
	sig := (*ccdSignal)(unsafe.Pointer(&t.Data[0]))
	if src.Size.Width == 0 || src.Size.Height == 0 || sig.Active.Width == 0 || sig.Active.Height == 0 || sig.VSync.Num == 0 || sig.VSync.Den == 0 {
		return nil
	}
	hz := p.Target.Refresh // zero/zero means unspecified; signalHz comes from the reported target mode
	if (hz.Num == 0) != (hz.Den == 0) {
		return nil
	}
	return &mode{
		Desktop: src.Size, Left: src.Left, Top: src.Top, PixelFormat: src.PixelFormat,
		Target: sig.Active, Total: sig.Total, PixelClock: sig.PixelRate,
		SignalHz: reduced(sig.VSync), PathHz: reduced(hz), Scanline: sig.Scanline,
		Rotation: p.Target.Rotation, Scaling: p.Target.Scaling,
		RefreshAware: flags&refreshAware != 0, Boost: p.Flags&pathBoostRefresh != 0,
	}
}
