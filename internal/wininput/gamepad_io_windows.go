package wininput

import (
	"encoding/binary"
	"errors"
	"runtime"
	"sync/atomic"

	"golang.org/x/sys/windows"
)

type vigemFile struct {
	file      windows.Handle
	stop      windows.Handle
	cancelled atomic.Bool
	done      chan struct{}
	write     *vigemRequest
}

// Keep OS-owned data on the heap, independent of movable goroutine stacks.
type vigemRequest struct {
	ov  windows.Overlapped
	buf [20]byte
}

func newViGEmRequest() (*vigemRequest, error) {
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return nil, err
	}
	return &vigemRequest{ov: windows.Overlapped{HEvent: event}}, nil
}

// Once the kernel fails to acknowledge cancellation, deny further opens in
// this owner. A stalled operation retains its buffer and event in isolation.
// Recovery requires retiring the owner and independently checking the target.
var vigemQuarantined atomic.Bool

func (r *vigemRequest) cancel(file windows.Handle) bool {
	windows.CancelIoEx(file, &r.ov)
	if code, err := windows.WaitForSingleObject(r.ov.HEvent, 40); err == nil && code == windows.WAIT_OBJECT_0 {
		return true
	}
	vigemQuarantined.Store(true)
	go func() {
		windows.WaitForSingleObject(r.ov.HEvent, windows.INFINITE)
		windows.CloseHandle(r.ov.HEvent)
		runtime.KeepAlive(r)
	}()
	return false
}

func openViGEm(path string) (vigemBus, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OVERLAPPED, 0)
	if err != nil {
		return nil, err
	}
	request, err := newViGEmRequest()
	if err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	return &vigemFile{file: h, write: request}, nil
}

func (f *vigemFile) close() error {
	var err error
	if f.write != nil {
		err = windows.CloseHandle(f.write.ov.HEvent)
	}
	if vigemQuarantined.Load() {
		err = windows.ERROR_TIMEOUT
	}
	return errors.Join(err, windows.CloseHandle(f.file))
}

// Keep the operation and buffers alive until the kernel acknowledges
// completion, including cancellation. CancelIoEx alone is not a completion.
func (f *vigemFile) command(code uint32, data []byte) error {
	if f.write == nil { // fresh storage for cleanup after a timed-out call
		request, err := newViGEmRequest()
		if err != nil {
			return err
		}
		f.write = request
	}
	ov := &f.write.ov
	*ov = windows.Overlapped{HEvent: ov.HEvent}
	buf := f.write.buf[:len(data)]
	copy(buf, data)
	var n uint32
	var out *byte
	var outLength uint32
	if code == vigemIndex {
		out, outLength = &buf[0], uint32(len(buf))
	}
	err := windows.DeviceIoControl(f.file, code, &buf[0], uint32(len(buf)), out, outLength, &n, ov)
	if err == windows.ERROR_IO_PENDING {
		timeout := uint32(40)
		if code == vigemReady {
			timeout = 2000
		}
		status, waitErr := windows.WaitForSingleObject(ov.HEvent, timeout)
		if waitErr != nil || status != windows.WAIT_OBJECT_0 {
			if !f.write.cancel(f.file) {
				f.write = nil
			}
			return windows.ERROR_TIMEOUT
		}
		err = windows.GetOverlappedResult(f.file, ov, &n, false)
	}
	if err == nil && out != nil {
		if n != outLength {
			return windows.ERROR_INVALID_DATA
		}
		copy(data, buf)
	}
	return err
}

// A single pending read per target. A separate stop event covers the race
// between draining one notification and issuing the next. This worker only
// publishes to the one-element mailbox, never entering the session or target.
func (f *vigemFile) listen(serial uint32, output *atomic.Uint64) error {
	request, err := newViGEmRequest()
	if err != nil {
		return err
	}
	event := request.ov.HEvent
	f.stop, err = windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		windows.CloseHandle(event)
		return err
	}
	f.done = make(chan struct{})
	go func() {
		defer close(f.done)
		defer func() {
			if request != nil {
				windows.CloseHandle(event)
			}
		}()
		defer output.Store(vigemFeedbackFailed)
		events := []windows.Handle{f.stop, event}
		for seq := uint64(1); seq < (1<<48)-1; seq++ {
			if f.cancelled.Load() {
				return
			}
			buf := request.buf[:12]
			clear(buf)
			buf[0] = 12
			binary.LittleEndian.PutUint32(buf[4:], serial)
			ov := &request.ov
			*ov = windows.Overlapped{HEvent: event}
			var n uint32
			err := windows.DeviceIoControl(f.file, vigemNotify, &buf[0], 12, &buf[0], 12, &n, ov)
			if err == windows.ERROR_IO_PENDING {
				code, waitErr := windows.WaitForMultipleObjects(events, false, 100)
				for waitErr == nil && code == uint32(windows.WAIT_TIMEOUT) && !f.cancelled.Load() {
					code, waitErr = windows.WaitForMultipleObjects(events, false, 100)
				}
				if waitErr != nil || code != windows.WAIT_OBJECT_0+1 {
					if !request.cancel(f.file) {
						request = nil
					}
					return
				}
				err = windows.GetOverlappedResult(f.file, ov, &n, false)
			}
			if err != nil || n != 12 || binary.LittleEndian.Uint32(buf[:]) != 12 ||
				binary.LittleEndian.Uint32(buf[4:]) != serial {
				return
			}
			output.Store(seq<<16 | uint64(buf[8])<<8 | uint64(buf[9]))
		}
	}()
	return nil
}

func (f *vigemFile) cancel() error {
	if f.done == nil {
		return nil
	}
	f.cancelled.Store(true)
	err := windows.SetEvent(f.stop)
	<-f.done
	return errors.Join(err, windows.CloseHandle(f.stop))
}
