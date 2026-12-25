package winclipboard

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"
)

func TestDIBLayouts(t *testing.T) {
	for _, depth := range []int{24, 32} {
		for _, top := range []bool{false, true} {
			for _, fields := range []bool{false, true} {
				if fields && depth == 24 {
					continue
				}
				off := 40
				if fields {
					off = 52
				}
				d := make([]byte, off+8)
				le.PutUint32(d, 40)
				le.PutUint32(d[4:], 1)
				le.PutUint32(d[8:], 2)
				if top {
					le.PutUint32(d[8:], 0xfffffffe)
				}
				le.PutUint16(d[12:], 1)
				le.PutUint16(d[14:], uint16(depth))
				if fields {
					le.PutUint32(d[16:], 3)
					le.PutUint32(d[40:], 0xff)
					le.PutUint32(d[44:], 0xff00)
					le.PutUint32(d[48:], 0xff0000)
				}
				red, blue := []byte{0, 0, 255}, []byte{255, 0, 0}
				if fields {
					red, blue = blue, red
				}
				if !top {
					red, blue = blue, red
				}
				copy(d[off:], red)
				copy(d[off+4:], blue)
				b, e := DIBToPNG(d)
				if e != nil {
					t.Fatal(e)
				}
				im, e := png.Decode(bytes.NewReader(b))
				if e != nil {
					t.Fatal(e)
				}
				for y, want := range []color.NRGBA{{255, 0, 0, 255}, {0, 0, 255, 255}} {
					if got := color.NRGBAModel.Convert(im.At(0, y)); got != want {
						t.Fatal(depth, top, fields, y, got)
					}
				}
			}
		}
	}
}

func TestPNGRoundtrip(t *testing.T) {
	im := image.NewNRGBA(image.Rect(0, 0, 3, 2))
	im.SetNRGBA(1, 1, color.NRGBA{255, 31, 14, 125})
	var b bytes.Buffer
	png.Encode(&b, im)
	d, e := PNGToDIB(b.Bytes())
	if e != nil {
		t.Fatal(e)
	}
	p, e := DIBToPNG(d)
	if e != nil {
		t.Fatal(e)
	}
	got, e := png.Decode(bytes.NewReader(p))
	if e != nil || color.NRGBAModel.Convert(got.At(1, 1)) != im.NRGBAAt(1, 1) {
		t.Fatal(e)
	}
	for _, index := range []int{0, 4, 8, 12, 14, 16, 32, 40, 44, 48} {
		bad := bytes.Clone(d)
		le.PutUint32(bad[index:], 0x7fffffff)
		if _, e := DIBToPNG(bad); e == nil {
			t.Fatal(index)
		}
	}
	if _, e = DIBToPNG(d[:len(d)-1]); e == nil {
		t.Fatal("truncation")
	}
	if _, e := PNGToDIB([]byte("bad")); e == nil {
		t.Fatal("invalid PNG")
	}
}

func TestDIBProfileAndBounds(t *testing.T) {
	d := make([]byte, 128)
	le.PutUint32(d, 124)
	le.PutUint32(d[4:], 1)
	le.PutUint32(d[8:], 1)
	le.PutUint16(d[12:], 1)
	le.PutUint16(d[14:], 32)
	le.PutUint32(d[16:], 3)
	for i, v := range []uint32{0xff0000, 0xff00, 0xff, 0xff000000} {
		le.PutUint32(d[40+4*i:], v)
	}
	if _, err := DIBToPNG(d); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		offset int
		value  uint32
	}{
		{4, 8193}, {8, 0x80000000}, {20, 1}, {20, 0xffffffff}, {40, 0x450000}, {52, 0xff00}, {56, 0x4c494e4b}, {56, 0x4d424544}, {112, 124}, {116, 4}, {120, 1},
	} {
		b := bytes.Clone(d)
		le.PutUint32(b[tc.offset:], tc.value)
		if _, err := DIBToPNG(b); err == nil {
			t.Fatal(tc)
		}
	}
}
