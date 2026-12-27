package media

// Clock90k unwraps successive 32-bit RTP timestamps within one stream epoch.
// The first sample sets the origin. Duplicate or late samples retain the high
// water mark and cannot rebase it. Reset when changing transport epochs.
type Clock90k struct {
	initialized bool
	pts         uint64
}

func (c *Clock90k) Unwrap(raw uint32) uint64 {
	if !c.initialized {
		c.initialized, c.pts = true, uint64(raw)
	} else if delta := int32(raw - uint32(c.pts)); delta > 0 {
		c.pts += uint64(delta)
	}
	return c.pts
}

func (c *Clock90k) Reset() { *c = Clock90k{} }
