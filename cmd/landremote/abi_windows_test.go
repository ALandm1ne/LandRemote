package main

import (
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// Freeze the Windows amd64 ABI even on builders without C headers. With
// ZIG or MINGW_CC configured, compare the actual Go layout to the selected
// compiler's headers without linking or executing a probe binary.
func TestWindowsNetABI(t *testing.T) {
	if runtime.GOARCH != "amd64" {
		t.Skip("Windows ABI baseline is for amd64")
	}
	var c strings.Builder
	c.WriteString("#include <stddef.h>\n#include <winsock2.h>\n#include <ws2tcpip.h>\n#include <netioapi.h>\n")
	check := func(expr string, got, want uintptr) {
		if got != want {
			t.Errorf("%s = %d, want %d", expr, got, want)
		}
		fmt.Fprintf(&c, "_Static_assert(%s == %d, %q);\n", expr, got, expr)
	}
	for _, layout := range []struct {
		cName   string
		typ     reflect.Type
		size    uintptr
		offsets []uintptr
	}{
		{"SOCKADDR_INET", reflect.TypeFor[windows.RawSockaddrInet](), 28, []uintptr{0, 2, 4}},
		{"IP_ADDRESS_PREFIX", reflect.TypeFor[windows.IpAddressPrefix](), 32, []uintptr{0, 28}},
		{"MIB_IPFORWARD_ROW2", reflect.TypeFor[windows.MibIpForwardRow2](), 104, []uintptr{0, 8, 12, 44, 72, 76, 80, 84, 88, 92, 93, 94, 95, 96, 100}},
	} {
		check("sizeof("+layout.cName+")", layout.typ.Size(), layout.size)
		if layout.typ.NumField() != len(layout.offsets) {
			t.Fatalf("%s fields changed", layout.cName)
		}
		for i, want := range layout.offsets {
			field := layout.typ.Field(i)
			name := field.Name
			if layout.cName == "SOCKADDR_INET" {
				name = []string{"si_family", "Ipv4.sin_port", "Ipv4.sin_addr"}[i]
			}
			check(fmt.Sprintf("offsetof(%s, %s)", layout.cName, name), field.Offset, want)
		}
	}
	for _, env := range []string{"ZIG", "MINGW_CC"} {
		compiler := os.Getenv(env)
		if compiler == "" {
			continue
		}
		t.Run(env, func(t *testing.T) {
			args := []string{"-c", "-std=c11", "-o", "layout.o", "layout.c"}
			if env == "ZIG" {
				args = append([]string{"cc"}, args...)
			}
			cmd := exec.CommandContext(t.Context(), compiler, args...)
			cmd.Dir = t.TempDir()
			if err := os.WriteFile(cmd.Dir+"\\layout.c", []byte(c.String()), 0600); err != nil {
				t.Fatal(err)
			}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("ABI header check: %v\n%s", err, out)
			}
		})
	}
}
