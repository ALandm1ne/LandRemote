package main

import (
	"net/netip"
	"os"
	"syscall"
	"testing"
)

func TestDarwinBinding(t *testing.T) {
	target, err := netip.ParseAddr(os.Getenv("LANDREMOTE_TEST_LAN_IP"))
	if err != nil {
		t.Skip()
	}
	ls, err := inventory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	l, err := routeTo(target, ls)
	if err != nil || !l.current() || !l.neighbor(target) {
		t.Fatal("route rejected", err)
	}
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	f := os.NewFile(uintptr(fd), "test")
	defer f.Close()
	raw, err := f.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	if err = l.bind("tcp4", "", raw); err != nil {
		t.Fatal(err)
	}
	if idx, e := syscall.GetsockoptInt(fd, syscall.IPPROTO_IP, syscall.IP_BOUND_IF); e != nil || idx != l.index {
		t.Fatal(idx, e)
	}
	t.Log("current", l.name, l.local, "socket binding verified")
}
