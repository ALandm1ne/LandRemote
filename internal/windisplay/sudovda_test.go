package windisplay

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

func TestSudoVDAWireContract(t *testing.T) {
	for _, f := range []uint32{superScreenValidateFlags, superScreenApplyFlags} {
		if f&0x200 != 0 {
			t.Fatal("SDC_SAVE_TO_DATABASE present", f)
		}
	}
	if superScreenValidateFlags != 0x460 || superScreenApplyFlags != 0x4a0 {
		t.Fatal("unexpected Super Screen config flags")
	}
	codes := [...]uint32{ioctlAddVirtualDisplay, ioctlRemoveVirtualDisplay, ioctlSetRenderAdapter, ioctlGetWatchdog, ioctlDriverPing, ioctlGetProtocolVersion}
	if codes != ([6]uint32{0x222000, 0x222004, 0x222008, 0x22200c, 0x222220, 0x2223fc}) {
		t.Fatal(codes)
	}
	sizes := [...]uintptr{unsafe.Sizeof(sudoVDAAddParams{}), unsafe.Sizeof(sudoVDAAddOut{}), unsafe.Sizeof(sudoVDARemoveParams{}), unsafe.Sizeof(sudoVDASetRenderAdapterParams{}), unsafe.Sizeof(sudoVDAWatchdogOut{}), unsafe.Sizeof(sudoVDAProtocolVersion{})}
	if sizes != ([6]uintptr{56, 12, 16, 8, 8, 4}) {
		t.Fatal(sizes)
	}
	for hz, want := range map[uint32]uint32{0: 60000, 60: 60000, 144: 144000} {
		p, err := addParams(VirtualDisplaySpec{RefreshHz: hz})
		if err != nil || p.RefreshRate != want || p.MonitorGUID[7]>>4 != 4 || p.MonitorGUID[8]>>6 != 2 || strings.TrimRight(string(p.DeviceName[:]), "\x00") != "LandRemote" || strings.TrimRight(string(p.SerialNumber[:]), "\x00") != "LR-SUPERSCR" {
			t.Fatal(p, err)
		}
	}
}
func TestWindowsGUIDLayout(t *testing.T) {
	const s = "e5bcc234-1e0c-418a-a0d4-ef8b7501414d"
	g, err := ParseGUID("{" + s + "}")
	if err != nil || g != ([16]byte{0x34, 0xc2, 0xbc, 0xe5, 0x0c, 0x1e, 0x8a, 0x41, 0xa0, 0xd4, 0xef, 0x8b, 0x75, 0x01, 0x41, 0x4d}) || FormatGUID(g) != s {
		t.Fatal(g, err)
	}
	for _, bad := range []string{s + "0", s[:35], strings.Replace(s, "a", "-", 1), strings.Replace(s, "8", "z", 1)} {
		if _, err := ParseGUID(bad); err == nil {
			t.Fatal(bad)
		}
	}
}

func TestSudoVDAStaleErrors(t *testing.T) {
	for _, n := range []syscall.Errno{2, 6, 22, 31, 233, 433, 995, 1167} {
		if !isStaleSudoVDAError(fmt.Errorf("ioctl: %w", n)) {
			t.Fatal(n)
		}
	}
	if isStaleSudoVDAError(nil) || isStaleSudoVDAError(syscall.Errno(5)) {
		t.Fatal("unexpected retry")
	}
}

func TestSudoVDARestart(t *testing.T) {
	for _, tc := range []string{"add", "ping", "available", "reopen offline", "retry offline", "access denied"} {
		t.Run(tc, func(t *testing.T) {
			var opens uintptr
			var closes []uintptr
			var controls []uint32
			var params sudoVDAAddParams
			var log []string
			stale := syscall.Errno(6)
			p := sudoVDADevice[uintptr]{
				open: func() (uintptr, error) {
					opens++
					if tc == "reopen offline" && opens == 2 {
						return 0, syscall.Errno(2)
					}
					return opens, nil
				},
				closeHandle: func(h uintptr) error { closes = append(closes, h); return nil },
				log:         func(s string) { log = append(log, s) },
				control: func(h uintptr, code uint32, in *byte, _ uintptr, out *byte, _ uintptr) error {
					controls = append(controls, code)
					if code == ioctlGetProtocolVersion {
						if tc == "available" && h == 1 && len(controls) > 1 {
							return stale
						}
						(*sudoVDAProtocolVersion)(unsafe.Pointer(out)).Minor = 2
						return nil
					}
					if code == ioctlSetRenderAdapter {
						return nil
					}
					if code == ioctlAddVirtualDisplay && in != bytePtr(&params) {
						t.Fatal("different add request on retry")
					}
					if tc == "access denied" {
						return syscall.Errno(5)
					}
					if h == 1 || tc == "retry offline" {
						return stale
					}
					return nil
				},
			}
			if !p.Available() {
				t.Fatal("initial probe failed")
			}
			var err error
			switch tc {
			case "add":
				_, err = p.add(t.Context(), VirtualDisplaySpec{RenderAdapter: &AdapterLUID{LowPart: 1}}, &params)
			case "available":
				if !p.Available() {
					t.Fatal("cached protocol probe failed to recover")
				}
			default:
				err = p.call(context.Background(), ioctlDriverPing, nil, 0, nil, 0)
			}
			probe := ioctlGetProtocolVersion
			want := []uint32{probe, ioctlDriverPing, probe, ioctlDriverPing}
			wantCloses := []uintptr{1}
			wantHandle, wantOpens := uintptr(2), uintptr(2)
			switch tc {
			case "add":
				want = []uint32{probe, ioctlSetRenderAdapter, ioctlAddVirtualDisplay, probe, ioctlSetRenderAdapter, ioctlAddVirtualDisplay}
			case "available":
				want = []uint32{probe, probe, probe}
			case "reopen offline":
				want = want[:2]
				wantHandle = 0
			case "retry offline":
				wantHandle = 0
				wantCloses = append(wantCloses, 2)
			case "access denied":
				want = want[:2]
				wantHandle, wantOpens = 1, 1
				wantCloses = nil
			}
			wantErr := tc == "access denied" || wantHandle == 0
			if (err != nil) != wantErr || opens != wantOpens || p.handle != wantHandle || !slices.Equal(controls, want) || !slices.Equal(closes, wantCloses) || (len(log) > 0) != (opens == 2) {
				t.Fatalf("err=%v handle=%d opens=%d closes=%v calls=%x log=%v", err, p.handle, opens, closes, controls, log)
			}
			if wantHandle == 0 && (!errors.Is(err, stale) || !p.Available() || p.handle != 3) {
				t.Fatal("later request did not recover", err, p.handle)
			}
			p.Close()
			if p.Available() {
				t.Fatal("closed provider reopened")
			}
		})
	}
}
