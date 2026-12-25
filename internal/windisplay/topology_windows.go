package windisplay

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	allPaths                  = 1
	outputTechIndirectVirtual = 17
	databaseCurrent           = 0xf
	topologyTimeout           = 2500 * time.Millisecond
	restoreTopologyTimeout    = 6 * time.Second
	replayApplyTimeout        = 4 * time.Second
)

type adapterName struct {
	Header deviceHeader
	Path   [128]uint16
}

func adapterPath(adapter luid) (string, error) {
	var a adapterName
	a.Header = deviceHeader{4, uint32(unsafe.Sizeof(a)), adapter, 0} // DISPLAYCONFIG_DEVICE_INFO_GET_ADAPTER_NAME
	rc, _, _ := getDeviceInfo.Call(uintptr(unsafe.Pointer(&a)))
	if rc != 0 {
		return "", fmt.Errorf("get CCD adapter name: %w", syscall.Errno(rc))
	}
	path := windows.UTF16ToString(a.Path[:])
	if path == "" {
		return "", errors.New("empty CCD adapter name")
	}
	return path, nil
}

func isSudoVDA(id TargetIdentity) bool {
	// CCD can retain the EDID after the monitor device path disappears.
	return strings.Contains(strings.ToUpper(id.MonitorDevicePath), "DISPLAY#SMKD1CE#") ||
		(id.EDIDManufactureID == 0xAB4D && id.EDIDProductCodeID == 0xD1CE)
}

func isVirtualTarget(tech uint32, id TargetIdentity, path string) bool {
	return tech == outputTechIndirectVirtual || isSudoVDA(id) || virtualAdapter(path)
}

func adapterID(l luid) AdapterLUID { return AdapterLUID{l[0], int32(l[1])} }

type endpoint struct {
	adapter luid
	id      uint32
}

func sourceKey(p displayPath) endpoint { return endpoint{p.Source.Adapter, p.Source.ID} }
func targetKey(p displayPath) endpoint { return endpoint{p.Target.Adapter, p.Target.ID} }

func (platformTopologyBackend) QueryActiveTopology() (TopologySnapshot, error) {
	t, err := activeTopology()
	if err != nil {
		return TopologySnapshot{}, err
	}
	var s TopologySnapshot
	groups := map[endpoint]uint32{}
	for _, p := range t.paths {
		id, err := pathIdentity(p)
		if err != nil {
			return TopologySnapshot{}, err
		}
		src := t.source(p.Source)
		if src == nil {
			return TopologySnapshot{}, errors.New("active CCD source has no mode")
		}
		refresh := p.Target.Refresh
		if (refresh.Num == 0 || refresh.Den == 0) && p.Target.Index < uint32(len(t.modes)) {
			m := t.modes[p.Target.Index]
			if m.Kind == 2 && m.Adapter == p.Target.Adapter && m.ID == p.Target.ID {
				refresh = *(*rational)(unsafe.Pointer(&m.Data[2]))
			}
		}
		mode := Mode{Width: src.Width, Height: src.Height, RefreshNum: refresh.Num, RefreshDen: refresh.Den, Rotation: p.Target.Rotation}
		if refresh.Den != 0 {
			mode.RefreshHz = uint32((uint64(refresh.Num) + uint64(refresh.Den)/2) / uint64(refresh.Den))
		}
		switch src.PixelFormat {
		case 1:
			mode.BitsPerPel = 8
		case 2:
			mode.BitsPerPel = 16
		case 3:
			mode.BitsPerPel = 24
		case 4:
			mode.BitsPerPel = 32
		}
		key := sourceKey(p)
		if groups[key] == 0 {
			groups[key] = uint32(len(groups) + 1)
		}
		path, err := adapterPath(p.Target.Adapter)
		if err != nil {
			return TopologySnapshot{}, err
		}
		s.Paths = append(s.Paths, TopologyPath{
			TargetIdentity: id, AdapterLUID: adapterID(p.Target.Adapter), SourceID: p.Source.ID, TargetID: p.Target.ID,
			OutputTechnology: p.Target.Technology, TargetStatus: p.Target.Status,
			IsVirtual: isVirtualTarget(p.Target.Technology, id, path),
			IsSudoVDA: isSudoVDA(id), IsPrimary: src.X == 0 && src.Y == 0, Mode: mode,
			PositionX: src.X, PositionY: src.Y, Rotation: p.Target.Rotation, Scaling: p.Target.Scaling,
			Scanline: p.Target.Scanline, PixelFormat: src.PixelFormat, CloneGroup: groups[key],
		})
	}
	return s, nil
}

func locateVirtual(flags uintptr, v VirtualTarget) (monitor, error) {
	t, err := queryTopology(flags)
	if err != nil {
		return monitor{}, err
	}
	var best monitor
	found := false
	for i, p := range t.paths {
		if !p.Target.isAvailable() {
			continue
		}
		if v.MonitorDevicePath == "" && (adapterID(p.Target.Adapter) != v.AdapterLUID || p.Target.ID != v.TargetID) {
			continue
		}
		id, err := pathIdentity(p)
		if err != nil || !virtualMatch(v, adapterID(p.Target.Adapter), p.Target.ID, id.MonitorDevicePath) {
			continue
		}
		if !found || p.Flags&1 != 0 {
			best = monitor{t, i, id}
			found = true
		}
		if p.Flags&1 != 0 {
			break
		}
	}
	if !found {
		return monitor{}, ErrTargetNotFound
	}
	return best, nil
}
func (platformTopologyBackend) QueryVirtualTarget(v VirtualTarget) (Snapshot, error) {
	m, err := locateVirtual(onlyActive, v)
	if err != nil {
		return Snapshot{}, err
	}
	return m.snapshot()
}
func (platformTopologyBackend) SetVirtualDPI(v VirtualTarget, sid string, percent uint32, rel int32) error {
	m, err := locateVirtual(onlyActive, v)
	if err != nil {
		return err
	}
	return setSourceDPI(m.paths[m.index].Source, sid, percent, rel)
}

func validateApply(t topology) error {
	if len(t.paths) == 0 || len(t.modes) == 0 {
		return ErrTopologyValidationFailed
	}
	if err := submitConfig(t, superScreenValidateFlags); err != nil {
		return errors.Join(ErrTopologyValidationFailed, err)
	}
	return submitConfig(t, superScreenApplyFlags)
}
func appendActive(t *topology, p displayPath, saved TopologyPath) {
	p.Flags = 1
	p.Source.Index = uint32(len(t.modes))
	for i, m := range t.modes {
		if m.Kind == 1 && m.Adapter == p.Source.Adapter && m.ID == p.Source.ID {
			p.Source.Index = uint32(i)
			break
		}
	}
	if p.Source.Index == uint32(len(t.modes)) {
		m := displayMode{Kind: 1, ID: p.Source.ID, Adapter: p.Source.Adapter}
		*(*sourceMode)(unsafe.Pointer(&m.Data[0])) = sourceMode{saved.Mode.Width, saved.Mode.Height, saved.PixelFormat, saved.PositionX, saved.PositionY}
		t.modes = append(t.modes, m)
	}
	p.Target.Index = invalidIndex
	p.Target.Rotation, p.Target.Scaling = saved.Rotation, saved.Scaling
	p.Target.Refresh = rational{saved.Mode.RefreshNum, saved.Mode.RefreshDen}
	if p.Target.Refresh.Den == 0 || p.Target.Refresh.Num == 0 {
		p.Target.Refresh = rational{}
		if saved.Mode.RefreshHz != 0 {
			p.Target.Refresh = rational{saved.Mode.RefreshHz, 1}
		}
	}
	if p.Target.Refresh.Num != 0 && p.Target.Refresh.Den != 0 {
		p.Target.Scanline = saved.Scanline
		if p.Target.Scanline == 0 {
			p.Target.Scanline = 1 // DISPLAYCONFIG_SCANLINE_ORDERING_PROGRESSIVE
		}
	} else {
		p.Target.Scanline = 0 // DISPLAYCONFIG_SCANLINE_ORDERING_UNSPECIFIED
	}
	t.paths = append(t.paths, p)
}
func (b platformTopologyBackend) ApplyVirtualOnly(v VirtualTarget, mode Mode) error {
	m, err := locateVirtual(allPaths, v)
	if err != nil {
		return err
	}
	p := m.paths[m.index]
	var t topology
	appendActive(&t, p, TopologyPath{Mode: mode, PixelFormat: 4, Rotation: 1, Scaling: 128}) // identity rotation, driver-preferred scaling
	if err = validateApply(t); err != nil {
		return err
	}
	return poll(topologyTimeout, func() error {
		s, err := b.QueryActiveTopology()
		if err != nil {
			return err
		}
		if len(s.Paths) == 1 {
			p := s.Paths[0]
			if p.matchesVirtual(v) && p.Mode.Width == mode.Width && p.Mode.Height == mode.Height && (mode.RefreshHz == 0 || mode.RefreshHz == p.Mode.RefreshHz) {
				return nil
			}
		}
		return ErrVirtualDisplayNotActive
	})
}
func (b platformTopologyBackend) SetVirtualMode(v VirtualTarget, m Mode) error {
	mon, err := locateVirtual(onlyActive, v)
	if err != nil {
		return err
	}
	if err = mon.configure(m, func(t topology, f uintptr) error {
		err := submitConfig(t, f)
		if err != nil && f == superScreenValidateFlags {
			return errors.Join(ErrTopologyValidationFailed, err)
		}
		return err
	}); err != nil {
		return err
	}
	return poll(topologyTimeout, func() error {
		s, err := b.QueryVirtualTarget(v)
		if err != nil {
			return err
		}
		if !sameMode(s.CurrentMode, m) {
			return errors.New("virtual mode readback mismatch")
		}
		return nil
	})
}

// All-paths can contain several source routes to one monitor. Resolve the
// target identity first, then assign distinct sources to extended desktops.
func replayConfig(saved TopologySnapshot, available []monitor) (topology, error) {
	return routeConfig(saved, available, false)
}

func routeConfig(saved TopologySnapshot, available []monitor, thirdParty bool) (topology, error) {
	type route struct {
		saved      TopologyPath
		candidates []displayPath
	}
	var routes []route
	seen := map[endpoint]bool{}
	for _, s := range saved.Paths {
		if s.IsVirtual != thirdParty || s.IsSudoVDA || s.isGhost() {
			continue
		}
		r := route{saved: s}
		best := 0
		for _, m := range available {
			p := m.paths[m.index]
			rank := physicalRank(s.TargetIdentity, m.id)
			if thirdParty && rank != 3 {
				continue // Only replay an exact non-SudoVDA device path.
			}
			if rank == 0 || rank < best {
				continue
			}
			if rank > best {
				r.candidates = nil
				best = rank
			}
			r.candidates = append(r.candidates, p)
		}
		if len(r.candidates) == 0 {
			if thirdParty {
				continue
			}
			return topology{}, ErrTargetNotFound
		}
		key := targetKey(r.candidates[0])
		if seen[key] {
			return topology{}, errors.New("duplicate saved physical target")
		}
		seen[key] = true
		for _, p := range r.candidates {
			if targetKey(p) != key {
				return topology{}, errors.New("ambiguous physical target identity")
			}
		}
		slices.SortStableFunc(r.candidates, func(a, b displayPath) int {
			score := func(p displayPath) int {
				n := int(p.Flags & 1)
				if p.Source.ID == s.SourceID {
					n += 2
				}
				return n
			}
			return score(b) - score(a)
		})
		routes = append(routes, r)
	}
	if len(routes) == 0 {
		return topology{}, ErrTargetNotFound
	}
	chosen := make([]displayPath, len(routes))
	// Let database recovery take over if a driver exposes a large matrix of
	// incompatible clone routes. Recovery must not spend unbounded time here.
	budget := 100000
	var assign func(int) bool
	assign = func(i int) bool {
		if i == len(routes) {
			return true
		}
		for _, p := range routes[i].candidates {
			if budget <= 0 {
				return false
			}
			budget--
			ok := true
			for j, prev := range chosen[:i] {
				clone := routes[i].saved.CloneGroup != 0 && routes[i].saved.CloneGroup == routes[j].saved.CloneGroup
				if clone != (sourceKey(p) == sourceKey(prev)) {
					ok = false
					break
				}
			}
			if ok {
				chosen[i] = p
				if assign(i + 1) {
					return true
				}
			}
		}
		return false
	}
	if !assign(0) {
		return topology{}, errors.New("no compatible physical display source routes")
	}
	var config topology
	for i, p := range chosen {
		appendActive(&config, p, routes[i].saved)
	}
	return config, nil
}

// Removal of the sole active output can leave CCD between PnP generations.
// Re-enumerate before every attempt, including after a failed validation.
func retryDisplayConfig(timeout time.Duration, attempt func() error) error {
	deadline := time.Now().Add(timeout)
	for {
		err := attempt()
		if err == nil || !(errors.Is(err, windows.ERROR_GEN_FAILURE) ||
			errors.Is(err, windows.ERROR_INVALID_PARAMETER) || errors.Is(err, windows.ERROR_NOT_READY) ||
			errors.Is(err, windows.ERROR_DEVICE_NOT_CONNECTED) || errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) ||
			errors.Is(err, ErrTargetNotFound)) {
			return err
		}
		if time.Until(deadline) < 150*time.Millisecond {
			return err
		}
		time.Sleep(150 * time.Millisecond)
	}
}

func availableRoutes() (physical, thirdParty []monitor, err error) {
	t, err := queryTopology(allPaths)
	if err != nil {
		return nil, nil, err
	}
	return t.availableRoutes()
}

func (t topology) availableRoutes() (physical, thirdParty []monitor, err error) {
	var unresolved error
	for i, p := range t.paths {
		if !p.Target.isAvailable() {
			continue
		}
		id, err := pathIdentity(p)
		if err != nil {
			unresolved = err
			continue
		}
		path, err := adapterPath(p.Target.Adapter)
		if err != nil {
			unresolved = err
			continue
		}
		m := monitor{t, i, id}
		if !isVirtualTarget(p.Target.Technology, id, path) {
			physical = append(physical, m)
		} else if !isSudoVDA(id) {
			thirdParty = append(thirdParty, m)
		}
	}
	if len(physical) == 0 {
		return nil, thirdParty, unresolved
	}
	return physical, thirdParty, nil
}

func physicalRoutes() ([]monitor, error) {
	physical, _, err := availableRoutes()
	return physical, err
}

func (b platformTopologyBackend) replay(saved TopologySnapshot) error {
	return replayTopology(saved, physicalRoutes, validateApply, b.QueryActiveTopology)
}

func replayTopology(saved TopologySnapshot, routes func() ([]monitor, error), apply func(topology) error, query func() (TopologySnapshot, error)) error {
	// Share one budget across application and exact readback. Leave time for
	// the database fallback even when a physical output never comes back.
	deadline := time.Now().Add(restoreTopologyTimeout)
	var config topology
	err := retryDisplayConfig(replayApplyTimeout, func() error {
		available, err := routes()
		if err != nil {
			return err
		}
		config, err = replayConfig(saved, available)
		if err != nil {
			return err
		}
		return apply(config)
	})
	if err != nil {
		return err
	}
	return poll(time.Until(deadline), func() error {
		s, err := query()
		if err != nil {
			return err
		}
		matched, err := saved.matchPhysical(s)
		if err != nil {
			return err
		}
		for i, got := range matched {
			expected := config.paths[i]
			if got.AdapterLUID != adapterID(expected.Target.Adapter) || got.TargetID != expected.Target.ID {
				return errors.New("physical display route changed during replay")
			}
		}
		return nil
	})
}
func (b platformTopologyBackend) RestoreTopology(saved TopologySnapshot) (bool, error) {
	if saved.physicalCount() == 0 {
		return restoreHeadless(saved, b.QueryActiveTopology, availableRoutes, validateApply, setConfig.Call)
	}
	return finishTopologyRestore(b.replay(saved), setConfig.Call, b.QueryActiveTopology)
}

func restoreHeadless(saved TopologySnapshot, query func() (TopologySnapshot, error),
	routes func() ([]monitor, []monitor, error), apply func(topology) error,
	set func(...uintptr) (uintptr, uintptr, error)) (bool, error) {
	// A newly attached physical desktop takes priority. Do not cycle it
	// through the display database if Windows already activated it.
	var physical, other []monitor
	var active TopologySnapshot
	err := retryDisplayConfig(time.Second, func() error {
		var err error
		active, err = query()
		if err != nil || active.physicalCount() > 0 {
			return err
		}
		physical, other, err = routes()
		return err
	})
	if err != nil || active.physicalCount() > 0 {
		return false, err
	}
	if len(physical) != 0 {
		return finishTopologyRestore(ErrTargetNotFound, set, query)
	}
	// An unrelated driver can disappear independently. Its routes are
	// best effort and can never become a mandatory physical baseline.
	if cfg, err := routeConfig(saved, other, true); err == nil {
		if current, err := query(); err == nil && current.physicalCount() == 0 {
			_ = apply(cfg)
		}
	}
	return false, nil
}

func finishTopologyRestore(err error, set func(...uintptr) (uintptr, uintptr, error), query func() (TopologySnapshot, error)) (bool, error) {
	if err == nil {
		return false, nil
	}
	setErr := retryDisplayConfig(time.Second, func() error {
		rc, _, _ := set(0, 0, 0, 0, applyConfig|databaseCurrent)
		if rc != 0 {
			return fmt.Errorf("apply current display database: %w", syscall.Errno(rc))
		}
		return nil
	})
	if setErr != nil {
		return true, errors.Join(err, setErr)
	}
	fallbackErr := poll(restoreTopologyTimeout, func() error {
		s, err := query()
		if err != nil {
			return err
		}
		if s.physicalCount() == 0 {
			return errors.New("database restore has no active physical output")
		}
		return nil
	})
	if fallbackErr != nil {
		return true, errors.Join(err, fallbackErr)
	}
	return true, nil
}
