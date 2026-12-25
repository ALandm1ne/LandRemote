package winclipboard

import (
	"errors"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"landremote/internal/clipboardwire"
)

// ShlObj_core.h uses the same fixed-width fields on Win32 and Win64.
// FILEGROUPDESCRIPTORW starts with a UINT followed immediately by fgd[].
const (
	fileDescriptorWSize = 72 + 260*2
	fdAttributes        = 0x04
	fdWriteTime         = 0x20
	fdFileSize          = 0x40
	fdProgressUI        = 0x00004000 // FD_PROGRESSUI
	fdUnicode           = 0x80000000
	fdKnownFlags        = fdUnicode | 0xc000 | 0x7f // UI hints and field validity bits
)

var badFileGroup = errors.New("invalid FILEGROUPDESCRIPTORW")

// MarshalFileGroupDescriptorW returns the CFSTR_FILEDESCRIPTORW payload in
// FileContents lindex order. Fingerprints are only carried on the wire.
func MarshalFileGroupDescriptorW(entries []clipboardwire.FileDescriptorEntry) ([]byte, error) {
	if err := clipboardwire.ValidateFileDescriptors(entries); err != nil {
		return nil, err
	}
	b := make([]byte, 4+len(entries)*fileDescriptorWSize)
	le.PutUint32(b, uint32(len(entries)))
	for i, e := range entries {
		d := b[4+i*fileDescriptorWSize : 4+(i+1)*fileDescriptorWSize]
		flags := uint32(fdUnicode | fdProgressUI)
		if e.Attributes != 0 {
			flags |= fdAttributes
			le.PutUint32(d[36:], e.Attributes)
		}
		if e.LastWriteTime != 0 {
			flags |= fdWriteTime
			le.PutUint64(d[56:], e.LastWriteTime)
		}
		if e.Attributes&clipboardwire.FileAttributeDirectory == 0 {
			// Unlike FILETIME, the size has its high DWORD first.
			flags |= fdFileSize
			le.PutUint32(d[64:], uint32(e.Size>>32))
			le.PutUint32(d[68:], uint32(e.Size))
		}
		le.PutUint32(d, flags)
		// Validation leaves room for the terminating zero WCHAR.
		name := strings.ReplaceAll(e.Name, "/", "\\")
		for j, u := range utf16.Encode([]rune(name)) {
			le.PutUint16(d[72+2*j:], u)
		}
	}
	return b, nil
}

// UnmarshalFileGroupDescriptorW expects the exact payload without HGLOBAL
// padding. Ignore fields not marked valid by dwFlags. A virtual file needs
// an explicit size (including zero) to bound subsequent range requests.
func UnmarshalFileGroupDescriptorW(b []byte) ([]clipboardwire.FileDescriptorEntry, error) {
	if len(b) < 4 {
		return nil, badFileGroup
	}
	n := le.Uint32(b)
	if n == 0 || n > clipboardwire.MaxFileEntries || len(b) != 4+int(n)*fileDescriptorWSize {
		return nil, badFileGroup
	}
	entries := make([]clipboardwire.FileDescriptorEntry, n)
	for i := range entries {
		d := b[4+i*fileDescriptorWSize : 4+(i+1)*fileDescriptorWSize]
		e := &entries[i]
		flags := le.Uint32(d)
		if flags&^fdKnownFlags != 0 {
			return nil, badFileGroup
		}
		if flags&fdAttributes != 0 {
			e.Attributes = le.Uint32(d[36:])
		}
		if flags&fdWriteTime != 0 {
			e.LastWriteTime = le.Uint64(d[56:])
		}
		if flags&fdFileSize != 0 {
			e.Size = int64(le.Uint32(d[64:]))<<32 | int64(le.Uint32(d[68:]))
		} else if e.Attributes&clipboardwire.FileAttributeDirectory == 0 {
			return nil, badFileGroup
		}
		name, err := descriptorName(d[72:])
		if err != nil {
			return nil, err
		}
		e.Name = name
	}
	if err := clipboardwire.ValidateFileDescriptors(entries); err != nil {
		return nil, err
	}
	return entries, nil
}

// Decode up to the first NUL. Reject unpaired surrogates instead of silently
// mapping different malformed names to the same replacement character.
func descriptorName(b []byte) (string, error) {
	var name strings.Builder
	for len(b) >= 2 {
		r := rune(le.Uint16(b))
		b = b[2:]
		switch {
		case r == 0:
			return name.String(), nil
		case r == '\\':
			r = '/'
		case utf16.IsSurrogate(r):
			if len(b) < 2 {
				return "", badFileGroup
			}
			r = utf16.DecodeRune(r, rune(le.Uint16(b)))
			if r == utf8.RuneError {
				return "", badFileGroup
			}
			b = b[2:]
		}
		name.WriteRune(r)
	}
	return "", badFileGroup
}
