package winaudio

import (
	"errors"

	"landremote/internal/audio"
)

const (
	rollbackHistory  = 192
	maxPendingFrames = 2048
)

var errCursor = errors.New("audio: invalid render cursor transition")

type renderChunk struct {
	PCM                               []float32
	Positions                         []audio.SourcePosition
	Written                           int
	Epoch, Generation, MuteGeneration uint64
}

func (b *renderChunk) remaining() int {
	return max(0, len(b.Positions)-1-b.Written)
}

// The rolling source window holds uncommitted stereo plus enough history for
// any replacement filter. fed is the endpoint's input cursor. allocated is a
// high-water mark across rebuilds so no source interval is charged twice.
type renderCursor struct {
	SourceRing          []float32
	Accepted            uint64
	Committed, Produced audio.SourcePosition
	Pending             renderChunk

	cfg                   audio.ResampleConfig
	filter                audio.Resampler
	start, fed, allocated int64
	output                []float32
	edges                 []audio.SourcePosition
}

func (c *renderCursor) Rebuild(cfg audio.ResampleConfig) error {
	if cfg.SrcRate != audio.SampleRate || cfg.SrcLayout != audio.StereoFLFR {
		return errCursor
	}
	if c.filter != nil && c.cfg == cfg {
		// Positions and Written still identify the exact unsubmitted suffix.
		return nil
	}
	filter, err := audio.NewResampler(cfg)
	if err != nil {
		return err
	}
	frame := c.Committed.Frame
	if frame < c.start || frame > int64(c.Accepted) {
		return errCursor
	}
	if err := audio.RestoreResampler(filter, c.Committed, c.start, c.SourceRing[:(frame-c.start)*audio.Channels]); err != nil {
		return err
	}
	if c.filter != nil {
		c.filter.Reset()
	}
	clear(c.output)
	clear(c.edges)
	if c.SourceRing == nil {
		c.SourceRing = make([]float32, 0, (2*audio.FrameSamples+rollbackHistory)*audio.Channels)
	}
	limit := min(maxPendingFrames, cfg.DstRate/50)
	c.output = make([]float32, limit*cfg.DstLayout.Channels())
	c.edges = make([]audio.SourcePosition, limit+1)
	c.cfg, c.filter = cfg, filter
	c.Pending = renderChunk{}
	c.fed, c.Produced = frame, c.Committed
	return nil
}

// accept is called exactly once per pull. Compact only at block boundaries,
// preserving both history and all frames a replacement device may need.
func (c *renderCursor) accept(src []float32) error {
	if len(src) != audio.FrameFloats || c.Pending.remaining() != 0 {
		return errCursor
	}
	first := min(int64(c.Accepted), max(c.start, c.Committed.Frame-rollbackHistory))
	if first > c.start {
		n := copy(c.SourceRing, c.SourceRing[(first-c.start)*audio.Channels:])
		c.SourceRing = c.SourceRing[:n]
		c.start = first
	}
	if len(src) > cap(c.SourceRing)-len(c.SourceRing) {
		return errCursor
	}
	c.SourceRing = append(c.SourceRing, src...)
	c.Accepted += audio.FrameSamples
	return nil
}

// produce first drains retained input, including the uncommitted source that
// was already pulled for another endpoint. Empty output means we need a pull.
func (c *renderCursor) produce(ppm int, epoch, generation, muteGeneration uint64) (int, error) {
	if c.filter == nil || c.Pending.remaining() != 0 {
		return 0, errCursor
	}
	c.filter.SetDriftPPM(ppm)
	r, err := c.filter.ProcessWithPositions(c.SourceRing[(c.fed-c.start)*audio.Channels:], c.output, c.edges)
	if err != nil {
		return 0, err
	}
	c.fed += int64(r.AcceptedFrames)
	c.Produced = c.filter.Position()
	c.Pending = renderChunk{
		PCM:       c.output[:r.ProducedFrames*c.cfg.DstLayout.Channels()],
		Positions: c.edges[:r.ProducedFrames+1], Epoch: epoch, Generation: generation, MuteGeneration: muteGeneration,
	}
	through := min(int64(c.Accepted), c.Produced.Frame)
	n := max(0, through-c.allocated)
	c.allocated += n
	return int(n), nil
}

func (c *renderCursor) Commit(n int, epoch, generation, muteGeneration uint64) error {
	b := &c.Pending
	if b.Epoch != epoch || b.Generation != generation || b.MuteGeneration != muteGeneration {
		return ErrStaleAuthorization
	}
	if len(b.Positions) == 0 || n < 0 || n > b.remaining() {
		return errCursor
	}
	b.Written += n
	c.Committed = b.Positions[b.Written]
	return nil
}

func (c *renderCursor) Discard() {
	if c.filter != nil {
		c.filter.Reset()
	}
	clear(c.SourceRing[:cap(c.SourceRing)])
	clear(c.output)
	clear(c.edges)
	*c = renderCursor{}
}
