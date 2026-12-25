package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"landremote/internal/winmedia"
)

// Hand-built format fixture (not decodable media), wrapping RTP stamps and
// mixed Annex B prefix lengths. Neither timestamp nor prefix may be normalized.
func fixture() []byte {
	return []byte("LRPAT01\n\x02\x00\x00\x00" +
		"\xfe\xff\xff\xff\x05\x00\x00\x00\x00\x00\x00\x01\x65" +
		"\x07\x00\x00\x00\x04\x00\x00\x00\x00\x00\x01\x41")
}

func TestCorpus(t *testing.T) {
	b := fixture()
	samples, err := parse(b)
	want := []winmedia.Sample{{Stamp: 0xfffffffe, Data: []byte{0, 0, 0, 1, 0x65}}, {Stamp: 7, Data: []byte{0, 0, 1, 0x41}}}
	if err != nil || !reflect.DeepEqual(samples, want) {
		t.Fatalf("%+v, %v", samples, err)
	}
	for i := 0; i < len(b); i++ {
		if _, err := parse(b[:i]); err == nil {
			t.Fatalf("accepted prefix %d", i)
		}
	}
	for name, edit := range map[string]func([]byte) []byte{
		"magic":      func(b []byte) []byte { b[0]++; return b },
		"zero_count": func(b []byte) []byte { b[8] = 0; return b },
		"too_many":   func(b []byte) []byte { binary.LittleEndian.PutUint32(b[8:], maxCount+1); return b },
		"empty_au":   func(b []byte) []byte { b[16] = 0; return b },
		"huge_au":    func(b []byte) []byte { binary.LittleEndian.PutUint32(b[16:], winmedia.MaxAU+1); return b },
		"not_idr":    func(b []byte) []byte { b[24] = 0x41; return b },
		"trailing":   func(b []byte) []byte { return append(b, 0) },
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parse(edit(fixture())); err == nil {
				t.Fatal("accepted malformed corpus")
			}
		})
	}
}

func TestFileGuards(t *testing.T) {
	t.Chdir(t.TempDir())
	const path = "test.lrp"
	b := fixture()
	if err := saveNew(path, b); err != nil {
		t.Fatal(err)
	}
	if err := saveNew(path, nil); !errors.Is(err, os.ErrExist) {
		t.Fatal("overwrite:", err)
	}
	if got, err := load(path); err != nil || !bytes.Equal(got, b) {
		t.Fatal("saved bytes:", got, err)
	}
	pin := fmt.Sprintf("%x", sha256.Sum256(b))
	b[12]++ // timestamp-only change
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	r, err := run(context.Background(), []string{"play", path, pin})
	if err == nil || !strings.Contains(err.Error(), "differs from pin") || r.observations != nil {
		t.Fatal(r, err)
	}
	if err := os.Truncate(path, maxBytes+1); err != nil {
		t.Fatal(err)
	}
	if _, err := load(path); err == nil {
		t.Fatal("oversize accepted")
	}
	for _, args := range [][]string{{"record", path, "0"}, {"record", path, "301"}, {"play", path, "bad-pin"}, {"desktop", path, "1"}} {
		if _, err := run(context.Background(), args); err == nil {
			t.Fatal("accepted", args)
		}
	}
}

func TestDrainAndFallback(t *testing.T) {
	samples, _ := parse(fixture())
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	logs := []string{"decoder: hardware MFT: fixture", "hardware decoder unavailable: fixture; waiting for an IDR on Windows software decoder", "decoder: software MFT: fixture"}
	o, err := replay(ctx, samples, func(ctx context.Context, visible bool, in <-chan winmedia.Sample, frame winmedia.FrameFunc, log winmedia.LogFunc) error {
		if visible {
			t.Fatal("visible sink")
		}
		for _, msg := range logs {
			log(msg)
		}
		for _, s := range samples {
			if got := <-in; !reflect.DeepEqual(got, s) {
				t.Fatalf("got %+v want %+v", got, s)
			}
		}
		p := make([]byte, winmedia.FrameBytes(winmedia.Width, winmedia.Height))
		winmedia.Pattern(p, 5)
		frame(p, false)
		// Simulate async last output after all input was consumed. A closed
		// input, padding frame or eager cancellation must not finish the drain.
		select {
		case <-in:
			t.Fatal("input closed or extra AU")
		case <-ctx.Done():
			t.Fatal("early cancellation")
		case <-time.After(time.Millisecond):
		}
		winmedia.Pattern(p, 9)
		frame(p, false)
		return ctx.Err()
	})
	if err != nil || o.Decoded != 2 || !slices.Equal(o.Counters, []uint32{5, 9}) || !o.FallbackObserved || !slices.Equal(o.DecoderLog, logs) || o.Decoder != "software MFT: fixture" {
		t.Fatal(o, err)
	}
}

func TestNoFalseSuccess(t *testing.T) {
	samples, _ := parse(fixture())
	p := make([]byte, winmedia.FrameBytes(winmedia.Width, winmedia.Height))
	winmedia.Pattern(p, 1)
	for _, tc := range []struct {
		name   string
		frames [][]byte
		wait   bool
		want   string
	}{
		{"early return", [][]byte{p}, false, "incomplete"}, {"unreadable pixels", [][]byte{p, nil}, false, "incomplete"},
		{"repeated pixels", [][]byte{p, p}, false, "incomplete"}, {"extra callback", [][]byte{p, p, p}, false, "incomplete"},
		{"missing tail", [][]byte{p}, true, "timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			o, err := replay(ctx, samples, func(ctx context.Context, _ bool, in <-chan winmedia.Sample, frame winmedia.FrameFunc, log winmedia.LogFunc) error {
				log("decoder: software MFT: fixture (hardware fallback 0xc00d5212)")
				for range samples {
					<-in
				}
				for _, p := range tc.frames {
					frame(p, false)
				}
				if tc.wait {
					<-ctx.Done()
				}
				return ctx.Err()
			})
			if got, code := status(err); got != tc.want || code == 0 || o.Decoded != len(tc.frames) || !o.FallbackObserved {
				t.Fatal(got, code, o, err)
			}
		})
	}
}

func TestNativeFailureIsNotSuccessfulCancellation(t *testing.T) {
	samples, _ := parse(fixture())
	late := errors.New("late decoder error")
	o, err := replay(context.Background(), samples, func(ctx context.Context, _ bool, in <-chan winmedia.Sample, frame winmedia.FrameFunc, log winmedia.LogFunc) error {
		log("decoder: hardware MFT: fixture")
		p := make([]byte, winmedia.FrameBytes(winmedia.Width, winmedia.Height))
		for i := range samples {
			<-in
			winmedia.Pattern(p, uint32(i))
			frame(p, false)
		}
		log("hardware decoder unavailable: fixture; waiting for an IDR on Windows software decoder")
		return errors.Join(ctx.Err(), late) // no software MFT was actually installed
	})
	if !errors.Is(err, late) || o.FallbackObserved || o.Decoded != len(samples) {
		t.Fatalf("%+v, err=%v", o, err)
	}
}
