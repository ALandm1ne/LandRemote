// Package winclipboard adapts gated Windows clipboard updates to clipboardwire.
package winclipboard

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/png"
	"math/bits"

	"landremote/internal/clipboardwire"
)

var badDIB = errors.New("invalid or unsupported clipboard bitmap")
var le = binary.LittleEndian

const maxDIBBytes = clipboardwire.MaxImagePixels*4 + 124

func dimensions(w, h int64) bool {
	return w > 0 && h > 0 && w <= clipboardwire.MaxImageWidth && h <= clipboardwire.MaxImageHeight && w*h <= clipboardwire.MaxImagePixels
}

type limitedPNG struct{ bytes.Buffer }

func (b *limitedPNG) Write(p []byte) (int, error) {
	if len(p) > clipboardwire.MaxPNGBytesV2-b.Len() {
		return 0, errors.New("encoded PNG too large")
	}
	return b.Buffer.Write(p)
}

type component struct {
	mask  uint32
	shift int
	max   uint32
}

func (c component) value(pixel uint32) uint8 {
	if c.mask == 0 {
		return 255
	}
	return uint8((uint64((pixel&c.mask)>>c.shift)*255 + uint64(c.max/2)) / uint64(c.max))
}

func DIBToPNG(d []byte) ([]byte, error) {
	if len(d) < 40 || len(d) > maxDIBBytes {
		return nil, badDIB
	}
	hdr := int(le.Uint32(d))
	switch hdr {
	case 40, 52, 56, 108, 124:
	default:
		return nil, badDIB
	}
	if len(d) < hdr {
		return nil, badDIB
	}
	w, h := int64(int32(le.Uint32(d[4:]))), int64(int32(le.Uint32(d[8:])))
	top := h < 0
	if top {
		h = -h
	}
	depth := int(le.Uint16(d[14:]))
	compression := le.Uint32(d[16:])
	if !dimensions(w, h) || le.Uint16(d[12:]) != 1 || (depth != 24 && depth != 32) || (compression != 0 && (compression != 3 || depth != 32)) || le.Uint32(d[32:]) != 0 {
		return nil, badDIB
	}
	if hdr >= 108 {
		switch le.Uint32(d[56:]) {
		case 0x4c494e4b, 0x4d424544: // PROFILE_LINKED, PROFILE_EMBEDDED
			return nil, badDIB
		}
	}
	if hdr == 124 && (le.Uint32(d[112:]) != 0 || le.Uint32(d[116:]) != 0 || le.Uint32(d[120:]) != 0) {
		return nil, badDIB
	}
	offset := hdr
	masks := [4]uint32{0xff0000, 0xff00, 0xff, 0}
	if compression == 3 {
		if hdr == 40 {
			offset += 12
		}
		if len(d) < offset {
			return nil, badDIB
		}
		for i := range 3 {
			masks[i] = le.Uint32(d[40+4*i:])
		}
		if hdr >= 56 {
			masks[3] = le.Uint32(d[52:])
		}
	}
	var channels [4]component
	var used uint32
	for i, m := range masks {
		if i < 3 && m == 0 || used&m != 0 {
			return nil, badDIB
		}
		shift := bits.TrailingZeros32(m)
		v := m >> shift
		if v&(v+1) != 0 {
			return nil, badDIB
		}
		channels[i] = component{m, shift, v}
		used |= m
	}
	// dimensions bounded both factors before any narrowing conversion.
	rowBytes := (w*int64(depth) + 31) / 32 * 4
	required := rowBytes * h
	declared := int64(le.Uint32(d[20:]))
	if required > int64(len(d)-offset) || (declared != 0 && declared != required) {
		return nil, badDIB
	}
	stride := int(rowBytes)
	img := image.NewNRGBA(image.Rect(0, 0, int(w), int(h)))
	for y := 0; y < int(h); y++ {
		srcY := int(h) - 1 - y
		if top {
			srcY = y
		}
		row := d[offset+srcY*stride:]
		for x := 0; x < int(w); x++ {
			p := row[x*(depth/8):]
			pixel := uint32(p[0]) | uint32(p[1])<<8 | uint32(p[2])<<16
			if depth == 32 {
				pixel |= uint32(p[3]) << 24
			}
			dst := img.Pix[y*img.Stride+x*4:]
			for i, c := range channels {
				dst[i] = c.value(pixel)
			}
		}
	}
	var out limitedPNG
	if err := png.Encode(&out, img); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func PNGToDIB(data []byte) ([]byte, error) {
	img, e := clipboardwire.DecodePNG(data)
	if e != nil {
		return nil, e
	}
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	// BITMAPV4HEADER with explicit RGBA masks preserves PNG transparency.
	d := make([]byte, 108+w*h*4)
	le.PutUint32(d, 108)
	le.PutUint32(d[4:], uint32(w))
	le.PutUint32(d[8:], uint32(h))
	le.PutUint16(d[12:], 1)
	le.PutUint16(d[14:], 32)
	le.PutUint32(d[16:], 3)
	le.PutUint32(d[20:], uint32(w*h*4))
	for i, m := range []uint32{0xff0000, 0xff00, 0xff, 0xff000000, 0x73524742} {
		le.PutUint32(d[40+i*4:], m)
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.NRGBAModel.Convert(img.At(bounds.Min.X+x, bounds.Min.Y+y)).(color.NRGBA)
			p := d[108+((h-1-y)*w+x)*4:]
			p[0], p[1], p[2], p[3] = c.B, c.G, c.R, c.A
		}
	}
	return d, nil
}
