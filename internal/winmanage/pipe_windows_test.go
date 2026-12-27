package winmanage

import (
	"context"
	"errors"
	"io"
	"runtime"
	"testing"
	"time"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
	"landremote/internal/manageipc"
)

// This disposable same-process pipe cannot set O:SY. Its ACL grants only the
// test account access. Production descriptors are parsed independently.
func testSD(t *testing.T) string {
	t.Helper()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	return "D:P(D;;GA;;;NU)(A;;GA;;;" + user.User.Sid.String() + ")"
}

func testName(t *testing.T, ch manageipc.Channel) string {
	t.Helper()
	e := Endpoint{Channel: ch, InstallationID: manageipc.NewID()}
	name, err := e.Name()
	if err != nil {
		t.Fatal(err)
	}
	return name
}

func pair(t *testing.T) (windows.Handle, stream, windows.Handle, stream) {
	t.Helper()
	name := testName(t, manageipc.Control)
	sd := testSD(t)
	h, err := createPipe(name, sd, true)
	if err != nil {
		t.Fatal(err)
	}
	if extra, err := createPipe(name, sd, true); err == nil {
		windows.CloseHandle(extra)
		t.Fatal("first-instance collision succeeded")
	}
	ctx, cancel := context.WithTimeout(t.Context(), HandshakeTimeout)
	defer cancel()
	c, client, err := openClient(ctx, name)
	if err != nil {
		windows.CloseHandle(h)
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err = connect(ctx, h); err != nil {
		windows.CloseHandle(h)
		t.Fatal(err)
	}
	f, err := winio.NewOpenFile(h)
	if err != nil {
		windows.CloseHandle(h)
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return h, f.(stream), client, c
}

func TestPipeIdentity(t *testing.T) {
	if ClientAccess != 0x12008B || ClientAccess&windows.FILE_APPEND_DATA != 0 {
		t.Fatal("unexpected client access")
	}
	logon := "S-1-5-5-42-123"
	for _, ch := range []manageipc.Channel{manageipc.Control, manageipc.Emergency, manageipc.Admin, manageipc.Worker, manageipc.View, manageipc.Maint} {
		e := Endpoint{Channel: ch, InstallationID: manageipc.NewID()}
		id := e.InstallationID
		if ch == manageipc.Worker || ch == manageipc.View {
			e.InstanceID = manageipc.NewID()
			id = e.InstanceID
		}
		name, err := e.Name()
		if err != nil || name != "\\\\.\\pipe\\LandRemote-"+string(ch)+"-"+id {
			t.Fatalf("name %q %v", name, err)
		}
		sd, err := PipeSDDL(ch, logon)
		if err != nil {
			t.Fatal(ch, err)
		}
		want := "O:SYD:P(D;;GA;;;NU)(A;;GA;;;SY)(A;;0x12008B;;;" + logon + ")S:(ML;;NW;;;ME)"
		if ch == manageipc.Admin || ch == manageipc.Maint {
			want = "O:SYD:P(D;;GA;;;NU)(A;;GA;;;SY)(A;;0x12008B;;;BA)S:(ML;;NW;;;HI)"
		}
		if ch == manageipc.Worker {
			want = "O:SYD:P(A;;GA;;;SY)"
		}
		if sd != want {
			t.Fatalf("%s SDDL %q", ch, sd)
		}
		if _, err = windows.SecurityDescriptorFromString(sd); err != nil {
			t.Fatal(err)
		}
	}
	for _, bad := range []string{"", "S-1-1-0", "BA", "S-1-5-5-42-123)(A;;GA;;;WD", "S-1-5-5-42-123\x00"} {
		if _, err := PipeSDDL(manageipc.Control, bad); err == nil {
			t.Fatalf("accepted logon %q", bad)
		}
	}
	if _, err := (Endpoint{Channel: manageipc.Control, InstallationID: "..\\other"}).Name(); err == nil {
		t.Fatal("invalid name accepted")
	}

	h, s, client, c := pair(t)
	now := time.Now().Add(HandshakeTimeout)
	_ = s.SetReadDeadline(now)
	_ = c.SetWriteDeadline(now)
	serverPin, err := pinPeer(client, true)
	if err != nil {
		t.Fatal("server pin", err)
	}
	defer serverPin.close()
	clientPin, err := pinPeer(h, false)
	if err != nil {
		t.Fatal("client pin", err)
	}
	defer clientPin.close()
	f := clientPin.facts
	if f != serverPin.facts || f.PID != windows.GetCurrentProcessId() || f.ProcessCreated == 0 ||
		f.AuthID == 0 || f.UserSID == "" || f.IntegrityRID == 0 {
		t.Fatal("invalid pinned identity")
	}
	if clientPin.name == "" || clientPin.name != serverPin.name {
		t.Fatal("process image mismatch")
	}
	hello := manageipc.NewHello(manageipc.Control, manageipc.NewID(), "")
	if err = manageipc.WriteHello(c, hello); err != nil {
		t.Fatal(err)
	}
	if got, err := manageipc.ReadHello(s); err != nil || got != hello {
		t.Fatal("HELLO", err)
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	facts, err := identify(h)
	if err != nil {
		t.Fatal("identification", err)
	}
	if !clientPin.sameToken(facts) {
		t.Fatal("primary token and Identification token disagree")
	}
	var token windows.Token
	if err = windows.OpenThreadToken(windows.CurrentThread(), windows.TOKEN_QUERY, true, &token); err != windows.ERROR_NO_TOKEN {
		if err == nil {
			token.Close()
		}
		t.Fatal("impersonation leaked", err)
	}
	img := testImage(t, clientPin.name)
	if !img.matches(clientPin.name) {
		t.Fatal("test image not identified")
	}
	img.FileIndex++
	if img.matches(clientPin.name) {
		t.Fatal("replacement file accepted")
	}
	facts.AuthID++
	if clientPin.sameToken(facts) {
		t.Fatal("effective LUID mismatch accepted")
	}
	// A short-lived responder can close while a buffered reply is consumed.
	if _, err := s.Write([]byte("ok")); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(c, make([]byte, 2)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pipePeer(client, true); err != nil {
		t.Fatal("post-reply identity", err)
	}
}

func testImage(t *testing.T, name string) Image {
	t.Helper()
	path, err := windows.UTF16PtrFromString(name)
	if err != nil {
		t.Fatal(err)
	}
	file, err := windows.CreateFile(path, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(file)
	var info windows.ByHandleFileInformation
	if err = windows.GetFileInformationByHandle(file, &info); err != nil {
		t.Fatal(err)
	}
	return Image{name, info.VolumeSerialNumber, uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow)}
}

func TestPipeCancelAndDisconnect(t *testing.T) {
	for _, write := range []bool{false, true} {
		_, s, _, c := pair(t)
		ctx, cancel := context.WithCancel(t.Context())
		stop := interrupt(ctx, s)
		done := make(chan error, 1)
		go func() {
			var err error
			if write {
				_, err = s.Write(make([]byte, 1<<20))
			} else {
				_, err = io.ReadFull(s, make([]byte, 1))
			}
			done <- err
		}()
		if write {
			c.Close()
		} else {
			cancel()
		}
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("unexpected transfer")
			}
		case <-time.After(HandshakeTimeout):
			t.Fatal("I/O did not join")
		}
		cancel()
		stop()
	}
	// Canceling a pending accept joins its OVERLAPPED before handle close.
	h, err := createPipe(testName(t, manageipc.Emergency), testSD(t), true)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err = connect(ctx, h); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}

func TestPipeCompletionAndCancellation(t *testing.T) {
	for range 8 {
		_, s, _, c := pair(t)
		ctx, cancel := context.WithCancel(t.Context())
		stop := interrupt(ctx, s)
		read := make(chan error, 1)
		go func() {
			var b [1]byte
			_, err := io.ReadFull(s, b[:])
			if err == nil && b[0] != 42 {
				err = errors.New("corrupt completion")
			}
			read <- err
		}()
		sent := make(chan error, 1)
		go func() { _, err := c.Write([]byte{42}); sent <- err }()
		cancel()
		stop()
		select {
		case err := <-read:
			if err != nil && !errors.Is(err, winio.ErrTimeout) {
				t.Fatal(err)
			}
		case <-time.After(HandshakeTimeout):
			t.Fatal("completion race left pending read")
		}
		if err := <-sent; err != nil {
			t.Fatal(err)
		}
	}
}
