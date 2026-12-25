package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"landremote/internal/winmedia"
)

var errIncomplete = errors.New("incomplete replay or capture")

type observations struct {
	Decoded          int      `json:"decoded_frames"`
	Counters         []uint32 `json:"pixel_counters"`    // valid ReadCounter results in callback order
	Decoder          string   `json:"decoder,omitempty"` // last installed MFT, from the Sink log
	FallbackObserved bool     `json:"decoder_fallback_observed"`
	DecoderLog       []string `json:"decoder_log"` // includes any startup or runtime fallback
}

type sinkFunc func(context.Context, bool, <-chan winmedia.Sample, winmedia.FrameFunc, winmedia.LogFunc) error

func replay(parent context.Context, samples []winmedia.Sample, sink sinkFunc) (observations, error) {
	var o observations
	// The old Sink polls its decoder even without input, but treats closed input
	// as an error, NOT end-of-stream. Do not close it or inject padding AUs.
	in := make(chan winmedia.Sample, len(samples))
	for _, s := range samples {
		in <- s
	}
	ctx, stop := context.WithCancel(parent)
	defer stop()
	ordered := true
	err := sink(ctx, false, in, func(pixels []byte, _ bool) {
		o.Decoded++
		if v, ok := winmedia.ReadCounter(pixels); ok && len(o.Counters) < maxCount+1 {
			if n := len(o.Counters); n > 0 && v <= o.Counters[n-1] {
				ordered = false
			}
			o.Counters = append(o.Counters, v)
		}
		if o.Decoded >= len(samples) {
			stop()
		}
	}, func(msg string) {
		o.DecoderLog = append(o.DecoderLog, msg)
		if name, ok := strings.CutPrefix(msg, "decoder: "); ok {
			// Count installed software, not just an attempted runtime replacement.
			if strings.HasPrefix(name, "software ") && (strings.HasPrefix(o.Decoder, "hardware ") || strings.Contains(name, " (hardware fallback ")) {
				o.FallbackObserved = true
			}
			o.Decoder = name
		}
	})
	// Inspect final callbacks only after Sink (including its native teardown) returns.
	if parent.Err() != nil {
		return o, parent.Err()
	}
	if err != nil && err != context.Canceled {
		return o, err
	}
	if err != context.Canceled || ctx.Err() == nil || len(in) != 0 || o.Decoded != len(samples) || len(o.Counters) != o.Decoded || !ordered || o.Decoder == "" {
		return o, fmt.Errorf("%w: %d queued, %d/%d frame callbacks, %d valid counters (increasing=%t), decoder=%q", errIncomplete, len(in), o.Decoded, len(samples), len(o.Counters), ordered, o.Decoder)
	}
	return o, nil
}
