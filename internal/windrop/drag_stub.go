//go:build !windows || !amd64 || !cgo

package windrop

// The protocol and directory routes stay usable without an OLE agent.
const NativeAvailable = false

var platformBind func(PrepareRequest) (target, error)
