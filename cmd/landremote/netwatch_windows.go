//go:build windows

package main

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modIPHlpAPI                   = windows.NewLazySystemDLL("iphlpapi.dll")
	procNotifyUnicastIPAddrChange = modIPHlpAPI.NewProc("NotifyUnicastIpAddressChange")
	procNotifyRouteChange         = modIPHlpAPI.NewProc("NotifyRouteChange2")
	procCancelMibChangeNotify2    = modIPHlpAPI.NewProc("CancelMibChangeNotify2")
)

var excludedAdapterTokens = []string{
	"wintun", "wireguard", "tap-windows", "mihomo", "clash", "tailscale",
	"zerotier", "hyper-v", "vmware", "virtualbox", "vbox", "vethernet",
	"npcap", "loopback", "teredo", "isatap", "bluetooth", "virtual", "vpn", "tun",
}

func isExcludedAdapterName(name, desc string) bool {
	combined := strings.ToLower(name + " " + desc)
	for _, tok := range excludedAdapterTokens {
		if strings.Contains(combined, tok) {
			return true
		}
	}
	return false
}

func hasIPv4Gateway(aa *windows.IpAdapterAddresses) bool {
	for gw := aa.FirstGatewayAddress; gw != nil; gw = gw.Next {
		if gw.Address.Sockaddr == nil {
			continue
		}
		sa := (*syscall.RawSockaddrInet4)(unsafe.Pointer(gw.Address.Sockaddr))
		if sa.Family != windows.AF_INET {
			continue
		}
		if ip := netip.AddrFrom4(sa.Addr); ip.IsValid() && !ip.IsUnspecified() {
			return true
		}
	}
	return false
}

// physicalFast enumerates Up physical IPv4 adapters via GetAdaptersAddresses
// without spawning PowerShell, excluding VPN/TUN/VM/loopback/APIPA interfaces.
func physicalFast() ([]endpoint, error) {
	const flags = windows.GAA_FLAG_INCLUDE_PREFIX | windows.GAA_FLAG_INCLUDE_GATEWAYS
	size := uint32(16 * 1024)
	buf := make([]byte, size)
	for i := 0; i < 3; i++ {
		err := windows.GetAdaptersAddresses(windows.AF_INET, flags, 0, (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0])), &size)
		if err == nil {
			break
		}
		if err != windows.ERROR_BUFFER_OVERFLOW {
			return nil, fmt.Errorf("candidate: GetAdaptersAddresses: %w", err)
		}
		buf = make([]byte, size)
	}

	var rows []endpoint
	for aa := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0])); aa != nil; aa = aa.Next {
		if aa.OperStatus != windows.IfOperStatusUp {
			continue
		}
		if aa.IfType != windows.IF_TYPE_ETHERNET_CSMACD && aa.IfType != windows.IF_TYPE_IEEE80211 {
			continue
		}
		if aa.PhysicalAddressLength == 0 || aa.IfIndex == 0 {
			continue
		}
		friendly := windows.UTF16PtrToString(aa.FriendlyName)
		desc := windows.UTF16PtrToString(aa.Description)
		if isExcludedAdapterName(friendly, desc) {
			continue
		}
		hasGateway := hasIPv4Gateway(aa)
		for ua := aa.FirstUnicastAddress; ua != nil; ua = ua.Next {
			if ua.Address.Sockaddr == nil {
				continue
			}
			sa := (*syscall.RawSockaddrInet4)(unsafe.Pointer(ua.Address.Sockaddr))
			if sa.Family != windows.AF_INET {
				continue
			}
			ip := netip.AddrFrom4(sa.Addr)
			if !ip.Is4() || !ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLoopback() {
				continue
			}
			prefix := int(ua.OnLinkPrefixLength)
			if prefix <= 0 || prefix > 32 {
				continue
			}
			rows = append(rows, endpoint{
				Interface:  friendly,
				IP:         ip,
				Index:      int(aa.IfIndex),
				PrefixLen:  prefix,
				HasGateway: hasGateway,
			})
		}
	}
	return rows, nil
}

// NewCallback slots live for the process lifetime. Share one trampoline and
// pass an opaque, never-reused ID to Windows instead of a pointer into Go.
var ipChangeCallback = syscall.NewCallback(dispatchIPChange)

type ipWatch struct {
	onEvent func()
	pending sync.WaitGroup
}

var ipWatches = struct {
	sync.Mutex
	next uintptr
	live map[uintptr]*ipWatch
}{live: make(map[uintptr]*ipWatch)}

func dispatchIPChange(id, _ uintptr, _ uint32) uintptr {
	ipWatches.Lock()
	w := ipWatches.live[id]
	if w != nil {
		w.pending.Add(1)
	}
	ipWatches.Unlock()
	if w != nil {
		defer w.pending.Done()
		if w.onEvent != nil {
			w.onEvent()
		}
	}
	return 0
}

// watchOSIPChanges subscribes to unicast address and route changes. The returned
// stop function waits for in-flight callbacks. As with CancelMibChangeNotify2
// itself, onEvent must not synchronously stop its own watch.
func watchOSIPChanges(ctx context.Context, onEvent func()) (func(), error) {
	if err := procNotifyUnicastIPAddrChange.Find(); err != nil {
		return func() {}, err
	}
	if err := procCancelMibChangeNotify2.Find(); err != nil {
		return func() {}, err
	}
	if err := procNotifyRouteChange.Find(); err != nil {
		return func() {}, err
	}
	unregister := func(handle uintptr) {
		_, _, _ = procCancelMibChangeNotify2.Call(handle)
	}
	stopAddr, err := startIPWatch(ctx, onEvent, registerIPWatch, unregister)
	if err != nil {
		return stopAddr, err
	}
	stopRoute, err := startIPWatch(ctx, onEvent, func(id uintptr) (uintptr, error) {
		var handle uintptr
		rc, _, _ := procNotifyRouteChange.Call(uintptr(windows.AF_UNSPEC), ipChangeCallback, id, 0, uintptr(unsafe.Pointer(&handle)))
		if rc != 0 {
			return 0, fmt.Errorf("NotifyRouteChange2 failed: %d", rc)
		}
		return handle, nil
	}, unregister)
	if err != nil {
		stopAddr()
		return func() {}, err
	}
	return func() { stopAddr(); stopRoute() }, nil
}

func registerIPWatch(id uintptr) (uintptr, error) {
	var handle uintptr
	r1, _, _ := procNotifyUnicastIPAddrChange.Call(
		uintptr(windows.AF_UNSPEC),
		ipChangeCallback,
		id,
		0, // InitialNotification = FALSE
		uintptr(unsafe.Pointer(&handle)),
	)
	if r1 != 0 {
		return 0, fmt.Errorf("NotifyUnicastIpAddressChange failed: %d", r1)
	}
	return handle, nil
}

func startIPWatch(ctx context.Context, onEvent func(), register func(uintptr) (uintptr, error), unregister func(uintptr)) (func(), error) {
	w := &ipWatch{onEvent: onEvent}
	ipWatches.Lock()
	if ipWatches.next == ^uintptr(0) {
		ipWatches.Unlock()
		return func() {}, fmt.Errorf("IP change watch IDs exhausted")
	}
	ipWatches.next++
	id := ipWatches.next
	ipWatches.live[id] = w
	ipWatches.Unlock()

	handle, err := register(id)
	stop := sync.OnceFunc(func() {
		// Serialize removal with callback admission, then drop the lock before
		// Windows waits for callbacks, including any already queued.
		ipWatches.Lock()
		delete(ipWatches.live, id)
		ipWatches.Unlock()
		if handle != 0 {
			unregister(handle)
		}
		w.pending.Wait()
	})
	if err != nil {
		stop()
		return func() {}, err
	}
	detach := context.AfterFunc(ctx, stop)
	return func() {
		detach()
		stop()
	}, nil
}
