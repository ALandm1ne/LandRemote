package winclipboard

import (
	"context"
	"fmt"
	"io"
	"os"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// STATSTG for an unnamed, read-only stream.
type oleStat struct {
	name                        uintptr
	kind                        uint32
	size                        uint64
	modified, created, accessed windows.Filetime
	mode, locks                 uint32
	class                       windows.GUID
	state, reserved             uint32
}

var oleStreamTable [14]uintptr

func init() {
	cb := windows.NewCallback
	// LARGE_INTEGER and ULARGE_INTEGER are passed by value. NewCallback
	// accepts one machine word at a time on 32-bit Windows.
	var seek, setSize, copyTo, region uintptr
	if unsafe.Sizeof(uintptr(0)) == 8 {
		seek = cb((*oleObject).seek)
		setSize = cb(func(_, _ uintptr) windows.Handle { return windows.STG_E_ACCESSDENIED })
		copyTo = cb((*oleObject).copyTo)
		region = cb(func(_, _, _, _ uintptr) windows.Handle { return windows.STG_E_INVALIDFUNCTION })
	} else {
		seek = cb(func(o *oleObject, lo, hi, origin uint32, pos *uint64) windows.Handle {
			return o.seek(int64(hi)<<32|int64(lo), origin, pos)
		})
		setSize = cb(func(_, _, _ uintptr) windows.Handle { return windows.STG_E_ACCESSDENIED })
		copyTo = cb(func(o *oleObject, dst *oleDestination, lo, hi uint32, read, written *uint64) windows.Handle {
			return o.copyTo(dst, uint64(hi)<<32|uint64(lo), read, written)
		})
		region = cb(func(_, _, _, _, _, _ uintptr) windows.Handle { return windows.STG_E_INVALIDFUNCTION })
	}
	oleStreamTable = [14]uintptr{
		cb((*oleObject).query), cb((*oleObject).addRef), cb((*oleObject).release),
		cb((*oleObject).read),
		cb(func(_, _, _ uintptr, n *uint32) windows.Handle {
			if n != nil {
				*n = 0
			}
			return windows.STG_E_ACCESSDENIED
		}),
		seek, setSize, copyTo,
		cb(func(_, _ uintptr) windows.Handle { return windows.S_OK }),               // Commit
		cb(func(_ uintptr) windows.Handle { return windows.STG_E_INVALIDFUNCTION }), // Revert
		region, region,
		cb((*oleObject).stat), cb((*oleObject).clone),
	}
}

// Explorer may block the STA in IStream::Read. During a network wait its
// WM_CLIPBOARDUPDATE cannot run, so recheck the owner from another thread.
// A cache hit stops the timer before any goroutine is started.
func (s *oleState) watchRead() func() {
	stop, done := make(chan struct{}), make(chan struct{})
	const interval = 50 * time.Millisecond
	timer := time.AfterFunc(interval, func() {
		defer close(done)
		tick := time.NewTicker(interval)
		defer tick.Stop()
		for {
			if !s.current() {
				s.manager.RevokeRemote(s.id)
				return
			}
			select {
			case <-stop:
				return
			case <-tick.C:
			}
		}
	})
	return func() {
		if !timer.Stop() {
			close(stop)
			<-done
		}
	}
}

func (s *oleState) reverted(phase string) windows.Handle {
	if !s.manager.reportedLoss.Swap(true) {
		fmt.Fprintf(os.Stderr, "clipboard file revoked phase=%s fileIndex=%d\n", phase, s.stream.index)
	}
	return windows.STG_E_REVERTED
}

func (o *oleObject) read(p *byte, size uint32, read *uint32) windows.Handle {
	if read != nil {
		*read = 0
	}
	if p == nil && size != 0 || int(size) < 0 {
		return windows.STG_E_INVALIDPOINTER
	}
	s := o.state()
	if !s.current() {
		return s.reverted("before_read")
	}
	buf := unsafe.Slice(p, size)
	stop := s.watchRead()
	n, err := s.stream.Read(buf)
	stop()
	if !s.current() {
		clear(buf[:n])
		return s.reverted("after_read")
	}
	if err != nil && err != io.EOF {
		clear(buf[:n])
		return windows.STG_E_READFAULT
	}
	if read != nil {
		*read = uint32(n)
	}
	if n < len(buf) {
		return windows.S_FALSE
	}
	return windows.S_OK
}

func (o *oleObject) seek(offset int64, origin uint32, pos *uint64) windows.Handle {
	s := o.state()
	if !s.current() {
		return windows.STG_E_REVERTED
	}
	n, err := s.stream.Seek(offset, int(origin))
	if err != nil {
		return windows.STG_E_SEEKERROR
	}
	if pos != nil {
		*pos = uint64(n)
	}
	return windows.S_OK
}

func (o *oleObject) stat(out *oleStat, _ uint32) windows.Handle {
	if out == nil {
		return windows.E_POINTER
	}
	*out = oleStat{}
	s := o.state()
	if !s.current() {
		return windows.STG_E_REVERTED
	}
	*out = oleStat{kind: 2, size: uint64(s.stream.Size())} // STGTY_STREAM
	return windows.S_OK
}

func (o *oleObject) clone(out **oleObject) windows.Handle {
	if out == nil {
		return windows.E_POINTER
	}
	*out = nil
	s := o.state()
	if !s.current() {
		return windows.STG_E_REVERTED
	}
	pos, err := s.stream.Seek(0, io.SeekCurrent)
	if err != nil {
		return windows.STG_E_REVERTED
	}
	clone, err := s.manager.Open(context.Background(), s.id, s.stream.index)
	if err != nil {
		return windows.STG_E_ACCESSDENIED
	}
	if _, err = clone.Seek(pos, io.SeekStart); err != nil {
		_ = clone.Close()
		return windows.STG_E_REVERTED
	}
	*out = s.object(clone)
	return windows.S_OK
}

// IStream::CopyTo writes into the paste destination supplied by the local
// shell. Bound temporary memory and check the lease around every read.
type oleDestination struct{ table *[5]uintptr }

func (o *oleObject) copyTo(dst *oleDestination, count uint64, read, written *uint64) windows.Handle {
	if read != nil {
		*read = 0
	}
	if written != nil {
		*written = 0
	}
	if dst == nil || dst.table == nil || dst.table[4] == 0 {
		return windows.E_POINTER
	}
	buf := make([]byte, 64<<10)
	for count != 0 {
		var n uint32
		hr := o.read(&buf[0], uint32(min(count, uint64(len(buf)))), &n)
		if n != 0 {
			if read != nil {
				*read += uint64(n)
			}
			var put uint32
			status, _, _ := syscall.SyscallN(dst.table[4], uintptr(unsafe.Pointer(dst)),
				uintptr(unsafe.Pointer(&buf[0])), uintptr(n), uintptr(unsafe.Pointer(&put)))
			if written != nil {
				*written += uint64(put)
			}
			if int32(status) < 0 {
				return windows.Handle(uint32(status))
			}
			if put != n {
				return windows.STG_E_WRITEFAULT
			}
			count -= uint64(n)
		}
		if hr != windows.S_OK {
			return hr
		}
	}
	return windows.S_OK
}
