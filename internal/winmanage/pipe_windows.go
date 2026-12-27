package winmanage

import (
	"context"
	"io"
	"net"
	"runtime"
	"time"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
	"landremote/internal/manageipc"
)

const (
	ClientAccess     = windows.FILE_GENERIC_READ | windows.FILE_WRITE_DATA
	HandshakeTimeout = 2500 * time.Millisecond
	interactiveSD    = "O:SYD:P(D;;GA;;;NU)(A;;GA;;;SY)(A;;0x12008B;;;"
	administratorSD  = "O:SYD:P(D;;GA;;;NU)(A;;GA;;;SY)(A;;0x12008B;;;BA)S:(ML;;NW;;;HI)"
	systemSD         = "O:SYD:P(A;;GA;;;SY)"
)

// Endpoint IDs are opaque. Only worker and view have a name independent
// of the installation, and still bind the installation in HELLO.
type Endpoint struct {
	Channel        manageipc.Channel
	InstallationID string
	InstanceID     string // Worker instance or approved route
}

func (e Endpoint) Name() (string, error) {
	if !manageipc.ValidID(e.InstallationID) {
		return "", ErrIdentity
	}
	id := e.InstallationID
	switch e.Channel {
	case manageipc.Control, manageipc.Emergency, manageipc.Admin, manageipc.Maint:
		if e.InstanceID != "" {
			return "", ErrIdentity
		}
	case manageipc.Worker, manageipc.View:
		if !manageipc.ValidID(e.InstanceID) {
			return "", ErrIdentity
		}
		id = e.InstanceID
	default:
		return "", ErrIdentity
	}
	return "\\\\.\\pipe\\LandRemote-" + string(e.Channel) + "-" + id, nil
}

// The access mask and mandatory label are for named pipes only.
func PipeSDDL(channel manageipc.Channel, logonSID string) (string, error) {
	switch channel {
	case manageipc.Control, manageipc.Emergency, manageipc.View:
		sid, err := windows.StringToSid(logonSID)
		if err != nil || sid.String() != logonSID || !sid.IsWellKnown(windows.WinLogonIdsSid) {
			return "", ErrIdentity
		}
		return interactiveSD + logonSID + ")S:(ML;;NW;;;ME)", nil
	case manageipc.Admin, manageipc.Maint:
		return administratorSD, nil
	case manageipc.Worker:
		return systemSD, nil
	default:
		return "", ErrIdentity
	}
}

func createPipe(name, sddl string, first bool) (windows.Handle, error) {
	path, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, err
	}
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return 0, err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	flags := uint32(windows.PIPE_ACCESS_DUPLEX | windows.FILE_FLAG_OVERLAPPED)
	if first {
		flags |= windows.FILE_FLAG_FIRST_PIPE_INSTANCE
	}
	// A listener is replaced while the previous handle still owns the name.
	// The server's fixed pool, not the OS instance ceiling, bounds capacity.
	return windows.CreateNamedPipe(path, flags, windows.PIPE_REJECT_REMOTE_CLIENTS|windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT, windows.PIPE_UNLIMITED_INSTANCES, 4096, 4096, 0, &sa)
}

// onCancel returns a join function. Before replacing an operation's deadline
// or releasing a native object, join even a cancellation already in progress.
func onCancel(ctx context.Context, cancel func()) func() {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { defer close(done); cancel() })
	return func() {
		if !stop() {
			<-done
		}
	}
}

func connect(ctx context.Context, h windows.Handle) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(event)
	ov := &windows.Overlapped{HEvent: event}
	switch err = windows.ConnectNamedPipe(h, ov); err {
	case nil, windows.ERROR_PIPE_CONNECTED:
		return ctx.Err()
	case windows.ERROR_IO_PENDING:
		join := onCancel(ctx, func() { _ = windows.CancelIoEx(h, ov) })
		var n uint32
		err = windows.GetOverlappedResult(h, ov, &n, true)
		join()
		runtime.KeepAlive(ov)
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return err
}

type stream interface {
	io.ReadWriteCloser
	SetReadDeadline(time.Time) error
	SetWriteDeadline(time.Time) error
}

// winio's pending operations wait for IOCP completion after CancelIoEx.
// Each stream has a single reader and a serialized writer.
func interrupt(ctx context.Context, s stream) func() {
	return onCancel(ctx, func() {
		now := time.Now()
		_ = s.SetReadDeadline(now)
		_ = s.SetWriteDeadline(now)
	})
}

func openClient(ctx context.Context, name string) (net.Conn, windows.Handle, error) {
	c, err := winio.DialPipeAccessImpLevel(ctx, name, ClientAccess, winio.PipeImpLevelIdentification)
	if err != nil {
		return nil, 0, err
	}
	fd, ok := c.(interface{ Fd() uintptr })
	if !ok {
		_ = c.Close()
		return nil, 0, ErrIdentity
	}
	return c, windows.Handle(fd.Fd()), nil
}
