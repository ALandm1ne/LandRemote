package winaudio

import (
	"errors"
	"math/bits"
	"time"

	"landremote/internal/audio"
)

const (
	captureDiscontinuity  = 1
	captureSilent         = 2
	captureTimestampError = 4
	qpcSecond             = 10_000_000 // WASAPI reports 100 ns units
	captureLiveWindow     = 100 * time.Millisecond
)

// Convert distances from fixed origins, never individual packet durations.
// Dividing the full product carries the fractional part across packet edges.
func captureScale(delta, to, from uint64) uint64 {
	hi, lo := bits.Mul64(delta, to)
	if hi >= from {
		return ^uint64(0)
	}
	value, _ := bits.Div64(hi, lo, from)
	return value
}

// Round a cutoff up to the first input sample outside a covered interval.
// Its callers bound the time span to a packet or an actual device lifetime.
func sourceCeil(delta, rate, from uint64) uint64 {
	hi, lo := bits.Mul64(delta, rate)
	if hi >= from {
		return ^uint64(0)
	}
	n, rem := bits.Div64(hi, lo, from)
	if rem != 0 && n != ^uint64(0) {
		n++
	}
	return n
}

// captureClock outlives device instances. committed includes only complete
// frames passed to the writer (or skipped); accepted also covers input still
// in the filter and the partially accumulated frame. Both count 48 kHz samples
// per channel. Neither a reopen nor a lost timestamp rewinds committed.
type captureClock struct {
	hooks               CaptureHooks
	stats               *CaptureStats
	dsp                 *captureDSP
	deadline            idleClock
	committed, accepted uint64
	padded              bool
	silentRun           uint64
	silence             [audio.FrameFloats]float32

	// Discard these anchors on device replacement. A QPC time read at
	// start lets us reject stale data even in the very first native buffer.
	qpcTime               time.Time
	qpcTicks              uint64
	anchored              bool
	baseDevice, baseMedia uint64
	baseQPC, qpcMedia     uint64
	untrusted             uint64 // unpositioned input since the last empty read
}

func newCaptureClock(cfg CaptureConfig, stats *CaptureStats) *captureClock {
	return &captureClock{hooks: cfg.Hooks, stats: stats}
}

func (c *captureClock) start(now time.Time, rate int, layout audio.ChannelLayout) error {
	c.close()
	d, err := newClockDSP(captureFormat{rate: rate, channels: layout.Channels(), layout: layout}, c.emit)
	if err != nil {
		return err
	}
	c.dsp = d
	if c.deadline.next.IsZero() {
		c.deadline.packet(now)
	}
	return nil
}

func (c *captureClock) anchorQPC(now time.Time, qpc100ns uint64) {
	c.qpcTime, c.qpcTicks = now, qpc100ns
	c.qpcMedia = c.accepted
}

func (c *captureClock) discardSegment() {
	c.stats.DroppedSamples += c.accepted - c.committed
	c.accepted = c.committed
	c.padded = false
	c.dsp.discard()
}

func (c *captureClock) close() {
	if c.dsp != nil {
		c.discardSegment()
		c.dsp = nil
	}
	c.anchored, c.qpcTicks, c.baseQPC, c.untrusted = false, 0, 0, 0
	clear(c.silence[:])
}

func (c *captureClock) wait(now time.Time, limit time.Duration) time.Duration {
	if c.deadline.next.IsZero() {
		return limit
	}
	return max(0, min(limit, c.deadline.next.Sub(now)))
}

func (c *captureClock) active() error {
	if c.hooks.CheckActive != nil {
		return c.hooks.CheckActive()
	}
	return nil
}

func (c *captureClock) emit(pcm []float32) error {
	return c.commit(pcm, false)
}

func (c *captureClock) commit(pcm []float32, synthetic bool) error {
	if err := c.active(); err != nil {
		return err
	}
	silent := audio.IsExactSilence(pcm)
	if err := c.hooks.OnSamples(pcm, silent); err != nil {
		return err
	}
	c.stats.Frames++
	if silent {
		c.stats.SilentFrames++
		c.silentRun = min(5, c.silentRun+1)
	} else {
		c.silentRun = 0
	}
	switch {
	case synthetic:
		c.stats.SynthFrames++
	case c.padded:
		c.stats.PaddedFrames++
	default:
		c.stats.RealFrames++
	}
	c.padded = false
	c.committed += audio.FrameSamples
	c.accepted = max(c.accepted, c.committed)
	return nil
}

// Emit only the silence needed for the normal five-frame DTX transition
// during a stall. The rest is a single advance even across RTP wraparound.
func (c *captureClock) silenceFrames(count uint64) error {
	n := min(count, 5-c.silentRun)
	if count == 1 || c.hooks.OnGap == nil {
		n = min(count, 5)
	}
	for range n {
		clear(c.silence[:])
		if err := c.commit(c.silence[:], true); err != nil {
			return err
		}
	}
	count -= n
	if count == 0 {
		return nil
	}
	if err := c.active(); err != nil {
		return err
	}
	if c.hooks.OnGap != nil {
		if err := c.hooks.OnGap(count); err != nil {
			return err
		}
	}
	c.stats.GapFrames += count
	c.committed += count * audio.FrameSamples
	c.accepted = c.committed
	return nil
}

func (c *captureClock) flush() error {
	d := c.dsp
	if d != nil && !d.idle {
		if _, err := d.drain(); err != nil {
			return err
		}
		d.idle = true
	}
	return nil
}

// Called on an empty read or while waiting for the same backend to reopen.
// A flush can finish a complete frame by itself; consume that deadline once.
func (c *captureClock) idle(now time.Time) error {
	c.untrusted = 0
	return c.settle(now)
}

func (c *captureClock) settle(now time.Time) error {
	next := c.deadline.next
	if next.IsZero() || now.Before(next) {
		return nil
	}
	due := 1 + uint64(now.Sub(next)/audio.FrameDuration)
	before := c.committed
	if err := c.flush(); err != nil {
		return err
	}
	if d := c.dsp; d != nil && d.acc.PendingFrames() != 0 {
		c.padded = true
		if err := d.acc.PadSilence(d.emit); err != nil {
			return err
		}
	}
	used := (c.committed - before) / audio.FrameSamples
	if due > used {
		if err := c.silenceFrames(due - used); err != nil {
			return err
		}
	}
	if c.dsp != nil {
		// The next read must identify its interval or reach an empty
		// boundary before we accept more unpositioned data.
		c.untrusted = uint64(c.dsp.format.rate / 10)
	}
	c.deadline.next = next.Add(time.Duration(max(due, used)) * audio.FrameDuration)
	return nil
}

// Fill exactly [current, start). This can end partway through a frame.
func (c *captureClock) fill(start uint64) error {
	if err := c.flush(); err != nil {
		return err
	}
	d := c.dsp
	cur := c.committed + uint64(d.acc.PendingFrames())
	if start <= cur {
		return nil
	}
	if cur != c.committed && start >= c.committed+audio.FrameSamples {
		c.padded = true
		if err := d.acc.PadSilence(d.emit); err != nil {
			return err
		}
		cur = c.committed
	}
	if err := c.silenceFrames((start - cur) / audio.FrameSamples); err != nil {
		return err
	}
	if rem := (start - cur) % audio.FrameSamples; rem != 0 {
		clear(c.silence[:])
		c.padded = true
		return d.acc.Push(c.silence[:rem*audio.Channels], d.emit)
	}
	return nil
}

// trimOld rejects an implausible timestamp and clips any queued samples that
// are already more than 100 ms old. The QPC pair is independent of the audio
// device position, which may stop advancing when no audio is playing.
func (c *captureClock) trimOld(now time.Time, qpc, frames, rate uint64) (uint64, bool) {
	const window = uint64(captureLiveWindow / (100 * time.Nanosecond))
	if qpc == 0 {
		return 0, false
	}
	if c.qpcTicks == 0 {
		// No OS counter available: use the end of the first packet as
		// the initial monotonic reference.
		c.anchorQPC(now, qpc+captureScale(frames, qpcSecond, rate))
	}
	ticks := c.qpcTicks + uint64(max(0, now.Sub(c.qpcTime))/(100*time.Nanosecond))
	if ticks < qpc {
		return 0, qpc-ticks <= window
	}
	if ticks-qpc <= window {
		return 0, true
	}
	age := ticks - qpc - window
	// Ceiling selects the first source sample on or after the cutoff.
	return min(frames, sourceCeil(age, rate, qpcSecond)), true
}

// Project both ends from the same origin. Keep the resampler contiguous on
// ordinary packet boundaries, even when one device frame spans a fractional
// number of 48 kHz samples.
func (c *captureClock) project(now time.Time, position, qpc, n, rate uint64) (start, end uint64) {
	timed := c.qpcMedia + captureScale(qpc-c.baseQPC, audio.SampleRate, qpcSecond)
	if position >= c.baseDevice {
		delta := position - c.baseDevice
		offset := captureScale(delta, audio.SampleRate, rate)
		if offset <= ^uint64(0)-c.baseMedia {
			start = c.baseMedia + offset
			mismatch := max(start, timed) - min(start, timed)
			// Keep the device clock authoritative during ordinary capture.
			// After a pause the device counter may lag or even reset to zero.
			resuming := c.dsp.idle || !now.Before(c.deadline.next) ||
				(c.dsp.positionValid && position < c.dsp.nextPosition)
			if mismatch <= audio.SampleRate/1000 || (!resuming && mismatch <= audio.SampleRate/10) {
				return start, c.baseMedia + captureScale(delta+n, audio.SampleRate, rate)
			}
		}
	}
	// A fresh QPC locates the resumed packet even if device frames stopped
	// counting. Preserve the fixed QPC origin across repeated device resets.
	c.baseDevice, c.baseMedia = position, timed
	c.dsp.positionValid = false
	return timed, timed + captureScale(n, audio.SampleRate, rate)
}

// An initial packet can straddle the idle cursor. Clip its covered prefix
// before establishing a new device anchor, including after a timestamp error.
func (c *captureClock) coveredPrefix(qpc, n, rate uint64) uint64 {
	origin := c.baseQPC
	if origin == 0 {
		origin = c.qpcTicks
	}
	if c.accepted < c.qpcMedia || (qpc < origin && c.baseQPC == 0) {
		return 0
	}
	covered := c.accepted - c.qpcMedia
	if qpc < origin {
		covered += sourceCeil(origin-qpc, audio.SampleRate, qpcSecond)
	} else {
		offset := captureScale(qpc-origin, audio.SampleRate, qpcSecond)
		covered -= min(covered, offset)
	}
	return min(n, sourceCeil(covered, rate, audio.SampleRate))
}

func (c *captureClock) packet(now time.Time, pcm []float32, flags uint32, position, qpc uint64) error {
	d := c.dsp
	if d == nil || len(pcm)%d.format.channels != 0 {
		return errors.New("audio: missing capture stream or incomplete packet")
	}
	rate, n := uint64(d.format.rate), uint64(len(pcm)/d.format.channels)
	if n == 0 {
		return nil
	}
	valid := flags&captureTimestampError == 0 && position+n >= position
	var skip, start, end uint64
	if valid {
		skip, valid = c.trimOld(now, qpc, n, rate)
		if skip == n {
			c.stats.DroppedSamples += captureScale(n, audio.SampleRate, rate)
			c.untrusted = rate / 10
			return c.settle(now)
		}
	}
	if !valid || !c.anchored || qpc < c.baseQPC {
		if flags&captureDiscontinuity != 0 {
			c.discardSegment()
		}
		// On the first read after a reopen, settle old deadlines before
		// rebasing. A timestamp error cannot identify a delayed packet.
		overdue := !now.Before(c.deadline.next)
		if overdue && (!valid || !c.anchored) {
			if err := c.settle(now); err != nil {
				return err
			}
		}
		if valid {
			skip = max(skip, c.coveredPrefix(qpc, n, rate))
			if skip == n {
				c.stats.DroppedSamples += captureScale(n, audio.SampleRate, rate)
				return nil
			}
			c.anchored = true
			c.baseDevice, c.baseMedia = position+skip, c.accepted
			c.baseQPC, c.qpcMedia = qpc+captureScale(skip, qpcSecond, rate), c.accepted
		} else {
			c.anchored = false
			c.untrusted += n
			if overdue || c.untrusted > rate/10 {
				c.untrusted = rate / 10
				c.stats.DroppedSamples += captureScale(n, audio.SampleRate, rate)
				return nil
			}
		}
		start, end = c.accepted, c.accepted+captureScale(n-skip, audio.SampleRate, rate)
	} else {
		start, end = c.project(now, position, qpc, n, rate)
		if d.positionValid && position < d.nextPosition {
			skip = max(skip, min(n, d.nextPosition-position))
		}
		if start < c.accepted {
			// Invert the media edge, rounding toward the first uncovered
			// device sample. This includes ranges already padded by idle.
			edge := sourceCeil(c.accepted-c.baseMedia, rate, audio.SampleRate)
			skip = max(skip, min(n, edge-(position-c.baseDevice)))
		}
	}
	if skip != 0 {
		c.stats.DroppedSamples += captureScale(skip, audio.SampleRate, rate)
		if skip == n {
			return nil // duplicates must not buy another 40 ms grace period
		}
		pcm = pcm[int(skip)*d.format.channels:]
		start = c.baseMedia + captureScale(position+skip-c.baseDevice, audio.SampleRate, rate)
	}
	if flags&captureDiscontinuity != 0 && !d.idle {
		c.discardSegment()
	}
	if start > c.accepted {
		if err := c.fill(start); err != nil {
			return err
		}
	}
	if flags&captureSilent != 0 {
		clear(pcm)
	}
	d.idle = false
	d.positionValid, d.nextPosition = valid, position+n
	if err := d.convert(pcm); err != nil {
		return err
	}
	c.accepted = max(end, c.committed)
	c.deadline.packet(now)
	return nil
}

type captureFormat struct {
	rate, channels, capacity int
	layout                   audio.ChannelLayout
}

// captureDSP owns one continuous segment. A trusted idle boundary drains the
// filter once. Cancellation, device invalidation and untrusted gaps discard it.
type captureDSP struct {
	format              captureFormat
	resampler           audio.Resampler
	acc                 audio.FrameAccumulator
	converted           [audio.FrameFloats]float32
	zeros               []float32
	emit                func([]float32) error
	idle, positionValid bool
	nextPosition        uint64
}

func newClockDSP(f captureFormat, emit func([]float32) error) (*captureDSP, error) {
	r, err := audio.NewResampler(audio.ResampleConfig{
		SrcRate: f.rate, SrcLayout: f.layout, DstRate: audio.SampleRate, DstLayout: audio.StereoFLFR,
	})
	if err != nil {
		return nil, err
	}
	return &captureDSP{format: f, resampler: r, emit: emit, idle: true,
		zeros: make([]float32, int(uint64(f.rate/50)*uint64(f.channels)))}, nil
}

func (d *captureDSP) discard() {
	d.resampler.Reset()
	d.acc = audio.FrameAccumulator{}
	clear(d.converted[:])
	d.idle, d.positionValid, d.nextPosition = true, false, 0
}

func (d *captureDSP) push(frames int) error {
	return d.acc.Push(d.converted[:frames*audio.Channels], d.emit)
}

func (d *captureDSP) convert(src []float32) error {
	// Limit both sides of each DSP invocation to 20 ms. If dst filled,
	// drain any remaining ready output even after accepting the last input.
	for {
		part := src[:min(len(src), len(d.zeros))]
		result, err := d.resampler.Process(part, d.converted[:])
		if err != nil {
			return err
		}
		if err := d.push(result.ProducedFrames); err != nil {
			return err
		}
		src = src[result.AcceptedFrames*d.format.channels:]
		if len(src) == 0 && result.ProducedFrames < audio.FrameSamples {
			return nil
		}
		if result.AcceptedFrames == 0 && result.ProducedFrames == 0 {
			return errors.New("audio: capture conversion stalled")
		}
	}
}

func (d *captureDSP) drain() (int, error) {
	total := d.acc.PendingFrames()
	for {
		result, err := d.resampler.Flush(d.converted[:])
		if err != nil {
			return 0, err
		}
		if result.ProducedFrames == 0 {
			d.resampler.Reset()
			return total / audio.FrameSamples, nil
		}
		total += result.ProducedFrames
		if err := d.push(result.ProducedFrames); err != nil {
			return 0, err
		}
	}
}

// Return the number of complete 20 ms deadlines consumed by this idle tick.
func (d *captureDSP) idleTick() (int, error) {
	frames := 0
	if !d.idle {
		var err error
		frames, err = d.drain()
		if err != nil {
			return 0, err
		}
		d.idle, d.positionValid = true, false
	}
	if d.acc.PendingFrames() != 0 || frames == 0 {
		return frames + 1, d.acc.PadSilence(d.emit)
	}
	return frames, nil
}
