package winmedia

// DamageRect uses half-open source coordinates, before cropping or scaling.
type DamageRect struct {
	Left, Top, Right, Bottom int32
}

// FrameDamageInfo describes a captured desktop, relative to the preceding
// acquisition. It excludes a separately composited cursor. Counts include
// nonempty clipped rectangles, area counts each pixel once, and coverage
// rounds down. Missing metadata means conservative full-frame damage.
type FrameDamageInfo struct {
	HasMetadata, MetadataOverflowFallback bool
	Width, Height                         int32
	DirtyRectCount, MoveRectCount         uint32
	DirtyAreaPixels, FrameAreaPixels      uint64
	DirtyCoverageMilli                    uint32
	BoundingDirtyRect                     DamageRect
}

// Static uses exact area so a sub-permille change still counts as damage.
func (d FrameDamageInfo) Static() bool {
	return d.HasMetadata && !d.MetadataOverflowFallback && d.FrameAreaPixels > 0 && d.DirtyAreaPixels == 0
}

func (d FrameDamageInfo) Partial() bool {
	return d.HasMetadata && d.DirtyAreaPixels > 0 && d.DirtyAreaPixels < d.FrameAreaPixels
}

// Full includes resets and unavailable metadata. A 0x0 frame has no class.
func (d FrameDamageInfo) Full() bool {
	return d.FrameAreaPixels > 0 && (!d.HasMetadata || d.DirtyAreaPixels >= d.FrameAreaPixels)
}

// CaptureDamageStats counts fresh, verified deliveries across capture
// replacements. Repeated encoder submissions and timeouts do not count.
type CaptureDamageStats struct {
	Latest                                    FrameDamageInfo
	Frames, MetadataFrames, OverflowFallbacks uint64
	StaticFrames, PartialFrames, FullFrames   uint64
}

func (s *CaptureDamageStats) record(d FrameDamageInfo) {
	if d.FrameAreaPixels == 0 {
		return
	}
	s.Latest = d
	s.Frames++
	if d.HasMetadata {
		s.MetadataFrames++
	}
	if d.MetadataOverflowFallback {
		s.OverflowFallbacks++
	}
	switch {
	case d.Static():
		s.StaticFrames++
	case d.Partial():
		s.PartialFrames++
	default:
		s.FullFrames++
	}
}
