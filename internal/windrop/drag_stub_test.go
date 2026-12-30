//go:build !windows || !amd64 || !cgo

package windrop

import "testing"

func TestUnavailableDriver(t *testing.T) {
	d := NewDriver()
	if NativeAvailable || d.Prepare(t.Context(), request(t)) != ErrUnsupported {
		t.Fatal("reported native support")
	}
	if _, err := d.Begin(t.Context(), 1); err != ErrUnsupported {
		t.Fatal(err)
	}
	d.Cancel(1, 0)
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
}
