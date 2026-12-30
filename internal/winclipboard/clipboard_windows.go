//go:build windows

package winclipboard

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/sys/windows"

	"landremote/internal/clipboardwire"
	"landremote/internal/transfer"
)

var user = windows.NewLazySystemDLL("user32.dll")
var kernel = windows.NewLazySystemDLL("kernel32.dll")
var (
	openClip       = user.NewProc("OpenClipboard")
	closeClip      = user.NewProc("CloseClipboard")
	emptyClip      = user.NewProc("EmptyClipboard")
	setData        = user.NewProc("SetClipboardData")
	getData        = user.NewProc("GetClipboardData")
	owner          = user.NewProc("GetClipboardOwner")
	available      = user.NewProc("IsClipboardFormatAvailable")
	sequence       = user.NewProc("GetClipboardSequenceNumber")
	registerFormat = user.NewProc("RegisterClipboardFormatW")
	alloc          = kernel.NewProc("GlobalAlloc")
	free           = kernel.NewProc("GlobalFree")
	lock           = kernel.NewProc("GlobalLock")
	unlock         = kernel.NewProc("GlobalUnlock")
	sizeOf         = kernel.NewProc("GlobalSize")
	move           = kernel.NewProc("RtlMoveMemory")
	dragFile       = windows.NewLazySystemDLL("shell32.dll").NewProc("DragQueryFileW")
)

const (
	cfDIB  = 8
	cfText = 13
	cfDrop = 15
)

type native struct {
	window, png uintptr
	w           *Watcher
}

func (n native) sequence() uint32 {
	v, _, _ := sequence.Call()
	return uint32(v)
}

func (n native) opened(allowed func() bool, fn func() error) (err error) {
	return n.tryOpen(5, allowed, fn)
}

func (n native) tryOpen(attempts int, allowed func() bool, fn func() error) (err error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	for i := 0; i < attempts; i++ {
		if !allowed() {
			return ErrPaused
		}
		ok, _, e := openClip.Call(n.window)
		if ok != 0 {
			defer func() {
				if ok, _, e := closeClip.Call(); ok == 0 {
					err = errors.Join(err, e)
				}
			}()
			if !allowed() {
				return ErrPaused
			}
			return fn()
		}
		err = e
		if i+1 < attempts {
			time.Sleep(10 * time.Millisecond)
		}
	}
	return err
}

func globalBytes(h uintptr, limit int) ([]byte, error) {
	size, _, e := sizeOf.Call(h)
	if size == 0 {
		return nil, e
	}
	if size > uintptr(limit) {
		return nil, errors.New("clipboard allocation exceeds limit")
	}
	p, _, e := lock.Call(h)
	if p == 0 {
		return nil, e
	}
	defer unlock.Call(h)
	b := make([]byte, int(size))
	move.Call(uintptr(unsafe.Pointer(&b[0])), p, size)
	return b, nil
}

func localEntry(path string) (clipboardwire.FileEntry, error) {
	if !filepath.IsAbs(path) || len(filepath.VolumeName(path)) != 2 {
		return clipboardwire.FileEntry{}, errors.New("clipboard file requires local drive path")
	}
	name := filepath.Base(path)
	if e := transfer.ValidateFileName(name); e != nil {
		return clipboardwire.FileEntry{}, e
	}
	s, e := os.Stat(path)
	if e != nil {
		return clipboardwire.FileEntry{}, e
	}
	if !s.Mode().IsRegular() {
		return clipboardwire.FileEntry{}, errors.New("clipboard item requires regular file")
	}
	return clipboardwire.FileEntry{Name: name, Size: s.Size()}, nil
}

func readFiles(h uintptr, allowed func() bool, lazy bool) (c Content, err error) {
	count, _, _ := dragFile.Call(h, 0xffffffff, 0, 0)
	if count == 0 || count > clipboardwire.MaxFileEntries {
		return c, errors.New("invalid clipboard file count")
	}
	c.Item.Kind = clipboardwire.KindFileList
	for i := uintptr(0); i < count; i++ {
		if !allowed() {
			return Content{}, ErrPaused
		}
		n, _, _ := dragFile.Call(h, i, 0, 0)
		if n == 0 || n >= 32768 {
			return Content{}, errors.New("invalid clipboard path")
		}
		p := make([]uint16, n+1)
		got, _, e := dragFile.Call(h, i, uintptr(unsafe.Pointer(&p[0])), n+1)
		if got != n {
			return Content{}, e
		}
		path := windows.UTF16ToString(p)
		if !lazy {
			f, e := localEntry(path)
			if e != nil {
				return Content{}, e
			}
			c.Item.Files = append(c.Item.Files, f)
		}
		c.LocalPaths = append(c.LocalPaths, path)
	}
	return c, nil
}

// Select before fetching any handles. Shell copies can expose filenames
// as Unicode text, so HDROP takes exclusive precedence even when denied.
func (n native) selectFormat(present func(uintptr) bool) uintptr {
	for _, format := range []uintptr{cfDrop, n.png, cfDIB, cfText} {
		if !present(format) {
			continue
		}
		if n.w.permit(nativeKind(format)) {
			return format
		}
		if format == cfDrop {
			break
		}
	}
	return 0
}

func (n native) read(allowed func() bool) (Content, uint32, error) {
	return n.readClipboard(0, allowed)
}

func (n native) readHDROP(expected uintptr, allowed func() bool) (Content, uint32, error) {
	return n.readClipboard(expected, allowed)
}

func (n native) readClipboard(expected uintptr, allowed func() bool) (c Content, seq uint32, err error) {
	attempts := 5
	if expected != 0 {
		attempts = 1
	} // revalidation owns the single shared retry budget
	err = n.tryOpen(attempts, allowed, func() error {
		hwnd, _, _ := owner.Call()
		if hwnd == n.window || expected != 0 && hwnd != expected {
			return ErrNoUpdate
		}
		format := n.selectFormat(func(id uintptr) bool { present, _, _ := available.Call(id); return present != 0 })
		if format == 0 || expected != 0 && format != cfDrop {
			return ErrNoUpdate
		}
		kind := nativeKind(format)
		if !allowed() || !n.w.permit(kind) {
			return ErrPaused
		}
		h, _, e := getData.Call(format)
		if h == 0 {
			return e
		}
		seq = n.sequence()
		switch format {
		case cfDrop:
			c, e = readFiles(h, func() bool { return allowed() && n.w.permit(kind) }, n.w.opts.LazyFiles)
			c.fileOwner = hwnd
			return e
		case cfText:
			c.Item.Kind = clipboardwire.KindText
			c.Item.Text, e = readUnicode(h)
			return e
		case cfDIB:
			b, readErr := globalBytes(h, maxDIBBytes)
			if readErr != nil {
				return readErr
			}
			c.Item.Kind = clipboardwire.KindImagePNG
			c.Item.ImagePNG, e = DIBToPNG(b)
		default:
			limit := clipboardwire.MaxImageBytes
			if n.w.opts.OnOffer != nil {
				limit = clipboardwire.MaxPNGBytesV2
			}
			b, readErr := globalBytes(h, limit+16)
			if readErr != nil {
				return readErr
			}
			c.Item.Kind = clipboardwire.KindImagePNG
			c.Item.ImagePNG, e = registeredPNG(b)
		}
		if e != nil {
			return e
		}
		if n.w.opts.OnOffer != nil && allowed() && n.w.permit(clipboardwire.KindText) {
			if present, _, _ := available.Call(cfText); present != 0 {
				if h, _, _ := getData.Call(cfText); h != 0 {
					text, err := readUnicode(h)
					if err == nil {
						c.hasText = true
						c.Item.Text = text
					}
					seq = n.sequence()
				}
			}
		}
		return nil
	})
	return
}

func nativeKind(format uintptr) clipboardwire.Kind {
	switch format {
	case cfDrop:
		return clipboardwire.KindFileList
	case cfText:
		return clipboardwire.KindText
	default:
		return clipboardwire.KindImagePNG
	}
}

func readUnicode(h uintptr) (string, error) {
	b, e := globalBytes(h, 2*clipboardwire.MaxTextBytes+16)
	if e != nil {
		return "", e
	}
	var units []uint16
	for len(b) >= 2 {
		v := le.Uint16(b)
		if v == 0 {
			text := string(utf16.Decode(units))
			if len(text) > clipboardwire.MaxTextBytes {
				return "", ErrUnsupported
			}
			return text, nil
		}
		units = append(units, v)
		b = b[2:]
	}
	return "", errors.New("unterminated clipboard text")
}

// GlobalSize includes allocator padding. Transmit just the PNG through IEND.
func registeredPNG(b []byte) ([]byte, error) {
	for pos := 8; pos <= len(b)-12; {
		length := binary.BigEndian.Uint32(b[pos:])
		if uint64(length) > uint64(len(b)-pos-12) {
			break
		}
		end := pos + 12 + int(length)
		if string(b[pos+4:pos+8]) == "IEND" {
			if length != 0 {
				break
			}
			png := b[:end:end]
			return png, clipboardwire.ValidatePNG(png)
		}
		pos = end
	}
	return nil, errors.New("missing PNG end chunk")
}

type clipFormat struct {
	format uintptr
	data   []byte
}

func formats(c Content, pngID uintptr) ([]clipFormat, error) {
	switch c.Item.Kind {
	case clipboardwire.KindText:
		u, e := windows.UTF16FromString(c.Item.Text)
		if e != nil {
			return nil, e
		}
		b := make([]byte, 0, 2*len(u))
		for _, v := range u {
			b = le.AppendUint16(b, v)
		}
		return []clipFormat{{cfText, b}}, nil
	case clipboardwire.KindImagePNG:
		dib, e := PNGToDIB(c.Item.ImagePNG)
		if e != nil {
			return nil, e
		}
		return []clipFormat{{pngID, c.Item.ImagePNG}, {cfDIB, dib}}, nil
	case clipboardwire.KindFileList:
		if len(c.LocalPaths) != len(c.Item.Files) || len(c.LocalPaths) == 0 {
			return nil, errors.New("local staging required")
		}
		b := make([]byte, 20)
		le.PutUint32(b, 20)
		le.PutUint32(b[16:], 1)
		for i, path := range c.LocalPaths {
			entry, e := localEntry(path)
			if e != nil {
				return nil, e
			}
			if entry.Size != c.Item.Files[i].Size {
				return nil, errors.New("staged file size changed")
			}
			u, e := windows.UTF16FromString(path)
			if e != nil {
				return nil, e
			}
			for _, v := range u {
				b = le.AppendUint16(b, v)
			}
		}
		return []clipFormat{{cfDrop, le.AppendUint16(b, 0)}}, nil
	}
	return nil, ErrUnsupported
}

func put(format clipFormat, allowed func() bool) error {
	if len(format.data) == 0 {
		return ErrUnsupported
	}
	h, _, e := alloc.Call(0x42, uintptr(len(format.data)))
	if h == 0 {
		return e
	}
	p, _, e := lock.Call(h)
	if p == 0 {
		free.Call(h)
		return e
	}
	move.Call(p, uintptr(unsafe.Pointer(&format.data[0])), uintptr(len(format.data)))
	unlock.Call(h)
	// A large DIB copy can outlast a desktop or permission transition.
	if !allowed() {
		free.Call(h)
		return ErrPaused
	}
	ok, _, e := setData.Call(format.format, h)
	if ok == 0 {
		free.Call(h)
		return e
	}
	return nil
}

func (n native) write(c Content, allowed func() bool) (seq uint32, err error) {
	if !allowed() {
		return 0, ErrPaused
	}
	f, e := formats(c, n.png)
	if e != nil {
		return 0, e
	}
	err = n.opened(allowed, func() error {
		if c.expectedSeq == 0 || n.sequence() != c.expectedSeq {
			return ErrNoUpdate
		}
		ok, _, e := emptyClip.Call()
		if ok == 0 {
			return e
		}
		// Sample before releasing the clipboard, while other writers are excluded.
		defer func() { seq = n.sequence() }()
		for _, v := range f {
			if !allowed() {
				return ErrPaused
			}
			if e := put(v, allowed); e != nil {
				return e
			}
		}
		return nil
	})
	if seq != 0 && allowed() {
		afterClose := n.sequence()
		if hwnd, _, _ := owner.Call(); hwnd == n.window && afterClose != 0 {
			seq = afterClose
		}
	}
	return
}

func validOptions(o Options) bool {
	return o.Origin != "" && len(o.Origin) <= 255 && utf8.ValidString(o.Origin) && !strings.ContainsRune(o.Origin, 0) && o.Allowed != nil && (o.OnOffer == nil || o.Generation != 0)
}
