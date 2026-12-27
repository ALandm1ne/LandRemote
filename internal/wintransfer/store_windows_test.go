//go:build windows

package wintransfer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"landremote/internal/transfer"
)

type terminalStore struct {
	Store
	partial *temp
}

func (s *terminalStore) Create(dir string, f transfer.OfferFile) (*transfer.Incoming, error) {
	v, err := s.createTemp(dir, f)
	if err != nil {
		return nil, err
	}
	s.partial = v
	return transfer.NewIncoming(v, f.Size), nil
}

type terminalTransport func([]byte) error

func (send terminalTransport) Send(b []byte) error           { return send(b) }
func (terminalTransport) BufferedAmount() uint64             { return 0 }
func (terminalTransport) OnBufferedAmountLow(uint64, func()) {}

func TestTerminalAbortReleasesPins(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		deleteFailures              int
		refuse, fileError, pinError bool
		ordinaryDisconnect          bool
	}{
		{name: "success"},
		{name: "first failure", deleteFailures: 1},
		{name: "persistent failure", deleteFailures: 2},
		{name: "refused user context", refuse: true},
		{name: "file close", fileError: true},
		{name: "combined", deleteFailures: 2, fileError: true, pinError: true},
		{name: "ordinary disconnect remains retryable", deleteFailures: 1, ordinaryDisconnect: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "receive")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			u, err := NewUserContext()
			if err != nil {
				t.Fatal(err)
			}
			defer u.Close()
			store := &terminalStore{Store: Store{u}}
			// Drop the connection after a real first chunk, including the
			// sender's attempted cancellation. No next offer can retry cleanup.
			var receiver *transfer.Receiver
			sender := transfer.NewSender(terminalTransport(func(b []byte) error {
				k, _, err := transfer.Inspect(b)
				if err != nil || k == transfer.Cancelled {
					return err
				}
				if err := receiver.Handle(b); err != nil {
					return err
				}
				if k == transfer.Data {
					return io.ErrClosedPipe
				}
				return nil
			}))
			receiver = transfer.NewReceiver(terminalTransport(sender.Handle), store, func(transfer.Offer) error { return nil })
			data := make([]byte, transfer.ChunkPayloadSize+1)
			o := transfer.Offer{TransferID: 1, TargetKind: transfer.Explicit, DestDir: dir,
				Files: []transfer.OfferFile{{FileID: 1, Name: "final.txt", Size: int64(len(data))}}}
			err = sender.Send(t.Context(), o, func(context.Context, transfer.OfferFile) (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(data)), nil
			})
			if !errors.Is(err, io.ErrClosedPipe) || receiver.Snapshot().BytesTransferred != transfer.ChunkPayloadSize {
				t.Fatal("partial receive", err)
			}
			v := store.partial
			defer func() {
				if v.file != nil {
					_ = v.close()
				}
			}()
			pins := slices.Clone(v.dir)
			slices.Reverse(pins)
			file := v.file
			dispositionErr := errors.New("injected disposition failure")
			closeErr := errors.New("injected file close failure")
			pinErr := errors.New("injected pin close failure")
			var attempts, fileCloses int
			var closed directory
			v.dispose = func(h windows.Handle) error {
				if h != windows.Handle(file.Fd()) {
					t.Fatal("disposition did not use the original file")
				}
				attempts++
				if attempts <= tc.deleteFailures {
					return dispositionErr
				}
				return markForDeletion(h)
			}
			v.closeFile = func(f *os.File) error {
				fileCloses++
				if f != file || v.file != nil || v.dir != nil {
					t.Fatal("file and pins must be detached first")
				}
				if err := f.Close(); err != nil {
					t.Fatal(err)
				}
				if tc.fileError {
					return closeErr
				}
				return nil
			}
			v.closePin = func(h windows.Handle) error {
				if fileCloses != 1 {
					t.Fatal("file was not closed before pins")
				}
				closed = append(closed, h)
				if err := windows.CloseHandle(h); err != nil {
					t.Fatal(err)
				}
				if tc.pinError && len(closed) == 1 {
					return pinErr
				}
				return nil
			}
			if tc.refuse {
				if err := u.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if tc.ordinaryDisconnect {
				err = receiver.Disconnect()
				if !errors.Is(err, dispositionErr) || fileCloses != 0 || len(closed) != 0 || v.file != file {
					t.Fatal("ordinary disconnect lost retry ownership", err)
				}
				if retry := receiver.Disconnect(); retry != nil {
					t.Fatal("ordinary disconnect retry", retry)
				}
			} else {
				err = receiver.TerminalDisconnect()
			}
			if retry := errors.Join(receiver.TerminalDisconnect(), v.TerminalAbort()); retry != nil {
				t.Fatal("repeated cleanup", retry)
			}
			if fileCloses != 1 || len(pins) == 0 || !slices.Equal(pins, closed) {
				t.Fatalf("file closes=%d, expected pins=%v closed=%v", fileCloses, pins, closed)
			}
			wantAttempts := min(2, tc.deleteFailures+1)
			if tc.refuse {
				wantAttempts = 0
			}
			left := tc.refuse || tc.deleteFailures == 2
			if errors.Is(err, transfer.ErrTempUnremoved) != left || errors.Is(err, transfer.ErrTempClose) != (tc.fileError || tc.pinError) {
				t.Fatalf("incorrect cleanup error category: %v", err)
			}
			if attempts != wantAttempts || (err != nil) != (left || tc.deleteFailures > 0 || tc.fileError || tc.pinError) ||
				errors.Is(err, dispositionErr) != (tc.deleteFailures > 0) || errors.Is(err, closeErr) != tc.fileError || errors.Is(err, pinErr) != tc.pinError {
				t.Fatalf("attempts=%d error=%v", attempts, err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil || (!left && len(entries) != 0) || (left && (len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), ".landremote-part-"))) {
				t.Fatalf("unexpected publication or cleanup: %v %v", entries, err)
			}
			if err := os.Rename(dir, dir+"-moved"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestStoreCommitAbort(t *testing.T) {
	dir := t.TempDir()
	ctx, e := NewUserContext()
	if e != nil {
		t.Fatal(e)
	}
	defer ctx.Close()
	s := Store{ctx}
	o := transfer.Offer{TransferID: 1, TargetKind: transfer.Explicit, DestDir: dir}
	if d, e := s.Resolve(o); e != nil || d != dir {
		t.Fatalf("resolve %q: %v", d, e)
	}
	data := []byte("content")
	f := transfer.OfferFile{FileID: 1, Name: "file.txt", Size: int64(len(data))}
	for _, want := range []string{"file.txt", "file (1).txt"} {
		v, e := s.Create(dir, f)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = v.Write(data); e != nil {
			t.Fatal(e)
		}
		name, e := v.Commit(f.Size, sha256.Sum256(data))
		if e != nil || name != want {
			t.Fatalf("commit %q: %v", name, e)
		}
		b, e := os.ReadFile(filepath.Join(dir, name))
		if e != nil || string(b) != string(data) {
			t.Fatal(e, string(b))
		}
	}
	for _, abort := range []bool{false, true} {
		v, e := s.Create(dir, f)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = v.Write(data); e != nil {
			t.Fatal(e)
		}
		if abort {
			if e := v.Abort(); e != nil {
				t.Fatal(e)
			}
		} else if _, e := v.Commit(f.Size, [32]byte{}); e == nil {
			t.Fatal("accepted hash mismatch")
		}
	}
	entries, e := os.ReadDir(dir)
	if e != nil || len(entries) != 2 {
		t.Fatal(entries, e)
	}
}

func TestPathValidation(t *testing.T) {
	d := t.TempDir()
	p := filepath.Join(d, "plain")
	if e := os.WriteFile(p, nil, 0600); e != nil {
		t.Fatal(e)
	}
	for _, p := range []string{"relative", "C:downloads", `\\server\share`, `\\?\C:\Windows`, `\\.\C:\Windows`, p, filepath.Join(d, "missing"), d + `\..\elsewhere`} {
		if CheckNoReparsePointEscape(p) == nil {
			t.Errorf("accepted %q", p)
		}
	}
}

func TestJunction(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	link := filepath.Join(base, "redirect")
	if e := makeJunction(link, outside); e != nil {
		t.Fatal(e)
	}
	if e := CheckNoReparsePointEscape(link); e == nil {
		t.Fatal("accepted directory junction")
	}
	if e := os.Mkdir(filepath.Join(outside, "sub"), 0700); e != nil {
		t.Fatal(e)
	}
	if e := CheckNoReparsePointEscape(filepath.Join(link, "sub")); e == nil {
		t.Fatal("followed an intermediate junction")
	}
}

func TestPinnedDestination(t *testing.T) {
	d := filepath.Join(t.TempDir(), "destination")
	if err := os.Mkdir(d, 0700); err != nil {
		t.Fatal(err)
	}
	ctx, e := NewUserContext()
	if e != nil {
		t.Fatal(e)
	}
	defer ctx.Close()
	s := Store{ctx}
	f, e := s.Create(d, transfer.OfferFile{Name: "x"})
	if e != nil {
		t.Fatal(e)
	}
	defer f.Abort()
	if e := os.Rename(d, d+"-moved"); e == nil {
		os.Rename(d+"-moved", d)
		t.Fatal("destination was movable while receiving")
	}
}

func makeJunction(link, target string) error {
	// Set a mount-point reparse buffer directly to avoid invoking a shell.
	if e := os.Mkdir(link, 0700); e != nil {
		return e
	}
	p, e := windows.UTF16PtrFromString(link)
	if e != nil {
		return e
	}
	h, e := windows.CreateFile(p, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if e != nil {
		return e
	}
	defer windows.CloseHandle(h)
	substitute, _ := windows.UTF16FromString("\\??\\" + target)
	printName, _ := windows.UTF16FromString(target)
	b := make([]byte, 16)
	for _, s := range [][]uint16{substitute, printName} {
		for _, c := range s {
			b = append(b, byte(c), byte(c>>8))
		}
	}
	binary.LittleEndian.PutUint32(b, windows.IO_REPARSE_TAG_MOUNT_POINT)
	binary.LittleEndian.PutUint16(b[4:], uint16(len(b)-8))
	binary.LittleEndian.PutUint16(b[10:], uint16(2*len(substitute)-2))
	binary.LittleEndian.PutUint16(b[12:], uint16(2*len(substitute)))
	binary.LittleEndian.PutUint16(b[14:], uint16(2*len(printName)-2))
	var n uint32
	return windows.DeviceIoControl(h, windows.FSCTL_SET_REPARSE_POINT, &b[0], uint32(len(b)), nil, 0, &n, nil)
}
