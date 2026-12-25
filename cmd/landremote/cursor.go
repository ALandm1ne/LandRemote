package main

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"time"

	"github.com/pion/webrtc/v4"

	"landremote/internal/input"
	"landremote/internal/inputwire"
	"landremote/internal/winmedia"
)

// One publisher per verified channel. No cursor coordinates or presentation
// receipts travel on this path. Keep extraction/compression off the capture thread.
func publishCursors(ctx context.Context, h *input.Host, d *webrtc.DataChannel, bound func() bool, mode string, fixture *videoFixture, fail func(error)) {
	var source input.CursorSource
	if fixture != nil {
		source = fixture.cursor
	} else if mode == "desktop" {
		source = winmedia.NewCursorSource()
	}
	arrow := &input.CursorShape{Kind: input.CursorSystem, System: input.Arrow}
	var epoch, seq uint64
	var last *input.CursorShape
	var digest [32]byte
	tick := time.NewTicker(16 * time.Millisecond)
	defer tick.Stop()
	send := func(b []byte) bool {
		if !bound() || ctx.Err() != nil {
			return false
		}
		if err := d.Send(b); err != nil {
			if ctx.Err() == nil {
				fail(errInputChannelClosed)
			}
			return false
		}
		return true
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if !bound() {
			return
		}
		e, owner := h.CursorPolicy()
		if e != epoch {
			if e == 0 {
				if !send(inputwire.CursorClear(epoch)) {
					return
				}
			} else if !send(inputwire.CursorPolicy(e, owner)) {
				return
			}
			epoch, seq, last = e, 0, nil
		}
		if e == 0 || owner != input.CursorSeparate || d.BufferedAmount() > 64<<10 {
			continue
		}
		s := arrow
		if source != nil {
			s = source.Sample()
		}
		if s == nil || s == last || !s.Valid() {
			continue
		}
		key := cursorDigest(s)
		same := last != nil && key == digest
		last, digest = s, key
		if same {
			continue
		}
		// Incompressible 128px art can exceed the wire budget. Preserve the entire
		// image and proportional hotspot at half resolution rather than truncating it.
		b, err := inputwire.CursorState(e, seq+1, *s)
		if err != nil && s.Kind == input.CursorRGBA {
			b, err = inputwire.CursorState(e, seq+1, halfCursor(s))
		}
		if err != nil {
			fail(err)
			return
		}
		if !send(b) {
			return
		}
		seq++
	}
}
func cursorDigest(s *input.CursorShape) [32]byte {
	b := []byte{byte(s.Kind), s.System}
	for _, x := range []uint16{s.Width, s.Height, s.HotX, s.HotY} {
		b = binary.BigEndian.AppendUint16(b, x)
	}
	h := sha256.New()
	h.Write(b)
	h.Write(s.RGBA)
	return [32]byte(h.Sum(nil))
}
func halfCursor(s *input.CursorShape) input.CursorShape {
	v := *s
	v.Width = (v.Width + 1) / 2
	v.Height = (v.Height + 1) / 2
	v.HotX /= 2
	v.HotY /= 2
	v.RGBA = make([]byte, int(v.Width)*int(v.Height)*4)
	for y := 0; y < int(v.Height); y++ {
		for x := 0; x < int(v.Width); x++ {
			// Average in premultiplied space so thin translucent edges survive.
			var weighted [3]int
			var alpha, count int
			for sy := 2 * y; sy < min(2*y+2, int(s.Height)); sy++ {
				for sx := 2 * x; sx < min(2*x+2, int(s.Width)); sx++ {
					src := s.RGBA[(sy*int(s.Width)+sx)*4:]
					a := int(src[3])
					for c := range weighted {
						weighted[c] += int(src[c]) * a
					}
					alpha += a
					count++
				}
			}
			dst := v.RGBA[(y*int(v.Width)+x)*4:]
			dst[3] = byte((alpha + count/2) / count)
			if alpha != 0 {
				for c, sum := range weighted {
					dst[c] = byte((sum + alpha/2) / alpha)
				}
			}
		}
	}
	return v
}
