// Package clipboardwire frames clipboard updates for a reliable ordered channel.
package clipboardwire

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/png"
	"strings"
	"unicode/utf8"

	"landremote/internal/transfer"
)

const (
	ChannelLabel        = "landremote-clipboard-v1"
	MaxChunkPayload     = 12 * 1024
	MaxWireMessageBytes = 14 * 1024
	MaxTextBytes        = 1 << 20
	MaxImageBytes       = 8 << 20
	MaxImageWidth       = 8192
	MaxImageHeight      = 8192
	MaxImagePixels      = 33554432
	MaxFileEntries      = 256
)

type Kind byte

const (
	KindText Kind = iota + 1
	KindImagePNG
	KindFileList
)

type FileEntry struct {
	Name string
	Size int64
}

type Item struct {
	Origin   string
	UpdateID uint64
	Kind     Kind
	Text     string
	ImagePNG []byte
	Files    []FileEntry
	SHA256   [32]byte
}

var invalid = errors.New("invalid clipboard update")

func ValidatePNG(data []byte) error {
	_, err := DecodePNG(data)
	return err
}

// DecodePNG validates the complete container before allocating the pixel array.
// v1 callers additionally enforce their original 8 MiB transport limit.
func DecodePNG(data []byte) (image.Image, error) {
	if len(data) > MaxPNGBytesV2 || !bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")) {
		return nil, invalid
	}
	be := binary.BigEndian
	metadata := 0
	var idat, ended bool
	for pos := 8; pos <= len(data)-12; {
		n := be.Uint32(data[pos:])
		if n > uint32(len(data)-pos-12) {
			return nil, invalid
		}
		end := pos + 12 + int(n)
		tag := data[pos+4 : pos+8]
		for _, c := range tag {
			if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') {
				return nil, invalid
			}
		}
		if tag[2]&32 != 0 || crc32.ChecksumIEEE(data[pos+4:end-4]) != be.Uint32(data[end-4:]) {
			return nil, invalid
		}
		kind := string(tag)
		if (pos == 8) != (kind == "IHDR") {
			return nil, invalid
		}
		if idat && kind != "IDAT" {
			ended = true
		}
		switch kind {
		case "IHDR":
			if n != 13 {
				return nil, invalid
			}
			w, h := be.Uint32(data[16:]), be.Uint32(data[20:])
			if w == 0 || h == 0 || w > MaxImageWidth || h > MaxImageHeight || w*h > MaxImagePixels {
				return nil, invalid
			}
			// The standard decoder can expand 16-bit samples to eight bytes/pixel.
			if data[24] == 16 && w*h > (128<<20)/8 {
				return nil, invalid
			}
		case "PLTE":
			if idat || n == 0 || n > 768 || n%3 != 0 {
				return nil, invalid
			}
		case "IDAT":
			if ended {
				return nil, invalid
			}
			idat = true
		case "IEND":
			if !idat || n != 0 || end != len(data) {
				return nil, invalid
			}
			return png.Decode(bytes.NewReader(data))
		case "acTL", "fcTL", "fdAT":
			return nil, invalid
		default:
			metadata += end - pos
			if tag[0]&32 == 0 || metadata > 1<<20 {
				return nil, invalid
			}
		}
		pos = end
	}
	return nil, invalid
}

func limit(k Kind) int {
	switch k {
	case KindText:
		return MaxTextBytes
	case KindImagePNG:
		return MaxImageBytes
	case KindFileList:
		return 2 + MaxFileEntries*(240+10)
	}
	return -1
}

func payload(i Item) ([]byte, error) {
	switch i.Kind {
	case KindText:
		if len(i.Text) > MaxTextBytes || !utf8.ValidString(i.Text) || strings.IndexByte(i.Text, 0) >= 0 {
			return nil, invalid
		}
		return []byte(i.Text), nil
	case KindImagePNG:
		if len(i.ImagePNG) > MaxImageBytes {
			return nil, invalid
		}
		if e := ValidatePNG(i.ImagePNG); e != nil {
			return nil, e
		}
		return i.ImagePNG, nil
	case KindFileList:
		if len(i.Files) == 0 || len(i.Files) > MaxFileEntries {
			return nil, invalid
		}
		b := binary.BigEndian.AppendUint16(nil, uint16(len(i.Files)))
		for _, f := range i.Files {
			if e := transfer.ValidateFileName(f.Name); e != nil {
				return nil, e
			}
			if f.Size < 0 {
				return nil, invalid
			}
			b = binary.BigEndian.AppendUint64(b, uint64(f.Size))
			b = binary.BigEndian.AppendUint16(b, uint16(len(f.Name)))
			b = append(b, f.Name...)
		}
		return b, nil
	}
	return nil, invalid
}

// Digest validates the native clipboard representation before computing its wire hash.
func Digest(i Item) ([32]byte, error) {
	p, e := payload(i)
	if e != nil {
		return [32]byte{}, e
	}
	return sha256.Sum256(p), nil
}

// Version, kind, origin length, update ID, total length, byte offset, digest,
// origin and raw chunk. All multi-byte integers are big endian.
const fixed = 51

func EncodeItem(i Item) ([][]byte, error) {
	if i.Origin == "" || len(i.Origin) > 255 || !utf8.ValidString(i.Origin) || strings.IndexByte(i.Origin, 0) >= 0 || i.UpdateID == 0 {
		return nil, invalid
	}
	p, e := payload(i)
	if e != nil {
		return nil, e
	}
	sum := sha256.Sum256(p)
	if i.SHA256 != ([32]byte{}) && sum != i.SHA256 {
		return nil, invalid
	}
	var result [][]byte
	for off := 0; ; off += MaxChunkPayload {
		n := min(MaxChunkPayload, len(p)-off)
		b := make([]byte, fixed+len(i.Origin)+n)
		b[0] = 1
		b[1] = byte(i.Kind)
		b[2] = byte(len(i.Origin))
		binary.BigEndian.PutUint64(b[3:], i.UpdateID)
		binary.BigEndian.PutUint32(b[11:], uint32(len(p)))
		binary.BigEndian.PutUint32(b[15:], uint32(off))
		copy(b[19:], sum[:])
		copy(b[fixed:], i.Origin)
		copy(b[fixed+len(i.Origin):], p[off:off+n])
		result = append(result, b)
		if off+n == len(p) {
			break
		}
	}
	return result, nil
}

type Reassembler struct {
	item  Item
	data  []byte
	total uint32
}

func (r *Reassembler) Reset() { *r = Reassembler{} }

// Push returns nil until the complete item is verified. Any error discards the assembly.
func (r *Reassembler) Push(b []byte) (item *Item, err error) {
	defer func() {
		if err != nil {
			r.Reset()
		}
	}()
	if len(b) < fixed || len(b) > MaxWireMessageBytes || b[0] != 1 {
		return nil, invalid
	}
	h := fixed + int(b[2])
	if h > len(b) || h == fixed {
		return nil, invalid
	}
	k := Kind(b[1])
	id := binary.BigEndian.Uint64(b[3:])
	total := binary.BigEndian.Uint32(b[11:])
	off := binary.BigEndian.Uint32(b[15:])
	origin := string(b[fixed:h])
	sum := [32]byte(b[19:51])
	if id == 0 || !utf8.ValidString(origin) || strings.IndexByte(origin, 0) >= 0 || int64(total) > int64(limit(k)) || off > total || len(b)-h != min(int(total-off), MaxChunkPayload) {
		return nil, invalid
	}
	if r.item.UpdateID == 0 {
		if off != 0 {
			return nil, invalid
		}
		r.item = Item{Origin: origin, UpdateID: id, Kind: k, SHA256: sum}
		r.total = total
		r.data = make([]byte, 0, total)
	}
	if int(off) != len(r.data) || id != r.item.UpdateID || origin != r.item.Origin || k != r.item.Kind || sum != r.item.SHA256 || total != r.total {
		return nil, invalid
	}
	r.data = append(r.data, b[h:]...)
	if len(r.data) != int(total) {
		return nil, nil
	}
	i, p := r.item, r.data
	r.Reset()
	if sha256.Sum256(p) != sum {
		return nil, invalid
	}
	switch k {
	case KindText:
		if ValidateData(FormatUTF8, p) != nil {
			return nil, invalid
		}
		i.Text = string(p)
	case KindImagePNG:
		if e := ValidatePNG(p); e != nil {
			return nil, e
		}
		i.ImagePNG = p
	case KindFileList:
		if len(p) < 2 {
			return nil, invalid
		}
		count := int(binary.BigEndian.Uint16(p))
		p = p[2:]
		if count == 0 || count > MaxFileEntries {
			return nil, invalid
		}
		for range count {
			if len(p) < 10 {
				return nil, invalid
			}
			size := int64(binary.BigEndian.Uint64(p))
			n := int(binary.BigEndian.Uint16(p[8:]))
			p = p[10:]
			if size < 0 || len(p) < n {
				return nil, invalid
			}
			name := string(p[:n])
			p = p[n:]
			if e := transfer.ValidateFileName(name); e != nil {
				return nil, e
			}
			i.Files = append(i.Files, FileEntry{name, size})
		}
		if len(p) != 0 {
			return nil, invalid
		}
	}
	return &i, nil
}
