package windisplay

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32        = windows.NewLazySystemDLL("user32.dll")
	getSizes      = user32.NewProc("GetDisplayConfigBufferSizes")
	queryConfig   = user32.NewProc("QueryDisplayConfig")
	setConfig     = user32.NewProc("SetDisplayConfig")
	getDeviceInfo = user32.NewProc("DisplayConfigGetDeviceInfo")
	setDeviceInfo = user32.NewProc("DisplayConfigSetDeviceInfo")
	enumSettings  = user32.NewProc("EnumDisplaySettingsExW")
	enumDevices   = user32.NewProc("EnumDisplayDevicesW")
)

// LUID's native alignment is four bytes inside CCD paths.
type luid [2]uint32
type rational struct{ Num, Den uint32 }
type pathSource struct {
	Adapter           luid
	ID, Index, Status uint32
}
type pathTarget struct {
	Adapter                                  luid
	ID, Index, Technology, Rotation, Scaling uint32
	Refresh                                  rational
	Scanline, Available, Status              uint32
}

func (t pathTarget) isAvailable() bool {
	return t.Available != 0 && t.Status&targetForcedAvailabilitySystem == 0
}

type displayPath struct {
	Source pathSource
	Target pathTarget
	Flags  uint32
}
type displayMode struct {
	Kind, ID uint32
	Adapter  luid
	Data     [6]uint64 // DISPLAYCONFIG_MODE_INFO union
}
type sourceMode struct {
	Width, Height, PixelFormat uint32
	X, Y                       int32
}
type deviceHeader struct {
	Type    int32
	Size    uint32
	Adapter luid
	ID      uint32
}
type targetName struct {
	Header                deviceHeader
	Flags, Technology     uint32
	Manufacturer, Product uint16
	Connector             uint32
	Friendly              [64]uint16
	Path                  [128]uint16
}
type sourceName struct {
	Header deviceHeader
	GDI    [32]uint16
}
type devMode struct {
	DeviceName                                    [32]uint16
	SpecVersion, DriverVersion, Size, DriverExtra uint16
	Fields                                        uint32
	X, Y                                          int32
	Orientation, FixedOutput                      uint32
	Color, Duplex, YResolution, TTOption, Collate int16
	FormName                                      [32]uint16
	LogPixels                                     uint16
	BitsPerPel, Width, Height, Flags, Frequency   uint32
	ICMMethod, ICMIntent, MediaType, DitherType   uint32
	Reserved1, Reserved2                          uint32
	PanningWidth, PanningHeight                   uint32
}
type displayDevice struct {
	Size        uint32
	Name        [32]uint16
	Description [128]uint16
	Flags       uint32
	ID, Key     [128]uint16
}
type platformBackend struct{}
type topology struct {
	paths []displayPath
	modes []displayMode
}

const (
	onlyActive   = 2
	enumCurrent  = 0xffffffff
	invalidIndex = 0xffffffff
)

func activeTopology() (topology, error) {
	return queryTopology(onlyActive)
}

func queryTopology(flags uintptr) (topology, error) {
	for range 4 {
		var np, nm uint32
		rc, _, _ := getSizes.Call(flags, uintptr(unsafe.Pointer(&np)), uintptr(unsafe.Pointer(&nm)))
		if rc == uintptr(windows.ERROR_INSUFFICIENT_BUFFER) {
			continue
		}
		if rc != 0 {
			return topology{}, fmt.Errorf("GetDisplayConfigBufferSizes: %w", syscall.Errno(rc))
		}
		if np > 1024 || nm > 4096 {
			return topology{}, errors.New("unexpected active display configuration size")
		}
		paths := make([]displayPath, max(np, 1))
		modes := make([]displayMode, max(nm, 1))
		// QueryDisplayConfig needs nonzero buffer capacities even when
		// GetDisplayConfigBufferSizes reported an empty desktop.
		np, nm = uint32(len(paths)), uint32(len(modes))
		rc, _, _ = queryConfig.Call(flags, uintptr(unsafe.Pointer(&np)), uintptr(unsafe.Pointer(&paths[0])), uintptr(unsafe.Pointer(&nm)), uintptr(unsafe.Pointer(&modes[0])), 0)
		if rc == uintptr(windows.ERROR_INSUFFICIENT_BUFFER) {
			continue
		}
		if rc != 0 {
			return topology{}, fmt.Errorf("QueryDisplayConfig: %w", syscall.Errno(rc))
		}
		if np > uint32(len(paths)) || nm > uint32(len(modes)) {
			return topology{}, errors.New("invalid active display configuration count")
		}
		return topology{paths[:np], modes[:nm]}, nil
	}
	return topology{}, fmt.Errorf("active display topology kept changing: %w", windows.ERROR_INSUFFICIENT_BUFFER)
}

func (t topology) source(p pathSource) *sourceMode {
	if p.Index >= uint32(len(t.modes)) {
		return nil
	}
	m := &t.modes[p.Index]
	if m.Kind != 1 || m.Adapter != p.Adapter || m.ID != p.ID {
		return nil
	}
	return (*sourceMode)(unsafe.Pointer(&m.Data[0]))
}

func pathIdentity(p displayPath) (TargetIdentity, error) {
	var s sourceName
	s.Header = deviceHeader{1, uint32(unsafe.Sizeof(s)), p.Source.Adapter, p.Source.ID}
	rc, _, _ := getDeviceInfo.Call(uintptr(unsafe.Pointer(&s)))
	if rc != 0 {
		return TargetIdentity{}, fmt.Errorf("get CCD source name: %w", syscall.Errno(rc))
	}
	var t targetName
	t.Header = deviceHeader{2, uint32(unsafe.Sizeof(t)), p.Target.Adapter, p.Target.ID}
	rc, _, _ = getDeviceInfo.Call(uintptr(unsafe.Pointer(&t)))
	if rc != 0 {
		return TargetIdentity{}, fmt.Errorf("get CCD target name: %w", syscall.Errno(rc))
	}
	id := TargetIdentity{MonitorDevicePath: windows.UTF16ToString(t.Path[:]), FriendlyName: windows.UTF16ToString(t.Friendly[:]),
		GdiDeviceName: windows.UTF16ToString(s.GDI[:]), TargetID: p.Target.ID}
	if t.Flags&4 != 0 { // edidIdsValid
		id.EDIDManufactureID, id.EDIDProductCodeID = t.Manufacturer, t.Product
	}
	return id, nil
}

func primaryGDI() (string, error) {
	for i := uintptr(0); i < 1024; i++ {
		var d displayDevice
		d.Size = uint32(unsafe.Sizeof(d))
		ok, _, _ := enumDevices.Call(0, i, uintptr(unsafe.Pointer(&d)), 0)
		if ok == 0 {
			break
		}
		const attachedAndPrimary = 0x1 | 0x4
		if d.Flags&attachedAndPrimary == attachedAndPrimary {
			return windows.UTF16ToString(d.Name[:]), nil
		}
	}
	return "", ErrTargetNotFound
}

func matchRank(want *TargetIdentity, got TargetIdentity, primary bool) int {
	if want == nil {
		if primary {
			return 1
		}
		return 0
	}
	if want.MonitorDevicePath != "" && strings.EqualFold(want.MonitorDevicePath, got.MonitorDevicePath) {
		return 3
	}
	if want.EDIDManufactureID != 0 && got.EDIDManufactureID != 0 {
		if want.EDIDManufactureID != got.EDIDManufactureID || want.EDIDProductCodeID != got.EDIDProductCodeID {
			return 0
		}
		if want.TargetID == got.TargetID {
			return 2
		}
	}
	// A reused DISPLAYn cannot override a known conflicting device path.
	if want.MonitorDevicePath != "" && got.MonitorDevicePath != "" {
		return 0
	}
	if primary && want.GdiDeviceName != "" && strings.EqualFold(want.GdiDeviceName, got.GdiDeviceName) {
		return 1
	}
	return 0
}

type monitor struct {
	topology
	index int
	id    TargetIdentity
}

func locate(want *TargetIdentity) (monitor, error) {
	t, err := activeTopology()
	if err != nil {
		return monitor{}, err
	}
	primary, err := primaryGDI()
	if err != nil {
		return monitor{}, err
	}
	var best monitor
	var bestRank int
	var ambiguous bool
	var nameErr error
	for i, p := range t.paths {
		src := t.source(p.Source)
		if p.Flags&1 == 0 || !p.Target.isAvailable() || src == nil {
			continue
		}
		if want == nil && (src.X != 0 || src.Y != 0) {
			continue
		}
		id, err := pathIdentity(p)
		if err != nil {
			nameErr = err
			continue
		}
		path, err := adapterPath(p.Target.Adapter)
		if err != nil {
			nameErr = err
			continue
		}
		if isVirtualTarget(p.Target.Technology, id, path) {
			continue
		}
		rank := matchRank(want, id, src.X == 0 && src.Y == 0 && strings.EqualFold(primary, id.GdiDeviceName))
		if rank > bestRank {
			best, bestRank, ambiguous = monitor{t, i, id}, rank, false
		} else if want != nil && rank != 0 && rank == bestRank {
			ambiguous = true
		}
	}
	if ambiguous {
		return monitor{}, fmt.Errorf("%w: ambiguous monitor identity", ErrTargetNotFound)
	}
	if bestRank == 0 {
		return monitor{}, errors.Join(ErrTargetNotFound, nameErr)
	}
	return best, nil
}

func settings(gdi *uint16, i uint32) (devMode, bool) {
	var d devMode
	d.Size = uint16(unsafe.Sizeof(d))
	ok, _, _ := enumSettings.Call(uintptr(unsafe.Pointer(gdi)), uintptr(i), uintptr(unsafe.Pointer(&d)), 0)
	return d, ok != 0
}

func (mon monitor) current(gdi *uint16) (Mode, devMode, error) {
	d, ok := settings(gdi, enumCurrent)
	if !ok {
		return Mode{}, d, errors.New("EnumDisplaySettingsExW: current mode unavailable")
	}
	p := mon.paths[mon.index]
	src := mon.source(p.Source)
	if d.Width != src.Width || d.Height != src.Height || d.Frequency == 0 {
		return Mode{}, d, errors.New("inconsistent CCD and GDI current mode")
	}
	hz := p.Target.Refresh
	if hz.Num == 0 || hz.Den == 0 {
		if i := p.Target.Index; i < uint32(len(mon.modes)) {
			m := mon.modes[i]
			if m.Kind == 2 && m.Adapter == p.Target.Adapter && m.ID == p.Target.ID {
				// DISPLAYCONFIG_VIDEO_SIGNAL_INFO.vSyncFreq follows pixelRate and hSyncFreq.
				hz = *(*rational)(unsafe.Pointer(&m.Data[2]))
			}
		}
	}
	if hz.Num != 0 && hz.Den != 0 {
		floor := hz.Num / hz.Den
		nearest := (uint64(hz.Num) + uint64(hz.Den)/2) / uint64(hz.Den)
		if d.Frequency != floor && uint64(d.Frequency) != nearest {
			return Mode{}, d, errors.New("inconsistent CCD and GDI refresh rate")
		}
	}
	return Mode{Width: d.Width, Height: d.Height, RefreshHz: d.Frequency, RefreshNum: hz.Num, RefreshDen: hz.Den,
		BitsPerPel: d.BitsPerPel, Rotation: p.Target.Rotation}, d, nil
}

func enumerate(gdi *uint16, d devMode, cur Mode) ([]Mode, []ResolutionOption, error) {
	seen := map[[3]uint32]bool{}
	var modes []Mode
	for i := uint32(0); ; i++ {
		if i == 65536 {
			return nil, nil, errors.New("unexpected GDI mode count")
		}
		v, ok := settings(gdi, i)
		if !ok {
			break
		}
		key := [3]uint32{v.Width, v.Height, v.Frequency}
		if v.BitsPerPel != cur.BitsPerPel || v.Orientation != d.Orientation || v.Width < 640 || v.Height < 480 || v.Frequency == 0 || seen[key] {
			continue
		}
		seen[key] = true
		m := Mode{Width: v.Width, Height: v.Height, RefreshHz: v.Frequency, BitsPerPel: v.BitsPerPel, Rotation: cur.Rotation}
		if sameMode(m, cur) {
			m = cur
		}
		modes = append(modes, m)
	}
	slices.SortFunc(modes, func(a, b Mode) int {
		if c := cmp.Compare(uint64(b.Width)*uint64(b.Height), uint64(a.Width)*uint64(a.Height)); c != 0 {
			return c
		}
		if c := cmp.Compare(b.Width, a.Width); c != 0 {
			return c
		}
		return cmp.Compare(a.RefreshHz, b.RefreshHz)
	})
	var opts []ResolutionOption
	for _, m := range modes {
		if len(opts) == 0 || opts[len(opts)-1].Width != m.Width || opts[len(opts)-1].Height != m.Height {
			opts = append(opts, ResolutionOption{Width: m.Width, Height: m.Height})
		}
		o := &opts[len(opts)-1]
		o.RefreshRatesHz = append(o.RefreshRatesHz, m.RefreshHz)
	}
	return modes, opts, nil
}

func queryMonitor(want *TargetIdentity) (Snapshot, error) {
	mon, err := locate(want)
	if err != nil {
		return Snapshot{}, err
	}
	return mon.snapshot()
}

func (mon monitor) snapshot() (Snapshot, error) {
	gdi, err := windows.UTF16PtrFromString(mon.id.GdiDeviceName)
	if err != nil {
		return Snapshot{}, err
	}
	cur, d, err := mon.current(gdi)
	if err != nil {
		return Snapshot{}, err
	}
	modes, opts, err := enumerate(gdi, d, cur)
	if err != nil {
		return Snapshot{}, err
	}
	p := mon.paths[mon.index]
	src := mon.source(p.Source)
	dpi, sid := queryUserDPI(p.Source)
	return Snapshot{Target: mon.id, CurrentMode: cur, PositionX: src.X, PositionY: src.Y, Scaling: p.Target.Scaling,
		SupportedModes: modes, Resolutions: opts, DPI: dpi, UserSID: sid}, nil
}

func (platformBackend) QueryPrimary() (Snapshot, error)                { return queryMonitor(nil) }
func (platformBackend) FindTarget(id TargetIdentity) (Snapshot, error) { return queryMonitor(&id) }

func poll(timeout time.Duration, read func() error) error {
	deadline := time.Now().Add(timeout)
	for {
		err := read()
		if err == nil || !time.Now().Before(deadline) {
			return err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (mon monitor) configure(mode Mode, submit func(topology, uintptr) error) error {
	p := &mon.paths[mon.index]
	src := mon.source(p.Source)
	if src.Width != mode.Width || src.Height != mode.Height {
		for i, other := range mon.paths {
			if i != mon.index && other.Source.Adapter == p.Source.Adapter && other.Source.ID == p.Source.ID {
				return errors.New("cannot resize a cloned source independently")
			}
		}
	}
	src.Width, src.Height = mode.Width, mode.Height
	p.Target.Index = invalidIndex
	p.Target.Refresh = rational{mode.RefreshHz, 1}
	if mode.RefreshNum != 0 && mode.RefreshDen != 0 {
		p.Target.Refresh = rational{mode.RefreshNum, mode.RefreshDen}
	}
	const supplied = suppliedConfig | allowChanges
	if err := submit(mon.topology, validateConfig|supplied); err != nil {
		return err
	}
	return submit(mon.topology, applyConfig|supplied)
}

func submitConfig(t topology, flags uintptr) error {
	rc, _, _ := setConfig.Call(uintptr(len(t.paths)), uintptr(unsafe.Pointer(&t.paths[0])),
		uintptr(len(t.modes)), uintptr(unsafe.Pointer(&t.modes[0])), flags)
	if rc != 0 {
		return fmt.Errorf("SetDisplayConfig(%#x): %w", flags, syscall.Errno(rc))
	}
	return nil
}

func (platformBackend) SetMode(id TargetIdentity, mode Mode) error {
	mon, err := locate(&id)
	if err != nil {
		return err
	}
	if err := mon.configure(mode, submitConfig); err != nil {
		return err
	}
	return poll(1500*time.Millisecond, func() error {
		fresh, err := locate(&id)
		if err != nil {
			return err
		}
		gdi, err := windows.UTF16PtrFromString(fresh.id.GdiDeviceName)
		if err != nil {
			return err
		}
		got, _, err := fresh.current(gdi)
		if err != nil {
			return err
		}
		if !sameMode(got, mode) {
			return fmt.Errorf("mode readback: wanted %+v, observed %+v", mode, got)
		}
		return nil
	})
}
