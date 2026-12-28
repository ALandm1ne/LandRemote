package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	fwProfileDomain   = 1
	fwProfilePrivate  = 2
	fwProfilePublic   = 4
	fwProfileAll      = fwProfileDomain | fwProfilePrivate | fwProfilePublic
	fwDirIn           = 1
	fwActionBlock     = 0
	fwActionAllow     = 1
	fwProtoTCP        = 6
	fwProtoUDP        = 17
	fwProtoAny        = 256
	fwEdgeDeferToUser = 3
	fwRuleNameTCP     = "LandRemote (TCP-In)"
	fwRuleNameUDP     = "LandRemote (UDP-In)"
	fwRuleGroup       = "LandRemote"
)

type firewallRule struct {
	Name, Description, ApplicationName, Grouping                string
	Direction, Action, Profiles, Protocol, EdgeTraversalOptions int32
	Enabled                                                     bool
}

type firewallStore interface {
	CurrentProfileTypes() (int32, error)
	FirewallEnabled(int32) (bool, error)
	BlockAllInboundTraffic(int32) (bool, error)
	DefaultInboundAction(int32) (int32, error)
	ListRules() ([]firewallRule, error)
	AddRule(firewallRule) error
	RemoveRuleByName(string) error
}

func firewallApp(path string) string {
	path = strings.TrimSpace(path)
	if strings.Contains(path, "%") {
		src, err := windows.UTF16PtrFromString(path)
		if err != nil {
			return ""
		}
		buf := make([]uint16, 32768)
		n, err := windows.ExpandEnvironmentStrings(src, &buf[0], uint32(len(buf)))
		if err != nil || n == 0 || n > uint32(len(buf)) {
			return ""
		}
		path = strings.TrimSpace(windows.UTF16ToString(buf[:n]))
	}
	if !filepath.IsAbs(path) {
		return ""
	}
	return filepath.Clean(path)
}

func isAutoQueryUserRule(r firewallRule, appDir string) bool {
	if r.Direction != fwDirIn || strings.TrimSpace(r.Grouping) != "" {
		return false
	}
	path := firewallApp(r.ApplicationName)
	if !strings.EqualFold(path, filepath.Join(appDir, "landremote.exe")) && !strings.EqualFold(path, filepath.Join(appDir, "landremote-qt.exe")) {
		return false
	}
	if r.EdgeTraversalOptions == fwEdgeDeferToUser {
		return true
	}
	name := strings.TrimSpace(r.Name)
	if r.Action != fwActionBlock || !strings.EqualFold(name, strings.TrimSpace(r.Description)) {
		return false
	}
	switch strings.ToLower(name) {
	case "landremote", "landremote.exe", "landremote-qt", "landremote-qt.exe":
		return true
	}
	return false
}

func managedFirewallRules(dir string) []firewallRule {
	tcp := firewallRule{
		Name: fwRuleNameTCP, ApplicationName: filepath.Join(dir, "landremote.exe"),
		Grouping: fwRuleGroup, Direction: fwDirIn, Action: fwActionAllow,
		Profiles: fwProfileAll, Protocol: fwProtoTCP, Enabled: true,
	}
	udp := tcp
	udp.Name, udp.Protocol = fwRuleNameUDP, fwProtoUDP
	return []firewallRule{tcp, udp}
}

// INetFwRules.Remove accepts only a display name. Recheck the complete
// collection before each removal, including disabled and outbound rules.
func removeFirewallName(store firewallStore, name string, owned func(firewallRule) bool) error {
	if strings.TrimSpace(name) == "" {
		return errors.New("empty firewall rule name")
	}
	for attempt := 0; ; attempt++ {
		rules, err := store.ListRules()
		if err != nil {
			return err
		}
		found := false
		for _, r := range rules {
			if !strings.EqualFold(name, r.Name) {
				continue
			}
			if !owned(r) {
				return fmt.Errorf("skipping ambiguous firewall rule %q", name)
			}
			found = true
		}
		if !found {
			return nil
		}
		if attempt >= 8 {
			return fmt.Errorf("firewall removal limit for %q", name)
		}
		if err := store.RemoveRuleByName(name); err != nil {
			if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
	}
}

func removeQueryRules(store firewallStore, dir string) error {
	rules, err := store.ListRules()
	if err != nil {
		return err
	}
	owned := func(r firewallRule) bool { return isAutoQueryUserRule(r, dir) }
	seen := map[string]bool{}
	var result error
	for _, r := range rules {
		key := strings.ToLower(r.Name)
		if !owned(r) || seen[key] {
			continue
		}
		seen[key] = true
		result = errors.Join(result, removeFirewallName(store, r.Name, owned))
	}
	return result
}

func syncManagedFirewall(store firewallStore, dir string, install bool) error {
	var result error
	for _, want := range managedFirewallRules(dir) {
		err := removeFirewallName(store, want.Name, func(r firewallRule) bool {
			app := firewallApp(r.ApplicationName)
			matchApp := strings.EqualFold(app, want.ApplicationName) ||
				(install && app != "" && strings.EqualFold(filepath.Base(app), "landremote.exe"))
			return r.Grouping == fwRuleGroup && r.Direction == fwDirIn && r.Action == fwActionAllow &&
				r.Protocol == want.Protocol && matchApp
		})
		if err == nil && install {
			err = store.AddRule(want)
		}
		result = errors.Join(result, err)
	}
	return result
}

func setupFirewallWithStore(store firewallStore, appDir string) error {
	return errors.Join(removeQueryRules(store, appDir), syncManagedFirewall(store, appDir, true))
}

func cleanupFirewallWithStore(store firewallStore, appDir string) error {
	return errors.Join(syncManagedFirewall(store, appDir, false), removeQueryRules(store, appDir))
}

func inspectFirewallHealthWithStore(store firewallStore, exePath string) firewallHealth {
	mask, err := store.CurrentProfileTypes()
	if err != nil || mask&fwProfileAll == 0 {
		return unknownFirewall()
	}
	exePath = filepath.Clean(exePath)
	h := firewallHealth{Status: "ok", OK: true, Summary: "入站网络权限正常"}
	var rules []firewallRule
	var blockAll, blocked, custom, missing bool
	for i, name := range []string{"domain", "private", "public"} {
		bit := int32(1) << i
		if mask&bit == 0 {
			continue
		}
		h.ActiveProfiles = append(h.ActiveProfiles, name)
		enabled, err := store.FirewallEnabled(bit)
		if err != nil {
			return unknownFirewall()
		}
		if !enabled {
			continue
		}
		all, err := store.BlockAllInboundTraffic(bit)
		if err != nil {
			return unknownFirewall()
		}
		if all {
			blockAll = true
			continue
		}
		if rules == nil {
			rules, err = store.ListRules()
			if err != nil {
				return unknownFirewall()
			}
		}
		var tcp, udp bool
		for _, r := range rules {
			if !r.Enabled || r.Direction != fwDirIn || r.Profiles&bit == 0 || !strings.EqualFold(firewallApp(r.ApplicationName), exePath) {
				continue
			}
			switch r.Action {
			case fwActionBlock:
				blocked = true
				custom = custom || !isAutoQueryUserRule(r, filepath.Dir(exePath))
			case fwActionAllow:
				tcp = tcp || r.Protocol == fwProtoTCP || r.Protocol == fwProtoAny
				udp = udp || r.Protocol == fwProtoUDP || r.Protocol == fwProtoAny
			}
		}
		if !blocked && (!tcp || !udp) {
			action, err := store.DefaultInboundAction(bit)
			if err != nil {
				return unknownFirewall()
			}
			missing = missing || action == fwActionBlock
		}
	}
	switch {
	case blockAll:
		h.Status, h.Summary = "blocked_custom", "Windows 防火墙已开启「阻止所有传入连接」，请在 Windows 防火墙设置中关闭该选项。"
	case custom:
		h.Status, h.Summary = "blocked_custom", "检测到自定义防火墙阻止策略，无法自动清除，请在 Windows 防火墙高级设置中放行 landremote.exe。"
	case blocked:
		h.Status, h.Summary, h.Repairable = "blocked_auto", "Windows 防火墙已阻止入站连接，可在此修复网络权限。", true
	case missing:
		h.Status, h.Summary, h.Repairable = "missing_allow", "当前网络配置缺少入站放行规则，可能导致其他设备无法连入。", true
	}
	h.OK = h.Status == "ok"
	return h
}

// COM ownership is confined to one apartment. S_FALSE also acquires a
// reference. RPC_E_CHANGED_MODE borrows the caller's existing apartment.
func firewallApartment(fn func() error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED)
	switch err {
	case nil, syscall.Errno(1):
		defer windows.CoUninitialize()
	case syscall.Errno(0x80010106):
	default:
		return err
	}
	return fn()
}

var (
	fwCreate     = windows.NewLazySystemDLL("ole32.dll").NewProc("CoCreateInstance")
	fwAutomation = windows.NewLazySystemDLL("oleaut32.dll")
	fwAlloc      = fwAutomation.NewProc("SysAllocString")
	fwFree       = fwAutomation.NewProc("SysFreeString")
	fwClear      = fwAutomation.NewProc("VariantClear")
)

const (
	fwPolicyClass = "{E2B3C97F-6AE1-41AC-817A-F6F92166D7DD}"
	fwPolicyIID   = "{98325047-C671-4174-8D81-DEFCD3F03186}"
	fwRuleClass   = "{2C5BC43E-3369-4C33-AB0C-BE9469677AF4}"
	fwRuleIID     = "{AF230D27-BABA-4E42-ACED-F524F22CFCE2}"
	fwRule2IID    = "{9C27C8DA-189B-4DDE-89F7-8B39A316782C}"
	fwEnumIID     = "{00020404-0000-0000-C000-000000000046}"
)

// Slots from netfw.h include IUnknown (0..2) and IDispatch (3..6).
// IEnumVARIANT inherits directly from IUnknown. Its Next is slot 3.
// INetFwRule property setters immediately follow their getters. Keep the
// same offsets on both paths, including the 16-bit VARIANT_BOOL property.
const (
	fwNameSlot        = 7
	fwDescriptionSlot = 9
	fwApplicationSlot = 11
	fwProtocolSlot    = 15
	fwDirectionSlot   = 27
	fwEnabledSlot     = 33
	fwGroupingSlot    = 35
	fwProfilesSlot    = 37
	fwActionSlot      = 41
	fwEdgeOptionsSlot = 43 // INetFwRule2
)

type fwCOM struct{ vtable *[45]uintptr }
type fwVariant struct {
	vt       uint16
	reserved [3]uint16
	value    *fwCOM
	extra    uintptr // VARIANT's largest union member is a pair of pointers
}

func fwError(hr uintptr) error {
	if int32(hr) >= 0 {
		return nil
	}
	if uint32(hr) == 0x80070002 {
		return windows.ERROR_FILE_NOT_FOUND
	}
	return fmt.Errorf("firewall HRESULT 0x%08x", uint32(hr))
}

//go:uintptrescapes
func (o *fwCOM) call(slot int, args ...uintptr) error {
	hr, _, _ := syscall.SyscallN(o.vtable[slot], append([]uintptr{uintptr(unsafe.Pointer(o))}, args...)...)
	return fwError(hr)
}
func (o *fwCOM) release() { o.call(2) }

func newFWObject(class, iid string) (*fwCOM, error) {
	cls, err := windows.GUIDFromString(class)
	if err != nil {
		return nil, err
	}
	id, err := windows.GUIDFromString(iid)
	if err != nil {
		return nil, err
	}
	var obj *fwCOM
	hr, _, _ := fwCreate.Call(uintptr(unsafe.Pointer(&cls)), 0, 1, uintptr(unsafe.Pointer(&id)), uintptr(unsafe.Pointer(&obj)))
	return obj, fwError(hr)
}

func (o *fwCOM) query(iid string) (*fwCOM, error) {
	id, err := windows.GUIDFromString(iid)
	if err != nil {
		return nil, err
	}
	var obj *fwCOM
	err = o.call(0, uintptr(unsafe.Pointer(&id)), uintptr(unsafe.Pointer(&obj)))
	return obj, err
}
func (o *fwCOM) number(slot int) (int32, error) {
	var v int32
	err := o.call(slot, uintptr(unsafe.Pointer(&v)))
	return v, err
}
func (o *fwCOM) str(slot int) (string, error) {
	var b *uint16
	err := o.call(slot, uintptr(unsafe.Pointer(&b)))
	if b != nil {
		defer fwFree.Call(uintptr(unsafe.Pointer(b)))
	}
	if err != nil || b == nil {
		return "", err
	}
	return windows.UTF16PtrToString(b), nil
}
func (o *fwCOM) setString(slot int, s string) error {
	p, err := windows.UTF16PtrFromString(s)
	if err != nil {
		return err
	}
	b, _, _ := fwAlloc.Call(uintptr(unsafe.Pointer(p)))
	if b == 0 {
		return errors.New("SysAllocString failed")
	}
	defer fwFree.Call(b)
	return o.call(slot, b)
}

type nativeFirewall struct{ policy, rules *fwCOM }

func withFirewallStore(fn func(firewallStore) error) error {
	return firewallApartment(func() error {
		policy, err := newFWObject(fwPolicyClass, fwPolicyIID)
		if err != nil {
			return err
		}
		defer policy.release()
		var rules *fwCOM
		if err = policy.call(18, uintptr(unsafe.Pointer(&rules))); err != nil {
			return err
		}
		defer rules.release()
		return fn(nativeFirewall{policy, rules})
	})
}
func (s nativeFirewall) CurrentProfileTypes() (int32, error) { return s.policy.number(7) }
func (s nativeFirewall) FirewallEnabled(profile int32) (bool, error) {
	var v int16
	err := s.policy.call(8, uintptr(profile), uintptr(unsafe.Pointer(&v)))
	return v != 0, err
}
func (s nativeFirewall) BlockAllInboundTraffic(profile int32) (bool, error) {
	var v int16
	err := s.policy.call(12, uintptr(profile), uintptr(unsafe.Pointer(&v)))
	return v != 0, err
}
func (s nativeFirewall) DefaultInboundAction(profile int32) (int32, error) {
	var v int32
	err := s.policy.call(23, uintptr(profile), uintptr(unsafe.Pointer(&v)))
	return v, err
}

func nextFirewallRule(enum *fwCOM) (r firewallRule, more bool, err error) {
	var v fwVariant
	defer fwClear.Call(uintptr(unsafe.Pointer(&v)))
	var fetched uint32
	if err = enum.call(3, 1, uintptr(unsafe.Pointer(&v)), uintptr(unsafe.Pointer(&fetched))); err != nil || fetched == 0 {
		return
	}
	if (v.vt != 9 && v.vt != 13) || v.value == nil {
		return r, false, errors.New("invalid firewall rule VARIANT")
	}
	rule, err := v.value.query(fwRuleIID)
	if err != nil {
		return r, false, err
	}
	defer rule.release()
	for _, p := range []struct {
		slot int
		dst  *string
	}{
		{fwNameSlot, &r.Name}, {fwDescriptionSlot, &r.Description},
		{fwApplicationSlot, &r.ApplicationName}, {fwGroupingSlot, &r.Grouping},
	} {
		if *p.dst, err = rule.str(p.slot); err != nil {
			return r, false, err
		}
	}
	for _, p := range []struct {
		slot int
		dst  *int32
	}{
		{fwProtocolSlot, &r.Protocol}, {fwDirectionSlot, &r.Direction},
		{fwProfilesSlot, &r.Profiles}, {fwActionSlot, &r.Action},
	} {
		if *p.dst, err = rule.number(p.slot); err != nil {
			return r, false, err
		}
	}
	var enabled int16
	if err = rule.call(fwEnabledSlot, uintptr(unsafe.Pointer(&enabled))); err != nil {
		return r, false, err
	}
	r.Enabled = enabled != 0
	rule2, err := rule.query(fwRule2IID)
	if err != nil {
		return r, false, err
	}
	defer rule2.release()
	r.EdgeTraversalOptions, err = rule2.number(fwEdgeOptionsSlot)
	return r, true, err
}

func (s nativeFirewall) ListRules() ([]firewallRule, error) {
	var unknown *fwCOM
	if err := s.rules.call(11, uintptr(unsafe.Pointer(&unknown))); err != nil {
		return nil, err
	}
	defer unknown.release()
	enum, err := unknown.query(fwEnumIID)
	if err != nil {
		return nil, err
	}
	defer enum.release()
	list := []firewallRule{}
	for {
		r, more, err := nextFirewallRule(enum)
		if err != nil {
			return nil, err
		}
		if !more {
			return list, nil
		}
		list = append(list, r)
	}
}
func (s nativeFirewall) RemoveRuleByName(name string) error { return s.rules.setString(9, name) }
func (s nativeFirewall) AddRule(r firewallRule) error {
	obj, err := newFWObject(fwRuleClass, fwRuleIID)
	if err != nil {
		return err
	}
	defer obj.release()
	if err := configureFirewallRule(obj, r); err != nil {
		return err
	}
	return s.rules.call(8, uintptr(unsafe.Pointer(obj)))
}

func configureFirewallRule(obj *fwCOM, r firewallRule) error {
	for _, p := range []struct {
		slot  int
		value string
	}{{fwNameSlot, r.Name}, {fwApplicationSlot, r.ApplicationName}, {fwGroupingSlot, r.Grouping}} {
		if err := obj.setString(p.slot+1, p.value); err != nil {
			return err
		}
	}
	var enabled int32
	if r.Enabled {
		enabled = -1
	}
	for _, p := range []struct {
		slot  int
		value int32
	}{
		{fwProtocolSlot, r.Protocol}, {fwDirectionSlot, r.Direction}, {fwProfilesSlot, r.Profiles},
		{fwActionSlot, r.Action}, {fwEnabledSlot, enabled},
	} {
		if err := obj.call(p.slot+1, uintptr(p.value)); err != nil {
			return err
		}
	}
	return nil
}

func inspectFirewall() firewallHealth {
	exe, err := os.Executable()
	if err != nil {
		return unknownFirewall()
	}
	result := unknownFirewall()
	_ = withFirewallStore(func(store firewallStore) error {
		result = inspectFirewallHealthWithStore(store, exe)
		return nil
	})
	return result
}

func elevateFirewall(ctx context.Context) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	dir := filepath.Dir(exe)
	if !strings.EqualFold(filepath.Base(exe), "landremote.exe") {
		return errors.New("unexpected firewall helper")
	}
	return firewallApartment(func() error {
		si := serviceShellExecuteInfo{Mask: 0x40 | 0x100 | 0x400, Show: windows.SW_HIDE}
		si.Size = uint32(unsafe.Sizeof(si))
		si.Verb, _ = windows.UTF16PtrFromString("runas")
		si.File, _ = windows.UTF16PtrFromString(exe)
		si.Directory, _ = windows.UTF16PtrFromString(dir)
		si.Parameters, _ = windows.UTF16PtrFromString(windows.ComposeCommandLine([]string{"uninstall-cleanup", "--action", "setup-firewall", "--app-dir", dir}))
		ok, _, err := serviceShellExecuteEx.Call(uintptr(unsafe.Pointer(&si)))
		if ok == 0 {
			if errors.Is(err, windows.ERROR_CANCELLED) {
				return errServiceCancelled
			}
			return err
		}
		if si.Process == 0 {
			return errors.New("missing firewall process handle")
		}
		defer windows.CloseHandle(si.Process)
		ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		for ctx.Err() == nil {
			state, err := windows.WaitForSingleObject(si.Process, 100)
			if err != nil {
				return err
			}
			if state == windows.WAIT_OBJECT_0 {
				var code uint32
				if err = windows.GetExitCodeProcess(si.Process, &code); err != nil {
					return err
				}
				if code != 0 {
					return fmt.Errorf("firewall setup exited %d", code)
				}
				return nil
			}
		}
		return ctx.Err()
	})
}
