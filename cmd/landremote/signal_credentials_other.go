//go:build !windows

package main

// Non-Windows development builds rely on the private directory and 0600 file.
func protectSignalSecret(raw []byte, decrypt bool) ([]byte, error) {
	return append([]byte(nil), raw...), nil
}

func protectMachineSignalSecret(raw []byte) ([]byte, error) {
	return protectSignalSecret(raw, false)
}
